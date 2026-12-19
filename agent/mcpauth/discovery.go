package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
)

const (
	protectedResourceWellKnownPath        = "/.well-known/oauth-protected-resource"
	authorizationServerWellKnownPath      = "/.well-known/oauth-authorization-server"
	openIDConfigurationWellKnownPath      = "/.well-known/openid-configuration"
	maxMetadataResponseBytes              = 1 << 20
	maxChallengeResourceMetadataURLLength = 8192
)

var (
	errMetadataTooLarge           = errors.New("oauth: metadata response too large")
	errInsecureRedirect           = errors.New("oauth: insecure metadata redirect refused")
	errTooManyRedirects           = errors.New("oauth: too many metadata redirects")
	errIssuerMismatch             = errors.New("oauth: authorization server metadata issuer mismatch")
	errInvalidRedirectIssuer      = errors.New("oauth: authorization redirect issuer parameter is invalid")
	errAuthServerMetadataTerminal = errors.New("oauth: authorization server metadata endpoint unavailable")
)

func isTransientHTTPStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

// ProtectedResource is validated protected-resource metadata (RFC 9728).
// SourceURL is the metadata URL that produced it.
type ProtectedResource struct {
	Resource             string
	AuthorizationServers []string
	ScopesSupported      []string
	SourceURL            string
}

// AuthServerMeta is validated authorization-server metadata from RFC 8414 or
// OpenID Connect Discovery.
type AuthServerMeta struct {
	Issuer                                     string
	AuthorizationEndpoint                      string
	TokenEndpoint                              string
	RegistrationEndpoint                       string
	RevocationEndpoint                         string
	CodeChallengeMethodsSupported              []string
	AuthorizationResponseISSParameterSupported bool
	TokenEndpointAuthMethodsSupported          []string
	RevocationEndpointAuthMethodsSupported     []string
	ClientIDMetadataDocumentSupported          bool
	ScopesSupported                            []string
}

// AuthorizationResponse is the parsed query of an authorization redirect.
type AuthorizationResponse struct {
	Code             string
	State            string
	Issuer           string
	Error            string
	ErrorDescription string
}

type protectedResourceMetadataJSON struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type authServerMetadataJSON struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint"`
	RevocationEndpoint                         string   `json:"revocation_endpoint"`
	IntrospectionEndpoint                      string   `json:"introspection_endpoint"`
	JWKSURI                                    string   `json:"jwks_uri"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	AuthorizationResponseISSParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	RevocationEndpointAuthMethodsSupported     []string `json:"revocation_endpoint_auth_methods_supported"`
	ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
}

type protectedResourceCandidate struct {
	url              string
	allowedResources []string
}

// DiscoverProtectedResource resolves protected-resource metadata for a
// canonical MCP endpoint. A challenge resource_metadata URL is authoritative
// when present; otherwise the path-rooted well-known URL is tried before the
// origin-root well-known URL. The returned resource string passed exact
// comparison against the expected identifier.
func DiscoverProtectedResource(ctx context.Context, client *http.Client, canonicalEndpoint string, challenge *Challenge) (ProtectedResource, error) {
	endpointID, err := CanonicalEndpoint(canonicalEndpoint)
	if err != nil {
		return ProtectedResource{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "MCP endpoint is invalid for OAuth discovery",
		}
	}
	endpointURL, err := url.Parse(endpointID)
	if err != nil {
		return ProtectedResource{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: endpointID,
			Message:  "MCP endpoint is invalid for OAuth discovery",
		}
	}
	if endpointURL.Scheme == "http" && !isLoopbackRedirectHost(endpointURL.Hostname()) {
		return ProtectedResource{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: endpointID,
			Message:  "MCP endpoint requires https unless it is a loopback host",
		}
	}
	originRootID := endpointOriginRoot(endpointURL)
	rootWellKnownURL := originRootID + protectedResourceWellKnownPath

	candidates := make([]protectedResourceCandidate, 0, 2)
	if challenge != nil {
		metadataURL, present := challenge.Params["resource_metadata"]
		if present {
			if err := validateProtectedResourceMetadataURL(metadataURL, endpointURL); err != nil {
				return ProtectedResource{}, &AuthError{
					Kind:     ErrKindConfiguration,
					Resource: endpointID,
					Message:  "protected resource metadata URL is invalid",
				}
			}
			allowed := []string{endpointID}
			if metadataURL == rootWellKnownURL {
				allowed = append(allowed, originRootID)
			}
			candidates = append(candidates, protectedResourceCandidate{
				url:              metadataURL,
				allowedResources: allowed,
			})
		}
	}
	if len(candidates) == 0 {
		if endpointID != originRootID {
			candidates = append(candidates, protectedResourceCandidate{
				url:              endpointProtectedResourceWellKnownURL(endpointURL),
				allowedResources: []string{endpointID},
			})
		}
		candidates = append(candidates, protectedResourceCandidate{
			url:              rootWellKnownURL,
			allowedResources: []string{originRootID},
		})
	}

	validateTarget := func(target string) error {
		return validateProtectedResourceMetadataURL(target, endpointURL)
	}
	var (
		lastStatus int
		lastErr    error
	)
	for _, candidate := range candidates {
		body, status, fetchErr := getMetadata(ctx, client, candidate.url, validateTarget)
		if fetchErr != nil {
			if errors.Is(fetchErr, errMetadataTooLarge) || errors.Is(fetchErr, errInsecureRedirect) || errors.Is(fetchErr, errTooManyRedirects) {
				return ProtectedResource{}, &AuthError{
					Kind:     ErrKindConfiguration,
					Resource: endpointID,
					Message:  "protected resource metadata request was refused",
					Err:      fetchErr,
				}
			}
			if ctx.Err() != nil {
				return ProtectedResource{}, &AuthError{
					Kind:     ErrKindTransient,
					Resource: endpointID,
					Message:  "protected resource metadata request failed",
					Err:      ctx.Err(),
				}
			}
			lastErr = fetchErr
			continue
		}
		if status < 200 || status >= 300 {
			lastStatus = status
			continue
		}
		var payload protectedResourceMetadataJSON
		if err := json.Unmarshal(body, &payload); err != nil {
			return ProtectedResource{}, &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: endpointID,
				Message:  "protected resource metadata is not valid JSON",
			}
		}
		if payload.Resource == "" || !slices.Contains(candidate.allowedResources, payload.Resource) {
			return ProtectedResource{}, &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: endpointID,
				Message:  "protected resource metadata resource does not match expected resource",
			}
		}
		return ProtectedResource{
			Resource:             payload.Resource,
			AuthorizationServers: slices.Clone(payload.AuthorizationServers),
			ScopesSupported:      sanitizeChallengeScopes(payload.ScopesSupported),
			SourceURL:            candidate.url,
		}, nil
	}
	message := "protected resource metadata is unavailable"
	if lastStatus != 0 {
		message = fmt.Sprintf("protected resource metadata request returned HTTP %d", lastStatus)
	}
	return ProtectedResource{}, &AuthError{
		Kind:     ErrKindTransient,
		Resource: endpointID,
		Message:  message,
		Err:      lastErr,
	}
}

// DiscoverAuthServer discovers and validates authorization-server metadata.
// RFC 8414 is tried before OpenID Connect Discovery, and an issuer with a path
// component tries path insertion before path appending. The exact issuer
// identifier is preserved for verification; a root path is treated as the root
// only when constructing metadata URLs, and non-root trailing slashes are
// stripped from those URLs per RFC 8414 section 3.1.
func DiscoverAuthServer(ctx context.Context, client *http.Client, issuer string) (AuthServerMeta, error) {
	expectedIssuer, issuerURL, err := validateAuthServerIssuer(issuer)
	if err != nil {
		return AuthServerMeta{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization server issuer is invalid",
		}
	}

	validateTarget := validateHTTPSURL
	var (
		lastStatus          int
		lastTransientStatus int
		lastErr             error
		sawTransient        bool
	)
	for _, metadataURL := range authServerMetadataURLs(issuerURL) {
		body, status, fetchErr := getMetadata(ctx, client, metadataURL, validateTarget)
		if fetchErr != nil {
			if errors.Is(fetchErr, errMetadataTooLarge) || errors.Is(fetchErr, errInsecureRedirect) || errors.Is(fetchErr, errTooManyRedirects) {
				return AuthServerMeta{}, &AuthError{
					Kind:    ErrKindConfiguration,
					Issuer:  expectedIssuer,
					Message: "authorization server metadata request was refused",
					Err:     fetchErr,
				}
			}
			if ctx.Err() != nil {
				return AuthServerMeta{}, &AuthError{
					Kind:    ErrKindTransient,
					Issuer:  expectedIssuer,
					Message: "authorization server metadata request failed",
					Err:     ctx.Err(),
				}
			}
			sawTransient = true
			lastErr = fetchErr
			continue
		}
		if status < 200 || status >= 300 {
			if isTransientHTTPStatus(status) {
				sawTransient = true
				lastTransientStatus = status
			}
			lastStatus = status
			continue
		}
		return parseAuthServerMetadata(body, expectedIssuer)
	}
	reportStatus := lastStatus
	if lastTransientStatus != 0 {
		reportStatus = lastTransientStatus
	}
	message := "authorization server metadata is unavailable"
	if reportStatus != 0 {
		message = fmt.Sprintf("authorization server metadata request returned HTTP %d", reportStatus)
	}
	cause := lastErr
	if !sawTransient {
		cause = errAuthServerMetadataTerminal
	}
	return AuthServerMeta{}, &AuthError{
		Kind:    ErrKindTransient,
		Issuer:  expectedIssuer,
		Message: message,
		Err:     cause,
	}
}

// ParseAuthorizationRedirect parses a pasted authorization redirect URL after
// verifying it targets expectedRedirectURI exactly. It performs no network
// exchange.
func ParseAuthorizationRedirect(rawRedirectURL, expectedRedirectURI string) (AuthorizationResponse, error) {
	resp, issErr, err := parseAuthorizationRedirect(rawRedirectURL, expectedRedirectURI)
	if err != nil {
		return AuthorizationResponse{}, err
	}
	if issErr != nil {
		return AuthorizationResponse{}, issErr
	}
	return resp, nil
}

// parseAuthorizationRedirect parses the redirect target and query while
// returning invalid iss parameter errors separately so CompleteLogin can check
// state ownership first and still consume the flow on empty or duplicate iss.
func parseAuthorizationRedirect(rawRedirectURL, expectedRedirectURI string) (AuthorizationResponse, error, error) {
	if err := validateRedirectURI(expectedRedirectURI); err != nil {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "expected redirect URI is invalid",
		}
	}
	if rawRedirectURL == "" || strings.IndexFunc(rawRedirectURL, unicode.IsSpace) >= 0 {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization redirect URL is invalid",
			Err:     errCorrectableLoginRedirect,
		}
	}
	expected, err := url.Parse(expectedRedirectURI)
	if err != nil {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "expected redirect URI is invalid",
		}
	}
	raw, err := url.Parse(rawRedirectURL)
	if err != nil {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization redirect URL is invalid",
			Err:     errCorrectableLoginRedirect,
		}
	}
	if raw.User != nil || raw.Fragment != "" || strings.Contains(rawRedirectURL, "#") {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization redirect URL does not match expected redirect URI",
			Err:     errCorrectableLoginRedirect,
		}
	}
	if !sameRedirectTarget(raw, expected) {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization redirect URL does not match expected redirect URI",
			Err:     errCorrectableLoginRedirect,
		}
	}
	query, err := url.ParseQuery(raw.RawQuery)
	if err != nil {
		return AuthorizationResponse{}, nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization redirect query is invalid",
			Err:     errCorrectableLoginRedirect,
		}
	}
	for _, name := range []string{"code", "state", "error", "error_description"} {
		if values, present := query[name]; present && len(values) > 1 {
			return AuthorizationResponse{}, nil, &AuthError{
				Kind:    ErrKindConfiguration,
				Message: "authorization redirect contains duplicate parameters",
				Err:     errCorrectableLoginRedirect,
			}
		}
	}
	resp := AuthorizationResponse{
		Code:             query.Get("code"),
		State:            query.Get("state"),
		Error:            query.Get("error"),
		ErrorDescription: query.Get("error_description"),
	}
	if values, present := query["iss"]; present {
		if len(values) > 1 {
			return resp, &AuthError{
				Kind:    ErrKindConfiguration,
				Message: "authorization redirect contains duplicate parameters",
				Err:     errInvalidRedirectIssuer,
			}, nil
		}
		if len(values) == 0 || values[0] == "" {
			return resp, &AuthError{
				Kind:    ErrKindConfiguration,
				Message: "authorization redirect issuer is empty",
				Err:     errInvalidRedirectIssuer,
			}, nil
		}
		resp.Issuer = values[0]
	}
	return resp, nil, nil
}

// ValidateAuthorizationResponseIssuer checks RFC 9207 issuer identification
// for an authorization response. When required, a missing iss parameter is an
// error; a provided iss must exactly match expectedIssuer whether or not it was
// required.
func ValidateAuthorizationResponseIssuer(resp AuthorizationResponse, expectedIssuer string, required bool) error {
	if resp.Issuer == "" {
		if required {
			return &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  expectedIssuer,
				Message: "authorization response issuer is required",
			}
		}
		return nil
	}
	if expectedIssuer == "" || resp.Issuer != expectedIssuer {
		return &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  expectedIssuer,
			Message: "authorization response issuer does not match expected issuer",
		}
	}
	return nil
}

func getMetadata(ctx context.Context, client *http.Client, rawURL string, validateTarget func(string) error) ([]byte, int, error) {
	baseClient := client
	if baseClient == nil {
		baseClient = http.DefaultClient
	}
	cloned := *baseClient
	cloned.Jar = nil
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errTooManyRedirects
		}
		if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
			!strings.EqualFold(req.URL.Scheme, "https") {
			return errInsecureRedirect
		}
		if err := validateTarget(req.URL.String()); err != nil {
			return errInsecureRedirect
		}
		return nil
	}
	if err := validateTarget(rawURL); err != nil {
		return nil, 0, errInsecureRedirect
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, errInsecureRedirect
	}
	request.Header.Set("Accept", "application/json")
	response, err := cloned.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxMetadataResponseBytes))
		_ = response.Body.Close()
	}()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, response.StatusCode, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetadataResponseBytes+1))
	if err != nil {
		return nil, response.StatusCode, err
	}
	if len(body) > maxMetadataResponseBytes {
		return nil, response.StatusCode, errMetadataTooLarge
	}
	return body, response.StatusCode, nil
}

func validateProtectedResourceMetadataURL(raw string, endpointURL *url.URL) error {
	if raw == "" || len(raw) > maxChallengeResourceMetadataURLLength || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return errors.New("oauth: resource metadata URL is invalid")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("oauth: resource metadata URL is invalid")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return errors.New("oauth: resource metadata URL must use https or loopback http")
	}
	if parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("oauth: resource metadata URL is invalid")
	}
	if scheme == "http" {
		if endpointURL == nil ||
			!strings.EqualFold(endpointURL.Scheme, "http") ||
			!isLoopbackRedirectHost(endpointURL.Hostname()) ||
			!isLoopbackRedirectHost(parsed.Hostname()) ||
			!sameOrigin(endpointURL, parsed) {
			return errors.New("oauth: resource metadata URL must use https unless it shares the loopback HTTP endpoint origin")
		}
	}
	return nil
}

func validateChallengeResourceMetadataURL(raw, canonicalEndpoint string) error {
	endpointID, err := CanonicalEndpoint(canonicalEndpoint)
	if err != nil {
		return err
	}
	endpointURL, err := url.Parse(endpointID)
	if err != nil {
		return err
	}
	return validateProtectedResourceMetadataURL(raw, endpointURL)
}

func sanitizeChallengeResourceMetadataURL(raw, canonicalEndpoint string) string {
	if raw == "" {
		return ""
	}
	if err := validateChallengeResourceMetadataURL(raw, canonicalEndpoint); err != nil {
		return ""
	}
	return raw
}

func validateHTTPSURL(raw string) error {
	if raw == "" || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return errors.New("oauth: URL is invalid")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("oauth: URL is invalid")
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return errors.New("oauth: URL must use https")
	}
	if parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("oauth: URL is invalid")
	}
	return nil
}

func parseAuthServerMetadata(body []byte, expectedIssuer string) (AuthServerMeta, error) {
	configurationError := func(message string) (AuthServerMeta, error) {
		return AuthServerMeta{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  expectedIssuer,
			Message: message,
		}
	}
	var payload authServerMetadataJSON
	if err := json.Unmarshal(body, &payload); err != nil {
		return configurationError("authorization server metadata is not valid JSON")
	}
	if payload.Issuer != expectedIssuer {
		return AuthServerMeta{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  expectedIssuer,
			Message: "authorization server metadata issuer does not match expected issuer",
			Err:     errIssuerMismatch,
		}
	}
	if payload.AuthorizationEndpoint == "" {
		return configurationError("authorization server metadata is missing authorization_endpoint")
	}
	if payload.TokenEndpoint == "" {
		return configurationError("authorization server metadata is missing token_endpoint")
	}
	endpoints := []struct {
		name     string
		value    string
		required bool
	}{
		{name: "authorization_endpoint", value: payload.AuthorizationEndpoint, required: true},
		{name: "token_endpoint", value: payload.TokenEndpoint, required: true},
		{name: "registration_endpoint", value: payload.RegistrationEndpoint},
		{name: "revocation_endpoint", value: payload.RevocationEndpoint},
		{name: "introspection_endpoint", value: payload.IntrospectionEndpoint},
		{name: "jwks_uri", value: payload.JWKSURI},
	}
	for _, endpoint := range endpoints {
		if endpoint.value == "" {
			if endpoint.required {
				return configurationError("authorization server metadata is missing " + endpoint.name)
			}
			continue
		}
		if err := validateHTTPSURL(endpoint.value); err != nil {
			return configurationError(fmt.Sprintf("authorization server metadata %s is invalid", endpoint.name))
		}
	}
	if !slices.Contains(payload.CodeChallengeMethodsSupported, "S256") {
		return configurationError("authorization server metadata does not support PKCE S256")
	}
	return AuthServerMeta{
		Issuer:                        expectedIssuer,
		AuthorizationEndpoint:         payload.AuthorizationEndpoint,
		TokenEndpoint:                 payload.TokenEndpoint,
		RegistrationEndpoint:          payload.RegistrationEndpoint,
		RevocationEndpoint:            payload.RevocationEndpoint,
		CodeChallengeMethodsSupported: slices.Clone(payload.CodeChallengeMethodsSupported),
		AuthorizationResponseISSParameterSupported: payload.AuthorizationResponseISSParameterSupported,
		TokenEndpointAuthMethodsSupported:          slices.Clone(payload.TokenEndpointAuthMethodsSupported),
		RevocationEndpointAuthMethodsSupported:     slices.Clone(payload.RevocationEndpointAuthMethodsSupported),
		ClientIDMetadataDocumentSupported:          payload.ClientIDMetadataDocumentSupported,
		ScopesSupported:                            sanitizeChallengeScopes(payload.ScopesSupported),
	}, nil
}

func validateAuthServerIssuer(raw string) (string, *url.URL, error) {
	if raw == "" || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return "", nil, errors.New("oauth: issuer is invalid")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", nil, errors.New("oauth: issuer is invalid")
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", nil, errors.New("oauth: issuer must use https")
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return "", nil, errors.New("oauth: issuer is invalid")
	}
	if strings.Contains(raw, "?") || strings.Contains(raw, "#") {
		return "", nil, errors.New("oauth: issuer must not contain query or fragment")
	}
	return raw, parsed, nil
}

func authServerMetadataURLs(issuerURL *url.URL) []string {
	origin := strings.ToLower(issuerURL.Scheme) + "://" + issuerURL.Host
	escapedPath := issuerURL.EscapedPath()
	if escapedPath == "" || escapedPath == "/" {
		return []string{
			origin + authorizationServerWellKnownPath,
			origin + openIDConfigurationWellKnownPath,
		}
	}
	path := strings.TrimRight(escapedPath, "/")
	if path == "" {
		return []string{
			origin + authorizationServerWellKnownPath,
			origin + openIDConfigurationWellKnownPath,
		}
	}
	return []string{
		origin + authorizationServerWellKnownPath + path,
		origin + openIDConfigurationWellKnownPath + path,
		origin + path + openIDConfigurationWellKnownPath,
	}
}

func endpointOriginRoot(endpointURL *url.URL) string {
	return strings.ToLower(endpointURL.Scheme) + "://" + endpointURL.Host
}

// endpointProtectedResourceWellKnownURL builds the RFC 9728 well-known URL
// rooted at the MCP endpoint path, inserting the well-known suffix between the
// host component and the path and query components.
func endpointProtectedResourceWellKnownURL(endpointURL *url.URL) string {
	candidate := *endpointURL
	candidate.Path = protectedResourceWellKnownPath + endpointURL.Path
	if endpointURL.RawPath != "" {
		candidate.RawPath = protectedResourceWellKnownPath + endpointURL.RawPath
	} else {
		candidate.RawPath = ""
	}
	return candidate.String()
}

func canonicalSchemeHostPort(parsed *url.URL) (scheme, host, port string) {
	scheme = strings.ToLower(parsed.Scheme)
	host = strings.ToLower(parsed.Hostname())
	port = parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	return scheme, host, port
}

func sameOrigin(a, b *url.URL) bool {
	aScheme, aHost, aPort := canonicalSchemeHostPort(a)
	bScheme, bHost, bPort := canonicalSchemeHostPort(b)
	return aScheme == bScheme && aHost == bHost && aPort == bPort
}

func sameRedirectTarget(raw, expected *url.URL) bool {
	if raw.User != nil || expected.User != nil {
		return false
	}
	rawScheme, rawHost, rawPort := canonicalSchemeHostPort(raw)
	expectedScheme, expectedHost, expectedPort := canonicalSchemeHostPort(expected)
	if rawScheme != expectedScheme || rawHost != expectedHost || rawPort != expectedPort {
		return false
	}
	if raw.EscapedPath() != expected.EscapedPath() {
		return false
	}
	expectedQuery, err := url.ParseQuery(expected.RawQuery)
	if err != nil {
		return false
	}
	if len(expectedQuery) == 0 {
		return true
	}
	rawQuery, err := url.ParseQuery(raw.RawQuery)
	if err != nil {
		return false
	}
	for key, values := range expectedQuery {
		if !slices.Equal(rawQuery[key], values) {
			return false
		}
	}
	return true
}

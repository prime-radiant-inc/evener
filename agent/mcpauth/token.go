package mcpauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	pkceVerifierBytes     = 32
	stateBytes            = 32
	maxTokenResponseBytes = 1 << 20
	pkceChallengeMethod   = "S256"
	maxExpiresInSeconds   = int64(1<<63-1) / int64(time.Second)
)

var (
	errTokenResponseTooLarge = errors.New("oauth: token response too large")
	errTokenRedirectRefused  = errors.New("oauth: token endpoint redirect refused")
)

// PKCE is one RFC 7636 S256 code verifier and its derived challenge.
type PKCE struct {
	Verifier  string
	Challenge string
}

// NewPKCE generates a random RFC 7636 code verifier and its S256 challenge.
func NewPKCE() (PKCE, error) {
	verifier, err := randomURLToken(pkceVerifierBytes)
	if err != nil {
		return PKCE{}, fmt.Errorf("oauth: generate PKCE verifier: %w", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	return PKCE{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}, nil
}

// NewState generates a random OAuth authorization state value.
func NewState() (string, error) {
	state, err := randomURLToken(stateBytes)
	if err != nil {
		return "", fmt.Errorf("oauth: generate OAuth state: %w", err)
	}
	return state, nil
}

func randomURLToken(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

// BuildAuthorizationURL constructs the authorization-code request URL with
// PKCE S256, the exact redirect URI, and resource indicator parameters. Empty
// optional scope and resource values are omitted.
func BuildAuthorizationURL(meta AuthServerMeta, cfg Config, clientID, redirectURI, state, challenge string, scopes []string, resource string) (string, error) {
	configurationError := func(message string, cause error) (string, error) {
		return "", &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: message,
			Err:     cause,
		}
	}
	if err := ValidateConfig(&cfg); err != nil {
		return configurationError("OAuth configuration is invalid", err)
	}
	if err := validateHTTPSURL(meta.AuthorizationEndpoint); err != nil {
		return configurationError("authorization endpoint is invalid", err)
	}
	if strings.TrimSpace(clientID) == "" {
		return configurationError("client id is required", nil)
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return configurationError("redirect URI is invalid", err)
	}
	if strings.TrimSpace(state) == "" {
		return configurationError("authorization state is required", nil)
	}
	if strings.TrimSpace(challenge) == "" {
		return configurationError("code challenge is required", nil)
	}
	normalizedScopes, err := normalizeRequestedScopes(scopes)
	if err != nil {
		return configurationError("requested scopes are invalid", err)
	}
	authorizationURL, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		return configurationError("authorization endpoint is invalid", err)
	}
	query := authorizationURL.Query()
	query.Set("response_type", responseTypeCode)
	query.Set("client_id", clientID)
	query.Set("redirect_uri", redirectURI)
	if len(normalizedScopes) > 0 {
		query.Set("scope", strings.Join(normalizedScopes, " "))
	} else {
		query.Del("scope")
	}
	query.Set("state", state)
	query.Set("code_challenge", challenge)
	query.Set("code_challenge_method", pkceChallengeMethod)
	if resource != "" {
		query.Set("resource", resource)
	} else {
		query.Del("resource")
	}
	authorizationURL.RawQuery = query.Encode()
	return authorizationURL.String(), nil
}

func normalizeRequestedScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, min(len(scopes), maxChallengeScopes))
	for _, scope := range scopes {
		if len(scope) > maxChallengeScopeLength || !isValidScopeToken(scope) {
			return nil, errors.New("oauth: scope token is invalid")
		}
		if !slices.Contains(normalized, scope) {
			if len(normalized) >= maxChallengeScopes {
				return nil, errors.New("oauth: scope list exceeds maximum count")
			}
			normalized = append(normalized, scope)
		}
	}
	return normalized, nil
}

// ClientAuth holds the client identifier and the separately negotiated token
// and revocation endpoint authentication methods.
type ClientAuth struct {
	ClientID                string
	ClientSecret            string
	TokenEndpointAuthMethod string
	RevocationAuthMethod    string
}

// ClientAuthFor negotiates token endpoint client authentication and
// best-effort revocation authentication. A revocation negotiation failure
// leaves RevocationAuthMethod empty so token flows proceed without revocation
// and revocation requests reject the unsupported method.
func ClientAuthFor(meta AuthServerMeta, rec ClientRecord, cfg Config) (ClientAuth, error) {
	if strings.TrimSpace(rec.ClientID) == "" {
		return ClientAuth{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "client id is required",
		}
	}
	tokenMethod, err := NegotiateTokenEndpointAuthMethod(meta, rec, cfg)
	if err != nil {
		return ClientAuth{}, err
	}
	revocationMethod, _ := NegotiateRevocationAuthMethod(meta, rec, cfg)
	return ClientAuth{
		ClientID:                rec.ClientID,
		ClientSecret:            clientAuthSecret(rec, cfg),
		TokenEndpointAuthMethod: tokenMethod,
		RevocationAuthMethod:    revocationMethod,
	}, nil
}

func clientAuthSecret(rec ClientRecord, cfg Config) string {
	if rec.ClientSecret != "" {
		return rec.ClientSecret
	}
	if rec.Source == ClientSourceConfig && (cfg.ClientID == "" || rec.ClientID == cfg.ClientID) {
		return cfg.ClientSecret
	}
	return ""
}

// TokenResponse is the validated result of a standard OAuth token request.
type TokenResponse struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	Scope        string
	ExpiresIn    *time.Duration
}

type tokenResponseJSON struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	TokenType    string          `json:"token_type"`
	Scope        string          `json:"scope"`
	ExpiresIn    json.RawMessage `json:"expires_in"`
}

// ExchangeCode sends a standard authorization-code token request with PKCE
// and the resource indicator.
func ExchangeCode(ctx context.Context, client *http.Client, tokenEndpoint, resource, code, redirectURI, verifier string, auth ClientAuth) (TokenResponse, error) {
	if strings.TrimSpace(code) == "" {
		return TokenResponse{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  "authorization code is required",
		}
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return TokenResponse{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  "redirect URI is invalid",
			Err:      err,
		}
	}
	if strings.TrimSpace(verifier) == "" {
		return TokenResponse{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  "code verifier is required",
		}
	}
	form := url.Values{}
	form.Set("grant_type", grantTypeAuthorizationCode)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)
	if resource != "" {
		form.Set("resource", resource)
	}
	body, err := tokenEndpointRequest(ctx, client, tokenEndpoint, form, auth, auth.TokenEndpointAuthMethod, resource, "token endpoint")
	if err != nil {
		return TokenResponse{}, err
	}
	return parseTokenResponse(body)
}

// RefreshToken sends a standard refresh-token grant request with the resource
// indicator and optional scope. It sends no authorization-flow parameters.
func RefreshToken(ctx context.Context, client *http.Client, tokenEndpoint, resource, refreshToken string, scopes []string, auth ClientAuth) (TokenResponse, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return TokenResponse{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  "refresh token is required",
		}
	}
	normalizedScopes, err := normalizeRequestedScopes(scopes)
	if err != nil {
		return TokenResponse{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  "requested scopes are invalid",
			Err:      err,
		}
	}
	form := url.Values{}
	form.Set("grant_type", grantTypeRefreshToken)
	form.Set("refresh_token", refreshToken)
	if len(normalizedScopes) > 0 {
		form.Set("scope", strings.Join(normalizedScopes, " "))
	}
	if resource != "" {
		form.Set("resource", resource)
	}
	body, err := tokenEndpointRequest(ctx, client, tokenEndpoint, form, auth, auth.TokenEndpointAuthMethod, resource, "token endpoint")
	if err != nil {
		return TokenResponse{}, err
	}
	return parseTokenResponse(body)
}

// RevokeToken sends an RFC 7009 revocation request using the separately
// negotiated revocation authentication method.
func RevokeToken(ctx context.Context, client *http.Client, revocationEndpoint, token, tokenTypeHint string, auth ClientAuth) error {
	if strings.TrimSpace(token) == "" {
		return &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "revocation token is required",
		}
	}
	form := url.Values{}
	form.Set("token", token)
	if tokenTypeHint != "" {
		form.Set("token_type_hint", tokenTypeHint)
	}
	_, err := tokenEndpointRequest(ctx, client, revocationEndpoint, form, auth, auth.RevocationAuthMethod, "", "revocation endpoint")
	return err
}

func parseTokenResponse(body []byte) (TokenResponse, error) {
	var payload tokenResponseJSON
	if err := json.Unmarshal(body, &payload); err != nil {
		return TokenResponse{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "token endpoint response is not valid JSON",
		}
	}
	if !validBearerAccessToken(payload.AccessToken) {
		return TokenResponse{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "token endpoint response does not contain a valid bearer access token",
		}
	}
	if !strings.EqualFold(payload.TokenType, "Bearer") {
		return TokenResponse{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "token endpoint response is not a bearer token",
		}
	}
	expiresIn, err := parseExpiresIn(payload.ExpiresIn)
	if err != nil {
		return TokenResponse{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "token endpoint response has an invalid expires_in",
			Err:     err,
		}
	}
	scope := ""
	if strings.TrimSpace(payload.Scope) != "" {
		normalizedScopes, err := normalizeRequestedScopes(strings.Fields(payload.Scope))
		if err != nil {
			return TokenResponse{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Message: "token endpoint response contained invalid scopes",
				Err:     err,
			}
		}
		scope = strings.Join(normalizedScopes, " ")
	}
	return TokenResponse{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		TokenType:    "Bearer",
		Scope:        scope,
		ExpiresIn:    expiresIn,
	}, nil
}

func validBearerAccessToken(token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= 0x20 || token[i] >= 0x7f {
			return false
		}
	}
	return true
}

func parseExpiresIn(raw json.RawMessage) (*time.Duration, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var seconds int64
	if err := json.Unmarshal(trimmed, &seconds); err != nil {
		return nil, err
	}
	if seconds < 0 || seconds > maxExpiresInSeconds {
		return nil, errors.New("oauth: expires_in out of range")
	}
	duration := time.Duration(seconds) * time.Second
	return &duration, nil
}

func tokenEndpointRequest(ctx context.Context, client *http.Client, endpoint string, form url.Values, auth ClientAuth, method, resource, endpointLabel string) ([]byte, error) {
	if err := validateHTTPSURL(endpoint); err != nil {
		return nil, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  endpointLabel + " is invalid",
			Err:      err,
		}
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  endpointLabel + " is invalid",
		}
	}
	authorizationHeader, err := applyClientAuth(form, auth, method, endpointLabel, resource)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  endpointLabel + " is invalid",
		}
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	if authorizationHeader != "" {
		request.Header.Set("Authorization", authorizationHeader)
	}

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
		if err := validateHTTPSURL(req.URL.String()); err != nil {
			return errTokenRedirectRefused
		}
		if !sameOrigin(endpointURL, req.URL) {
			return errTokenRedirectRefused
		}
		return nil
	}

	response, err := cloned.Do(request)
	if err != nil {
		if errors.Is(err, errTooManyRedirects) || errors.Is(err, errTokenRedirectRefused) {
			return nil, &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: resource,
				Message:  endpointLabel + " redirect was refused",
				Err:      err,
			}
		}
		if ctx.Err() != nil {
			return nil, &AuthError{
				Kind:     ErrKindTransient,
				Resource: resource,
				Message:  endpointLabel + " request failed",
				Err:      ctx.Err(),
			}
		}
		return nil, &AuthError{
			Kind:     ErrKindTransient,
			Resource: resource,
			Message:  endpointLabel + " request failed",
			Err:      err,
		}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxTokenResponseBytes))
		_ = response.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxTokenResponseBytes+1))
	if err != nil {
		return nil, &AuthError{
			Kind:     ErrKindTransient,
			Resource: resource,
			Message:  endpointLabel + " response could not be read",
			Err:      err,
		}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if len(body) > maxTokenResponseBytes {
			return nil, tokenEndpointHTTPError(response.StatusCode, nil, endpointLabel, resource)
		}
		return nil, tokenEndpointHTTPError(response.StatusCode, body, endpointLabel, resource)
	}
	if len(body) > maxTokenResponseBytes {
		return nil, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  endpointLabel + " response is too large",
			Err:      errTokenResponseTooLarge,
		}
	}
	return body, nil
}

func applyClientAuth(form url.Values, auth ClientAuth, method, endpointLabel, resource string) (string, error) {
	if strings.TrimSpace(auth.ClientID) == "" {
		return "", &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  endpointLabel + " client id is required",
		}
	}
	switch method {
	case authMethodNone:
		form.Set("client_id", auth.ClientID)
		return "", nil
	case authMethodClientSecretBasic:
		if auth.ClientSecret == "" {
			return "", &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: resource,
				Message:  endpointLabel + " client secret is required",
			}
		}
		credentials := url.QueryEscape(auth.ClientID) + ":" + url.QueryEscape(auth.ClientSecret)
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(credentials)), nil
	case authMethodClientSecretPost:
		if auth.ClientSecret == "" {
			return "", &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: resource,
				Message:  endpointLabel + " client secret is required",
			}
		}
		form.Set("client_id", auth.ClientID)
		form.Set("client_secret", auth.ClientSecret)
		return "", nil
	default:
		return "", &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: resource,
			Message:  endpointLabel + " client authentication method is unsupported",
		}
	}
}

func tokenEndpointHTTPError(status int, body []byte, endpointLabel, resource string) *AuthError {
	message := fmt.Sprintf("%s request failed with HTTP %d", endpointLabel, status)
	if status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 {
		return &AuthError{
			Kind:     ErrKindTransient,
			Resource: resource,
			Message:  message,
		}
	}
	kind := ErrKindConfiguration
	if status == http.StatusUnauthorized {
		kind = ErrKindReauthRequired
	}
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil {
		switch payload.Error {
		case "invalid_client":
			kind = ErrKindClientRequired
			message = fmt.Sprintf("%s rejected client authentication with HTTP %d", endpointLabel, status)
		case "invalid_grant":
			kind = ErrKindReauthRequired
			message = fmt.Sprintf("%s rejected the authorization grant with HTTP %d", endpointLabel, status)
		case "invalid_scope":
			message = fmt.Sprintf("%s rejected the requested scope with HTTP %d", endpointLabel, status)
		case "invalid_request":
			message = fmt.Sprintf("%s rejected the request with HTTP %d", endpointLabel, status)
		case "unsupported_grant_type":
			message = fmt.Sprintf("%s does not support the grant type with HTTP %d", endpointLabel, status)
		case "unauthorized_client":
			message = fmt.Sprintf("%s rejected the client authorization with HTTP %d", endpointLabel, status)
		}
	}
	return &AuthError{
		Kind:     kind,
		Resource: resource,
		Message:  message,
	}
}

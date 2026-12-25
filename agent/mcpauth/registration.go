package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	grantTypeAuthorizationCode = "authorization_code"
	grantTypeRefreshToken      = "refresh_token"
	responseTypeCode           = "code"

	authMethodNone              = "none"
	authMethodClientSecretBasic = "client_secret_basic"
	authMethodClientSecretPost  = "client_secret_post"

	// defaultCIMDFetchTimeout bounds the optional best-effort local fetch of a
	// Client ID Metadata Document so a slow or blackholed public URL cannot
	// block interactive login behind a long caller HTTP client timeout.
	defaultCIMDFetchTimeout = 1500 * time.Millisecond
)

type cimdDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type cimdDocumentMetadata struct {
	grantTypes    []string
	responseTypes []string
}

type dcrRegistrationRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type dcrRegistrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret"`
	ClientSecretExpiresAt   int64    `json:"client_secret_expires_at"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	RegistrationAccessToken string   `json:"registration_access_token"`
	RegistrationClientURI   string   `json:"registration_client_uri"`
}

// ValidateCIMDURL checks that raw is a Client ID Metadata Document URL: an
// HTTPS URL with a path component, and without single-dot or double-dot path
// segments, a fragment, or userinfo.
func ValidateCIMDURL(raw string) error {
	return validateClientMetadataURL(raw)
}

// TryInspectCIMDDocument performs best-effort validation of a Client ID
// Metadata Document at metadataURL for redirectURI. The authorization server
// fetches the document in the protocol, so a local fetch failure returns nil
// and must not block login; a fetched document that is malformed or fails
// validation returns a typed configuration error.
func TryInspectCIMDDocument(ctx context.Context, client *http.Client, metadataURL, redirectURI string) error {
	_, _, err := loadCIMDDocument(ctx, client, metadataURL, redirectURI)
	return err
}

// loadCIMDDocument fetches and validates metadataURL when reachable. It
// returns fetched=false with a nil error for fetch failures so callers can
// proceed using the URL as the client ID.
func loadCIMDDocument(ctx context.Context, client *http.Client, metadataURL, redirectURI string) (cimdDocumentMetadata, bool, error) {
	if err := ValidateCIMDURL(metadataURL); err != nil {
		return cimdDocumentMetadata{}, false, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "client metadata URL is invalid",
			Err:     err,
		}
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return cimdDocumentMetadata{}, false, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "redirect URI is invalid for client metadata validation",
			Err:     err,
		}
	}
	body, fetched := fetchCIMDDocument(ctx, client, metadataURL)
	if !fetched {
		return cimdDocumentMetadata{}, false, nil
	}
	var document cimdDocument
	if err := json.Unmarshal(body, &document); err != nil {
		return cimdDocumentMetadata{}, false, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "client metadata document is not valid JSON",
		}
	}
	metadata, err := validateCIMDDocument(document, metadataURL, redirectURI)
	if err != nil {
		return cimdDocumentMetadata{}, false, err
	}
	return metadata, true, nil
}

// fetchCIMDDocument is a best-effort local fetch; fetch failures report
// fetched=false so callers do not block login on them.
func fetchCIMDDocument(ctx context.Context, client *http.Client, metadataURL string) ([]byte, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, defaultCIMDFetchTimeout)
	defer cancel()
	body, status, err := getMetadata(fetchCtx, client, metadataURL, validateHTTPSURL)
	// The HTTP client can still return a response that arrives while it closes a
	// connection it gave up on. A server that ends its handler on that hang-up
	// sends an empty 200, which is not the document.
	if err != nil || fetchCtx.Err() != nil || status < 200 || status >= 300 {
		return nil, false
	}
	return body, true
}

func validateCIMDDocument(document cimdDocument, metadataURL, redirectURI string) (cimdDocumentMetadata, error) {
	configurationError := func(message string) (cimdDocumentMetadata, error) {
		return cimdDocumentMetadata{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: message,
		}
	}
	if document.ClientID != metadataURL {
		return configurationError("client metadata document client_id does not match its URL")
	}
	if strings.TrimSpace(document.ClientName) == "" {
		return configurationError("client metadata document is missing client_name")
	}
	if len(document.RedirectURIs) == 0 || !slices.Contains(document.RedirectURIs, redirectURI) {
		return configurationError("client metadata document redirect_uris does not include the redirect URI")
	}
	grantTypes := document.GrantTypes
	if grantTypes == nil {
		grantTypes = []string{grantTypeAuthorizationCode}
	}
	if !slices.Contains(grantTypes, grantTypeAuthorizationCode) {
		return configurationError("client metadata document does not support the authorization_code grant")
	}
	responseTypes := document.ResponseTypes
	if responseTypes == nil {
		responseTypes = []string{responseTypeCode}
	}
	if !slices.Contains(responseTypes, responseTypeCode) {
		return configurationError("client metadata document does not support the code response type")
	}
	switch document.TokenEndpointAuthMethod {
	case "", authMethodNone:
	default:
		return configurationError("client metadata document uses an unsupported token endpoint authentication method")
	}
	return cimdDocumentMetadata{
		grantTypes:    slices.Clone(grantTypes),
		responseTypes: slices.Clone(responseTypes),
	}, nil
}

// RegisterDynamicClient registers a client with the authorization server's
// registration_endpoint using a bounded RFC 7591 request and response. The
// requested redirect URI is derived to be issuer-specific when the server
// lacks RFC 9207 issuer identification. The request explicitly asks for the
// authorization_code and refresh_token grants and the code response type.
func RegisterDynamicClient(ctx context.Context, client *http.Client, meta AuthServerMeta, cfg Config, redirectURI string) (ClientRecord, error) {
	effectiveRedirect, err := dynamicRedirectURI(meta, redirectURI)
	if err != nil {
		return ClientRecord{}, err
	}
	return registerDynamicClient(ctx, client, meta, effectiveRedirect)
}

func registerDynamicClient(ctx context.Context, client *http.Client, meta AuthServerMeta, effectiveRedirect string) (ClientRecord, error) {
	if strings.TrimSpace(meta.Issuer) == "" {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization server issuer is required for dynamic client registration",
		}
	}
	if meta.RegistrationEndpoint == "" {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "authorization server registration endpoint is missing",
		}
	}
	if err := validateHTTPSURL(meta.RegistrationEndpoint); err != nil {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "authorization server registration endpoint is invalid",
			Err:     err,
		}
	}
	requestedMethod, err := registrationAuthMethod(meta)
	if err != nil {
		return ClientRecord{}, err
	}
	requestPayload, err := json.Marshal(dcrRegistrationRequest{
		RedirectURIs:            []string{effectiveRedirect},
		GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
		ResponseTypes:           []string{responseTypeCode},
		TokenEndpointAuthMethod: requestedMethod,
	})
	if err != nil {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration request could not be encoded",
			Err:     err,
		}
	}
	body, status, err := postRegistration(ctx, client, meta.RegistrationEndpoint, requestPayload)
	if err != nil {
		switch {
		case errors.Is(err, errMetadataTooLarge):
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration response is too large",
			}
		case errors.Is(err, errInsecureRedirect), errors.Is(err, errTooManyRedirects):
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration request was refused",
				Err:     err,
			}
		case ctx.Err() != nil:
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindTransient,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration request failed",
				Err:     ctx.Err(),
			}
		default:
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindTransient,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration request failed",
				Err:     err,
			}
		}
	}
	if status < 200 || status >= 300 {
		kind := ErrKindConfiguration
		if isTransientHTTPStatus(status) {
			kind = ErrKindTransient
		}
		return ClientRecord{}, &AuthError{
			Kind:    kind,
			Issuer:  meta.Issuer,
			Message: registrationHTTPErrorMessage(body, status),
		}
	}
	var response dcrRegistrationResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration response is not valid JSON",
		}
	}
	if strings.TrimSpace(response.ClientID) == "" {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration response is missing client_id",
		}
	}
	if !slices.Contains(response.RedirectURIs, effectiveRedirect) {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration response does not include the requested redirect URI",
		}
	}
	for _, returnedRedirect := range response.RedirectURIs {
		if err := validateRedirectURI(returnedRedirect); err != nil {
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration response contains an invalid redirect URI",
			}
		}
	}
	if response.RegistrationClientURI != "" {
		if err := validateRedirectURI(response.RegistrationClientURI); err != nil {
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration response contains an invalid registration client URI",
			}
		}
	}
	grantTypes := response.GrantTypes
	if grantTypes == nil {
		grantTypes = []string{grantTypeAuthorizationCode}
	}
	if !slices.Contains(grantTypes, grantTypeAuthorizationCode) {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration response does not support the authorization_code grant",
		}
	}
	responseTypes := response.ResponseTypes
	if responseTypes == nil {
		responseTypes = []string{responseTypeCode}
	}
	if !slices.Contains(responseTypes, responseTypeCode) {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration response does not support the code response type",
		}
	}
	authMethod := response.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = requestedMethod
		if response.ClientSecret != "" && requestedMethod == authMethodNone {
			negotiated, err := negotiateClientAuthMethod(
				meta,
				ClientRecord{Source: ClientSourceDCR, ClientID: response.ClientID, ClientSecret: response.ClientSecret},
				Config{},
				"",
				meta.TokenEndpointAuthMethodsSupported,
				"token endpoint",
			)
			if err != nil {
				return ClientRecord{}, err
			}
			authMethod = negotiated
		}
	}
	switch authMethod {
	case authMethodNone:
	case authMethodClientSecretBasic, authMethodClientSecretPost:
		if response.ClientSecret == "" {
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "dynamic client registration response is missing client_secret",
			}
		}
	default:
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "dynamic client registration response returned an unsupported token endpoint authentication method",
		}
	}
	var clientSecretExpiresAt *time.Time
	if response.ClientSecretExpiresAt > 0 {
		expiresAt := time.Unix(response.ClientSecretExpiresAt, 0).UTC()
		clientSecretExpiresAt = &expiresAt
	}
	return ClientRecord{
		Version:                 recordVersion,
		Issuer:                  meta.Issuer,
		Source:                  ClientSourceDCR,
		ClientID:                response.ClientID,
		ClientSecret:            response.ClientSecret,
		RedirectURI:             effectiveRedirect,
		TokenEndpointAuthMethod: authMethod,
		GrantTypes:              slices.Clone(grantTypes),
		ResponseTypes:           slices.Clone(responseTypes),
		RegistrationAccessToken: response.RegistrationAccessToken,
		RegistrationClientURI:   response.RegistrationClientURI,
		ClientSecretExpiresAt:   clientSecretExpiresAt,
	}, nil
}

func registrationAuthMethod(meta AuthServerMeta) (string, error) {
	supported := meta.TokenEndpointAuthMethodsSupported
	if len(supported) == 0 || slices.Contains(supported, authMethodNone) {
		return authMethodNone, nil
	}
	if slices.Contains(supported, authMethodClientSecretBasic) {
		return authMethodClientSecretBasic, nil
	}
	if slices.Contains(supported, authMethodClientSecretPost) {
		return authMethodClientSecretPost, nil
	}
	return "", &AuthError{
		Kind:    ErrKindConfiguration,
		Issuer:  meta.Issuer,
		Message: "authorization server requires an unsupported token endpoint authentication method",
	}
}

func registrationHTTPErrorMessage(body []byte, status int) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		switch payload.Error {
		case "invalid_redirect_uri":
			return "dynamic client registration rejected the redirect URI"
		case "invalid_client_metadata":
			return "dynamic client registration rejected the client metadata"
		case "invalid_software_statement":
			return "dynamic client registration rejected the software statement"
		case "unapproved_software_statement":
			return "dynamic client registration software statement is not approved"
		}
	}
	return fmt.Sprintf("dynamic client registration failed with HTTP %d", status)
}

func postRegistration(ctx context.Context, client *http.Client, endpoint string, payload []byte) ([]byte, int, error) {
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
		if err := validateHTTPSURL(req.URL.String()); err != nil {
			return errInsecureRedirect
		}
		return nil
	}
	if err := validateHTTPSURL(endpoint); err != nil {
		return nil, 0, errInsecureRedirect
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, errInsecureRedirect
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	response, err := cloned.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxMetadataResponseBytes))
		_ = response.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetadataResponseBytes+1))
	if err != nil {
		return nil, response.StatusCode, err
	}
	if len(body) > maxMetadataResponseBytes {
		return nil, response.StatusCode, errMetadataTooLarge
	}
	return body, response.StatusCode, nil
}

// ResolveClient selects the OAuth client for meta, canonicalEndpoint, and
// redirectURI in the MCP priority order: configured pre-registered credentials
// or a cached manual registration for the endpoint, then a configured Client
// ID Metadata Document when advertised, then a cached DCR registration or
// dynamic registration. It returns a typed clientRequired error when no client
// is available and a configuration error for invalid or unsupported client
// configuration.
func ResolveClient(ctx context.Context, client *http.Client, store *Store, meta AuthServerMeta, canonicalEndpoint string, cfg Config, redirectURI string) (ClientRecord, error) {
	return resolveClientAt(ctx, client, store, meta, canonicalEndpoint, cfg, redirectURI, time.Now())
}

func resolveClientAt(ctx context.Context, client *http.Client, store *Store, meta AuthServerMeta, canonicalEndpoint string, cfg Config, redirectURI string, now time.Time) (ClientRecord, error) {
	if err := ValidateConfig(&cfg); err != nil {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "OAuth configuration is invalid",
			Err:     err,
		}
	}
	if err := validateRedirectURI(redirectURI); err != nil {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "redirect URI is invalid",
			Err:     err,
		}
	}
	if strings.TrimSpace(meta.Issuer) == "" {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "authorization server issuer is required",
		}
	}
	if strings.TrimSpace(canonicalEndpoint) == "" {
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "MCP endpoint is required",
		}
	}

	if cfg.ClientID != "" {
		if !meta.AuthorizationResponseISSParameterSupported {
			return ClientRecord{}, issuerIdentificationRequiredError(meta.Issuer)
		}
		return ClientRecord{
			Version:      recordVersion,
			Issuer:       meta.Issuer,
			Source:       ClientSourceConfig,
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURI:  redirectURI,
		}, nil
	}

	var heldLock *ClientLock
	defer func() {
		if heldLock != nil {
			heldLock.Unlock()
		}
	}()

	if store != nil {
		manualLock, err := store.AcquireManualClientLock(ctx, meta.Issuer, canonicalEndpoint, redirectURI)
		if err != nil {
			return ClientRecord{}, lockWaitAuthError(meta.Issuer, "", err)
		}
		manual, found, err := manualLock.Load()
		if err != nil {
			manualLock.Unlock()
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "cached client registration could not be read",
				Err:     err,
			}
		}
		if found && manual.Source == ClientSourceManual {
			if !meta.AuthorizationResponseISSParameterSupported {
				manualLock.Unlock()
				return ClientRecord{}, issuerIdentificationRequiredError(meta.Issuer)
			}
			manualLock.Unlock()
			return manual, nil
		}
		manualLock.Unlock()
	}

	if cfg.ClientMetadataURL != "" {
		if !meta.ClientIDMetadataDocumentSupported {
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "authorization server does not support client metadata documents",
			}
		}
		if !meta.AuthorizationResponseISSParameterSupported {
			return ClientRecord{}, issuerIdentificationRequiredError(meta.Issuer)
		}
		metadata, fetched, err := loadCIMDDocument(ctx, client, cfg.ClientMetadataURL, redirectURI)
		if err != nil {
			return ClientRecord{}, authErrorWithIssuer(err, meta.Issuer)
		}
		record := ClientRecord{
			Version:     recordVersion,
			Issuer:      meta.Issuer,
			Source:      ClientSourceConfig,
			ClientID:    cfg.ClientMetadataURL,
			RedirectURI: redirectURI,
		}
		if fetched {
			record.GrantTypes = metadata.grantTypes
			record.ResponseTypes = metadata.responseTypes
		}
		return record, nil
	}

	effectiveRedirect, err := dynamicRedirectURI(meta, redirectURI)
	if err != nil {
		return ClientRecord{}, err
	}

	if store != nil {
		dcrLock, err := store.AcquireClientLock(ctx, meta.Issuer, effectiveRedirect)
		if err != nil {
			return ClientRecord{}, lockWaitAuthError(meta.Issuer, "", err)
		}
		heldLock = dcrLock
		cached, found, err := heldLock.Load()
		if err != nil {
			return ClientRecord{}, &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: "cached client registration could not be read",
				Err:     err,
			}
		}
		if found && cached.Source == ClientSourceDCR {
			if !clientSecretExpired(cached, now) {
				return cached, nil
			}
			if err := heldLock.Delete(); err != nil {
				return ClientRecord{}, &AuthError{
					Kind:    ErrKindConfiguration,
					Issuer:  meta.Issuer,
					Message: "expired cached client registration could not be removed",
					Err:     err,
				}
			}
		}
	}
	if meta.RegistrationEndpoint == "" {
		if !meta.AuthorizationResponseISSParameterSupported {
			return ClientRecord{}, issuerIdentificationRequiredError(meta.Issuer)
		}
		return ClientRecord{}, &AuthError{
			Kind:    ErrKindClientRequired,
			Issuer:  meta.Issuer,
			Message: "no client registration is available for this authorization server",
		}
	}
	record, err := registerDynamicClient(ctx, client, meta, effectiveRedirect)
	if err != nil {
		return ClientRecord{}, err
	}
	if heldLock != nil {
		if err := heldLock.Save(record); err != nil {
			if errors.Is(err, fsatomic.ErrPublished) {
				warnClientDurability(meta.Issuer)
			} else {
				return ClientRecord{}, &AuthError{
					Kind:    ErrKindConfiguration,
					Issuer:  meta.Issuer,
					Message: "dynamic client registration could not be saved",
					Err:     err,
				}
			}
		}
	}
	return record, nil
}

func warnClientDurability(issuer string) {
	slog.Warn("MCP OAuth client registration published without confirmed durability", "issuer", SanitizeURLForDisplay(issuer))
}

func warnChallengeDurability(endpoint string) {
	slog.Warn("MCP OAuth challenge record published without confirmed durability", "endpoint", SanitizeURLForDisplay(endpoint))
}

func clientSecretExpired(record ClientRecord, now time.Time) bool {
	return record.ClientSecretExpiresAt != nil && !record.ClientSecretExpiresAt.After(now)
}

func dynamicRedirectURI(meta AuthServerMeta, redirectURI string) (string, error) {
	if err := validateRedirectURI(redirectURI); err != nil {
		return "", &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "redirect URI is invalid",
			Err:     err,
		}
	}
	if meta.AuthorizationResponseISSParameterSupported {
		return redirectURI, nil
	}
	if strings.TrimSpace(meta.Issuer) == "" {
		return "", &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "issuer is required to derive an issuer-specific redirect URI",
		}
	}
	if hasIssuerRedirectSuffix(redirectURI, meta.Issuer) {
		return redirectURI, nil
	}
	derived, err := DeriveIssuerRedirectURI(redirectURI, meta.Issuer)
	if err != nil {
		return "", &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: "issuer-specific redirect URI could not be derived",
			Err:     err,
		}
	}
	return derived, nil
}

// hasIssuerRedirectSuffix keeps issuer-specific redirect derivation
// idempotent so a redirect URI already derived for meta.Issuer is used as-is.
func hasIssuerRedirectSuffix(redirectURI, issuer string) bool {
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/"+issuerRedirectKey(issuer))
}

func issuerIdentificationRequiredError(issuer string) *AuthError {
	return &AuthError{
		Kind:    ErrKindConfiguration,
		Issuer:  issuer,
		Message: "issuer identification is required for pre-registered or client metadata clients",
	}
}

func authErrorWithIssuer(err error, issuer string) error {
	if authErr, ok := errors.AsType[*AuthError](err); ok {
		if authErr.Issuer != "" {
			return authErr
		}
		clone := *authErr
		clone.Issuer = issuer
		return &clone
	}
	return &AuthError{
		Kind:    ErrKindConfiguration,
		Issuer:  issuer,
		Message: "client metadata document validation failed",
		Err:     err,
	}
}

// NegotiateTokenEndpointAuthMethod selects the client authentication method
// for the token endpoint. A method recorded for the client wins over the
// authorization server's advertised methods; otherwise confidential clients
// prefer client_secret_basic and public clients use none.
func NegotiateTokenEndpointAuthMethod(meta AuthServerMeta, rec ClientRecord, cfg Config) (string, error) {
	return negotiateClientAuthMethod(meta, rec, cfg, rec.TokenEndpointAuthMethod, meta.TokenEndpointAuthMethodsSupported, "token endpoint")
}

// NegotiateRevocationAuthMethod selects the client authentication method for
// the revocation endpoint. A method recorded for the client wins over the
// authorization server's advertised revocation methods; otherwise public
// clients use none and confidential clients default to client_secret_basic.
func NegotiateRevocationAuthMethod(meta AuthServerMeta, rec ClientRecord, cfg Config) (string, error) {
	return negotiateClientAuthMethod(meta, rec, cfg, rec.RevocationAuthMethod, meta.RevocationEndpointAuthMethodsSupported, "revocation endpoint")
}

func negotiateClientAuthMethod(meta AuthServerMeta, rec ClientRecord, cfg Config, clientMethod string, supported []string, endpointName string) (string, error) {
	clientSecret := clientAuthSecret(rec, cfg)
	if clientMethod != "" {
		if !supportedClientAuthMethod(clientMethod) {
			return "", &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: endpointName + " client authentication method is unsupported",
			}
		}
		return clientMethod, nil
	}
	if clientSecret != "" {
		if len(supported) == 0 {
			return authMethodClientSecretBasic, nil
		}
		switch {
		case slices.Contains(supported, authMethodClientSecretBasic):
			return authMethodClientSecretBasic, nil
		case slices.Contains(supported, authMethodClientSecretPost):
			return authMethodClientSecretPost, nil
		default:
			return "", &AuthError{
				Kind:    ErrKindConfiguration,
				Issuer:  meta.Issuer,
				Message: endpointName + " client authentication method is unsupported",
			}
		}
	}
	if len(supported) > 0 && !slices.Contains(supported, authMethodNone) {
		return "", &AuthError{
			Kind:    ErrKindConfiguration,
			Issuer:  meta.Issuer,
			Message: endpointName + " client authentication method is unsupported",
		}
	}
	return authMethodNone, nil
}

func supportedClientAuthMethod(method string) bool {
	switch method {
	case authMethodNone, authMethodClientSecretBasic, authMethodClientSecretPost:
		return true
	default:
		return false
	}
}

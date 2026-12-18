package mcpauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	tokenTestRedirectURI = "http://127.0.0.1:18901/mcp-oauth/callback"
	tokenTestResource    = "https://mcp.example.test/mcp"
)

func tokenTestMeta(server *oauthTestServer) AuthServerMeta {
	return AuthServerMeta{
		Issuer:                        server.URL,
		AuthorizationEndpoint:         server.URL + "/authorize",
		TokenEndpoint:                 server.URL + "/token",
		RevocationEndpoint:            server.URL + "/revoke",
		CodeChallengeMethodsSupported: []string{"S256"},
	}
}

func tokenTestSuccessResponse() map[string]any {
	return map[string]any{
		"access_token":  "access-token-marker",
		"refresh_token": "refresh-token-marker",
		"token_type":    "Bearer",
		"scope":         "read write",
		"expires_in":    3600,
	}
}

func tokenTestForm(t *testing.T, request oauthRecordedRequest) url.Values {
	t.Helper()
	form, err := url.ParseQuery(string(request.Body))
	if err != nil {
		t.Fatalf("parse form body: %v", err)
	}
	return form
}

func tokenTestAssertForm(t *testing.T, form url.Values, want map[string]string) {
	t.Helper()
	if len(form) != len(want) {
		gotKeys := make([]string, 0, len(form))
		for key := range form {
			gotKeys = append(gotKeys, key)
		}
		wantKeys := make([]string, 0, len(want))
		for key := range want {
			wantKeys = append(wantKeys, key)
		}
		slices.Sort(gotKeys)
		slices.Sort(wantKeys)
		t.Fatalf("form keys = %v, want %v", gotKeys, wantKeys)
	}
	for key, wantValue := range want {
		values, ok := form[key]
		if !ok {
			t.Fatalf("form is missing %q", key)
		}
		if len(values) != 1 || values[0] != wantValue {
			t.Fatalf("form[%q] = %v, want [%q]", key, values, wantValue)
		}
	}
}

func tokenTestRequireFormRequest(t *testing.T, request oauthRecordedRequest, wantPath string) url.Values {
	t.Helper()
	if request.Method != http.MethodPost {
		t.Fatalf("request method = %q, want POST", request.Method)
	}
	if request.Path != wantPath {
		t.Fatalf("request path = %q, want %q", request.Path, wantPath)
	}
	if contentType := request.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		t.Fatalf("request Content-Type = %q, want application/x-www-form-urlencoded", contentType)
	}
	return tokenTestForm(t, request)
}

func tokenTestBasicCredentials(t *testing.T, authorization string) (string, string) {
	t.Helper()
	encoded, ok := strings.CutPrefix(authorization, "Basic ")
	if !ok {
		t.Fatalf("Authorization header = %q, want Basic scheme", authorization)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode Basic credentials: %v", err)
	}
	clientID, clientSecret, ok := strings.Cut(string(decoded), ":")
	if !ok {
		t.Fatalf("decoded Basic credentials are not client_id:client_secret")
	}
	return clientID, clientSecret
}

func TestPKCEAndState(t *testing.T) {
	t.Parallel()

	first, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	second, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE second: %v", err)
	}
	for _, pkce := range []PKCE{first, second} {
		if len(pkce.Verifier) < 43 || len(pkce.Verifier) > 128 {
			t.Fatalf("verifier length = %d, want 43..128", len(pkce.Verifier))
		}
		for i := 0; i < len(pkce.Verifier); i++ {
			c := pkce.Verifier[i]
			valid := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~'
			if !valid {
				t.Fatalf("verifier contains invalid character %q", c)
			}
		}
		sum := sha256.Sum256([]byte(pkce.Verifier))
		if want := base64.RawURLEncoding.EncodeToString(sum[:]); pkce.Challenge != want {
			t.Fatalf("challenge = %q, want %q", pkce.Challenge, want)
		}
		if strings.Contains(pkce.Challenge, "=") {
			t.Fatalf("challenge = %q, must be unpadded base64url", pkce.Challenge)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(pkce.Challenge)
		if err != nil {
			t.Fatalf("decode challenge: %v", err)
		}
		if len(decoded) != sha256.Size {
			t.Fatalf("decoded challenge length = %d, want %d", len(decoded), sha256.Size)
		}
	}
	if first.Verifier == second.Verifier || first.Challenge == second.Challenge {
		t.Fatalf("NewPKCE produced duplicate PKCE values")
	}

	states := make(map[string]bool)
	for range 8 {
		state, err := NewState()
		if err != nil {
			t.Fatalf("NewState: %v", err)
		}
		if len(state) < 32 {
			t.Fatalf("state length = %d, want at least 32", len(state))
		}
		if states[state] {
			t.Fatalf("NewState produced duplicate state %q", state)
		}
		states[state] = true
	}
}

func TestBuildAuthorizationURL(t *testing.T) {
	t.Parallel()

	meta := AuthServerMeta{
		Issuer:                "https://issuer.example.test",
		AuthorizationEndpoint: "https://issuer.example.test/authorize",
	}
	const (
		clientID    = "client-marker"
		state       = "state-marker"
		challenge   = "challenge-marker"
		resource    = "https://mcp.example.test/mcp"
		redirectURI = tokenTestRedirectURI
	)

	rawURL, err := BuildAuthorizationURL(meta, Config{}, clientID, redirectURI, state, challenge, []string{"read", "write"}, resource)
	if err != nil {
		t.Fatalf("BuildAuthorizationURL: %v", err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "issuer.example.test" || parsed.Path != "/authorize" {
		t.Fatalf("authorization URL = %q", rawURL)
	}
	query := parsed.Query()
	tokenTestAssertForm(t, query, map[string]string{
		"response_type":         "code",
		"client_id":             clientID,
		"redirect_uri":          redirectURI,
		"scope":                 "read write",
		"state":                 state,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"resource":              resource,
	})
	for key, values := range query {
		if len(values) != 1 || values[0] == "" {
			t.Fatalf("authorization query[%q] = %v, want one non-empty value", key, values)
		}
	}

	rawURL, err = BuildAuthorizationURL(meta, Config{}, clientID, redirectURI, state, challenge, nil, "")
	if err != nil {
		t.Fatalf("BuildAuthorizationURL optional fields: %v", err)
	}
	parsed, err = url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	query = parsed.Query()
	tokenTestAssertForm(t, query, map[string]string{
		"response_type":         "code",
		"client_id":             clientID,
		"redirect_uri":          redirectURI,
		"state":                 state,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
	})
	if _, present := query["scope"]; present {
		t.Fatalf("empty scope parameter must be omitted")
	}
	if _, present := query["resource"]; present {
		t.Fatalf("empty resource parameter must be omitted")
	}

	rawURL, err = BuildAuthorizationURL(meta, Config{}, clientID, redirectURI, state, challenge, []string{"read", "read", "write"}, resource)
	if err != nil {
		t.Fatalf("BuildAuthorizationURL duplicate scopes: %v", err)
	}
	parsed, err = url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	if values := parsed.Query()["scope"]; len(values) != 1 || values[0] != "read write" {
		t.Fatalf("scope query = %v, want [read write]", values)
	}

	invalidCases := []struct {
		name      string
		meta      AuthServerMeta
		clientID  string
		redirect  string
		state     string
		challenge string
		scopes    []string
	}{
		{name: "non-https endpoint", meta: AuthServerMeta{AuthorizationEndpoint: "http://issuer.example.test/authorize"}, clientID: clientID, redirect: redirectURI, state: state, challenge: challenge},
		{name: "empty endpoint", meta: AuthServerMeta{}, clientID: clientID, redirect: redirectURI, state: state, challenge: challenge},
		{name: "empty client id", meta: meta, clientID: " ", redirect: redirectURI, state: state, challenge: challenge},
		{name: "invalid redirect", meta: meta, clientID: clientID, redirect: "http://issuer.example.test/callback", state: state, challenge: challenge},
		{name: "empty state", meta: meta, clientID: clientID, redirect: redirectURI, state: "", challenge: challenge},
		{name: "empty challenge", meta: meta, clientID: clientID, redirect: redirectURI, state: state, challenge: ""},
		{name: "invalid scope", meta: meta, clientID: clientID, redirect: redirectURI, state: state, challenge: challenge, scopes: []string{"read write"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := BuildAuthorizationURL(tc.meta, Config{}, tc.clientID, tc.redirect, tc.state, tc.challenge, tc.scopes, "")
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		})
	}
}

func TestClientAuthFor(t *testing.T) {
	t.Parallel()

	const (
		issuer = "https://issuer.example.test"
		secret = "client-secret-marker"
	)

	t.Run("public client negotiates none for both endpoints", func(t *testing.T) {
		t.Parallel()
		meta := AuthServerMeta{Issuer: issuer}
		rec := ClientRecord{ClientID: "public-client"}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.ClientID != "public-client" || auth.ClientSecret != "" ||
			auth.TokenEndpointAuthMethod != authMethodNone || auth.RevocationAuthMethod != authMethodNone {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
	})

	t.Run("confidential client negotiates distinct methods", func(t *testing.T) {
		t.Parallel()
		meta := AuthServerMeta{
			Issuer:                                 issuer,
			TokenEndpointAuthMethodsSupported:      []string{"client_secret_basic"},
			RevocationEndpointAuthMethodsSupported: []string{"client_secret_post"},
		}
		rec := ClientRecord{ClientID: "confidential-client", ClientSecret: secret}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.ClientID != "confidential-client" || auth.ClientSecret != secret ||
			auth.TokenEndpointAuthMethod != authMethodClientSecretBasic || auth.RevocationAuthMethod != authMethodClientSecretPost {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
	})

	t.Run("config client falls back to configured secret", func(t *testing.T) {
		t.Parallel()
		rec := ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"}
		cfg := Config{ClientID: "config-client", ClientSecret: secret}
		auth, err := ClientAuthFor(AuthServerMeta{Issuer: issuer}, rec, cfg)
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.ClientSecret != secret || auth.TokenEndpointAuthMethod != authMethodClientSecretBasic {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
	})

	t.Run("missing client id and unsupported token method fail typed", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			meta AuthServerMeta
			rec  ClientRecord
		}{
			{name: "missing client id", meta: AuthServerMeta{Issuer: issuer}, rec: ClientRecord{}},
			{
				name: "unsupported token method",
				meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}},
				rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := ClientAuthFor(tc.meta, tc.rec, Config{})
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})

	t.Run("revocation negotiation failure leaves revocation method empty and blocks revocation", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			meta      AuthServerMeta
			rec       ClientRecord
			wantToken string
		}{
			{
				name: "public client with unsupported revocation methods",
				meta: AuthServerMeta{
					Issuer:                                 issuer,
					TokenEndpointAuthMethodsSupported:      []string{authMethodNone},
					RevocationEndpointAuthMethodsSupported: []string{authMethodClientSecretBasic},
				},
				rec:       ClientRecord{ClientID: "public-client"},
				wantToken: authMethodNone,
			},
			{
				name: "confidential client with unsupported revocation methods",
				meta: AuthServerMeta{
					Issuer:                                 issuer,
					TokenEndpointAuthMethodsSupported:      []string{authMethodClientSecretBasic},
					RevocationEndpointAuthMethodsSupported: []string{"private_key_jwt"},
				},
				rec:       ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
				wantToken: authMethodClientSecretBasic,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				auth, err := ClientAuthFor(tc.meta, tc.rec, Config{})
				if err != nil {
					t.Fatalf("ClientAuthFor: %v", err)
				}
				if auth.TokenEndpointAuthMethod != tc.wantToken || auth.RevocationAuthMethod != "" {
					t.Fatalf("ClientAuthFor = %+v, want token method %q and empty revocation method", auth, tc.wantToken)
				}
				err = RevokeToken(context.Background(), nil, "https://issuer.example.test/revoke", "refresh-token", "refresh_token", auth)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})
}

func TestExchangeCode_RequestFieldsAndAuth(t *testing.T) {
	t.Parallel()

	const (
		code     = "authorization-code-marker"
		verifier = "pkce-verifier-marker"
	)

	t.Run("public client sends client id without secret", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenTestSuccessResponse()))
		auth, err := ClientAuthFor(
			AuthServerMeta{Issuer: server.URL, TokenEndpoint: server.URL + "/token"},
			ClientRecord{Version: recordVersion, Issuer: server.URL, Source: ClientSourceDCR, ClientID: "public-client", RedirectURI: tokenTestRedirectURI},
			Config{},
		)
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		response, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, code, tokenTestRedirectURI, verifier, auth)
		if err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}
		if response.AccessToken != "access-token-marker" || response.RefreshToken != "refresh-token-marker" ||
			response.TokenType != "Bearer" || response.Scope != "read write" {
			t.Fatalf("TokenResponse = %+v", response)
		}
		if response.ExpiresIn == nil || *response.ExpiresIn != 3600*time.Second {
			t.Fatalf("ExpiresIn = %v, want 3600s", response.ExpiresIn)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("public client sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  tokenTestRedirectURI,
			"code_verifier": verifier,
			"resource":      tokenTestResource,
			"client_id":     "public-client",
		})
		if form.Has("client_secret") {
			t.Fatalf("public client sent client_secret")
		}
		if form.Has("state") {
			t.Fatalf("token exchange sent authorization state")
		}
		if form.Get("grant_type") == "urn:ietf:params:oauth:grant-type:token-exchange" {
			t.Fatalf("token exchange used RFC 8693 enterprise token exchange")
		}
	})

	t.Run("confidential basic uses Authorization header without form secret", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenTestSuccessResponse()))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "basic-client",
			ClientSecret: "basic-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.TokenEndpointAuthMethod != authMethodClientSecretBasic {
			t.Fatalf("token auth method = %q, want %q", auth.TokenEndpointAuthMethod, authMethodClientSecretBasic)
		}
		if _, err := ExchangeCode(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, code, tokenTestRedirectURI, verifier, auth); err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "basic-client" || clientSecret != "basic-secret-marker" {
			t.Fatalf("Basic credentials = %q:%q", clientID, clientSecret)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  tokenTestRedirectURI,
			"code_verifier": verifier,
			"resource":      tokenTestResource,
		})
		if form.Has("client_id") || form.Has("client_secret") {
			t.Fatalf("basic client sent credentials in form: %v", form)
		}
	})

	t.Run("confidential post sends secret in form", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenTestSuccessResponse()))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretPost}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "post-client",
			ClientSecret: "post-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.TokenEndpointAuthMethod != authMethodClientSecretPost {
			t.Fatalf("token auth method = %q, want %q", auth.TokenEndpointAuthMethod, authMethodClientSecretPost)
		}
		if _, err := ExchangeCode(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, code, tokenTestRedirectURI, verifier, auth); err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("post client sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  tokenTestRedirectURI,
			"code_verifier": verifier,
			"resource":      tokenTestResource,
			"client_id":     "post-client",
			"client_secret": "post-secret-marker",
		})
	})
}

func TestTokenScopeBounds(t *testing.T) {
	t.Parallel()
	tooMany := make([]string, maxChallengeScopes+1)
	for i := range tooMany {
		tooMany[i] = "sc:" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
	}
	overlong := strings.Repeat("x", maxChallengeScopeLength+1)

	t.Run("BuildAuthorizationURL rejects excess and overlong scopes", func(t *testing.T) {
		t.Parallel()
		meta := AuthServerMeta{
			Issuer:                "https://as.example.test",
			AuthorizationEndpoint: "https://as.example.test/authorize",
		}
		for _, scopes := range [][]string{tooMany, {overlong}} {
			_, err := BuildAuthorizationURL(meta, Config{}, "client-1", tokenTestRedirectURI, "state-1", "challenge-1", scopes, tokenTestResource)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		}
	})

	t.Run("ExchangeCode rejects excess, overlong, or invalid token response scope", func(t *testing.T) {
		t.Parallel()
		auth := ClientAuth{ClientID: "client-1", TokenEndpointAuthMethod: authMethodNone}
		for _, scopeStr := range []string{
			strings.Join(tooMany, " "),
			overlong,
			`valid "quoted"`,
		} {
			server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", map[string]any{
				"access_token": "tok-1",
				"token_type":   "Bearer",
				"scope":        scopeStr,
			}))
			_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code-1", tokenTestRedirectURI, "verifier-1", auth)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		}
	})

	t.Run("RefreshToken rejects excess requested or returned scopes", func(t *testing.T) {
		t.Parallel()
		auth := ClientAuth{ClientID: "client-1", TokenEndpointAuthMethod: authMethodNone}
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", map[string]any{
			"access_token": "tok-2",
			"token_type":   "Bearer",
			"scope":        strings.Join(tooMany, " "),
		}))
		_, err := RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "ref-1", tooMany, auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		_, err = RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "ref-1", []string{overlong}, auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		_, err = RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "ref-1", []string{"ok:scope"}, auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})
}

func TestRefreshToken_RequestFields(t *testing.T) {
	t.Parallel()

	const refreshToken = "refresh-token-marker"
	response := map[string]any{
		"access_token": "refreshed-access-marker",
		"token_type":   "Bearer",
		"scope":        "read write",
	}

	t.Run("confidential client sends refresh grant with scope", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", response))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "refresh-client",
			ClientSecret: "refresh-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		tokenResponse, err := RefreshToken(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, refreshToken, []string{"read", "write"}, auth)
		if err != nil {
			t.Fatalf("RefreshToken: %v", err)
		}
		if tokenResponse.AccessToken != "refreshed-access-marker" || tokenResponse.RefreshToken != "" ||
			tokenResponse.TokenType != "Bearer" || tokenResponse.Scope != "read write" || tokenResponse.ExpiresIn != nil {
			t.Fatalf("TokenResponse = %+v", tokenResponse)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "refresh-client" || clientSecret != "refresh-secret-marker" {
			t.Fatalf("Basic credentials = %q:%q", clientID, clientSecret)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": refreshToken,
			"scope":         "read write",
			"resource":      tokenTestResource,
		})
		for _, absent := range []string{"state", "redirect_uri", "code_verifier", "code", "client_id", "client_secret"} {
			if form.Has(absent) {
				t.Fatalf("refresh request sent %q", absent)
			}
		}
	})

	t.Run("public client omits empty scope", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", response))
		meta := tokenTestMeta(server)
		rec := ClientRecord{
			Version:     recordVersion,
			Issuer:      server.URL,
			Source:      ClientSourceDCR,
			ClientID:    "public-refresh-client",
			RedirectURI: tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		tokenResponse, err := RefreshToken(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, refreshToken, nil, auth)
		if err != nil {
			t.Fatalf("RefreshToken: %v", err)
		}
		if tokenResponse.RefreshToken != "" || tokenResponse.ExpiresIn != nil {
			t.Fatalf("TokenResponse = %+v", tokenResponse)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("public client sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": refreshToken,
			"resource":      tokenTestResource,
			"client_id":     "public-refresh-client",
		})
		if form.Has("scope") {
			t.Fatalf("empty scope must be omitted from refresh request")
		}
	})
}

func TestTokenErrorsSanitized(t *testing.T) {
	t.Parallel()

	auth := ClientAuth{ClientID: "error-client", TokenEndpointAuthMethod: authMethodNone}
	cases := []struct {
		name     string
		status   int
		body     string
		markers  []string
		wantKind AuthErrorKind
	}{
		{
			name:     "bad request body",
			status:   http.StatusBadRequest,
			body:     `{"error":"invalid_grant","error_description":"authorization code code-secret-400 token token-secret-400"}`,
			markers:  []string{"code-secret-400", "token-secret-400"},
			wantKind: ErrKindReauthRequired,
		},
		{
			name:     "unauthorized body",
			status:   http.StatusUnauthorized,
			body:     `{"error":"invalid_client","error_description":"client_secret secret-401 token token-secret-401"}`,
			markers:  []string{"secret-401", "token-secret-401"},
			wantKind: ErrKindClientRequired,
		},
		{
			name:     "server error body",
			status:   http.StatusInternalServerError,
			body:     `authorization code code-secret-500 token token-secret-500`,
			markers:  []string{"code-secret-500", "token-secret-500"},
			wantKind: ErrKindTransient,
		},
		{
			name:     "unknown error code body",
			status:   http.StatusBadRequest,
			body:     `{"error":"raw-error-code-marker","error_description":"raw-description-marker"}`,
			markers:  []string{"raw-error-code-marker", "raw-description-marker"},
			wantKind: ErrKindConfiguration,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
				Status:  tc.status,
				Body:    tc.body,
				Headers: map[string]string{"Content-Type": "application/json"},
			}))
			_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "auth-code", tokenTestRedirectURI, "verifier", auth)
			requireAuthErrorKind(t, err, tc.wantKind)
			for _, marker := range tc.markers {
				if !strings.Contains(tc.body, marker) {
					t.Fatalf("test body does not contain marker %q", marker)
				}
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("token error leaked body marker %q: %v", marker, err)
				}
			}
		})
	}

	t.Run("refresh error body is sanitized", func(t *testing.T) {
		t.Parallel()
		const marker = "refresh-error-secret-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
			Status:  http.StatusBadRequest,
			Body:    `{"error":"invalid_grant","error_description":"` + marker + `"}`,
			Headers: map[string]string{"Content-Type": "application/json"},
		}))
		_, err := RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "refresh-token", nil, auth)
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("refresh error leaked body: %v", err)
		}
	})

	t.Run("revocation error body is sanitized", func(t *testing.T) {
		t.Parallel()
		const marker = "revocation-error-secret-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{
			Status:  http.StatusBadRequest,
			Body:    `{"error":"invalid_request","error_description":"` + marker + `"}`,
			Headers: map[string]string{"Content-Type": "application/json"},
		}))
		err := RevokeToken(context.Background(), server.Client, server.URL+"/revoke", "refresh-token", "refresh_token", ClientAuth{ClientID: "revoke-client", RevocationAuthMethod: authMethodNone})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("revocation error leaked body: %v", err)
		}
	})
}

func TestTokenResponseValidation(t *testing.T) {
	t.Parallel()

	auth := ClientAuth{ClientID: "validation-client", TokenEndpointAuthMethod: authMethodNone}
	base := map[string]any{
		"access_token": "access-token-marker",
		"token_type":   "Bearer",
	}
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed JSON", body: `{`},
		{name: "missing access token", body: `{"token_type":"Bearer"}`},
		{name: "missing token type", body: `{"access_token":"access-token-marker"}`},
		{name: "non-bearer token type", body: `{"access_token":"access-token-marker","token_type":"mac"}`},
		{name: "invalid expires_in", body: `{"access_token":"access-token-marker","token_type":"Bearer","expires_in":"soon"}`},
		{name: "negative expires_in", body: `{"access_token":"access-token-marker","token_type":"Bearer","expires_in":-1}`},
		{name: "whitespace in access token", body: `{"access_token":"access token","token_type":"Bearer"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
				Body:    tc.body,
				Headers: map[string]string{"Content-Type": "application/json"},
			}))
			_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		})
	}

	t.Run("missing expires_in yields nil expiry", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", base))
		response, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
		if err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}
		if response.AccessToken != "access-token-marker" || response.TokenType != "Bearer" || response.ExpiresIn != nil {
			t.Fatalf("TokenResponse = %+v", response)
		}
	})

	t.Run("oversized response rejected without body leak", func(t *testing.T) {
		t.Parallel()
		const marker = "oversized-token-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
			Body: marker + strings.Repeat("x", maxTokenResponseBytes),
		}))
		_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("oversized token response leaked body: %v", err)
		}
	})

	t.Run("oversized error responses preserve status classification", func(t *testing.T) {
		t.Parallel()
		const marker = "oversized-error-marker"
		cases := []struct {
			name     string
			status   int
			wantKind AuthErrorKind
		}{
			{name: "server error", status: http.StatusServiceUnavailable, wantKind: ErrKindTransient},
			{name: "rate limited", status: http.StatusTooManyRequests, wantKind: ErrKindTransient},
			{name: "request timeout", status: http.StatusRequestTimeout, wantKind: ErrKindTransient},
			{name: "unauthorized", status: http.StatusUnauthorized, wantKind: ErrKindReauthRequired},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
					Status: tc.status,
					Body:   marker + strings.Repeat("x", maxTokenResponseBytes),
				}))
				_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
				requireAuthErrorKind(t, err, tc.wantKind)
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("oversized error response leaked body: %v", err)
				}
			})
		}
	})
}

func TestRevokeToken(t *testing.T) {
	t.Parallel()

	const tokenMarker = "refresh-token-marker"

	t.Run("uses separately negotiated revocation method and endpoint", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		meta.RevocationEndpointAuthMethodsSupported = []string{authMethodClientSecretPost}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "revoke-client",
			ClientSecret: "revoke-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.TokenEndpointAuthMethod != authMethodClientSecretBasic || auth.RevocationAuthMethod != authMethodClientSecretPost {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
		if err := RevokeToken(context.Background(), server.Client, meta.RevocationEndpoint, tokenMarker, "refresh_token", auth); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/revoke")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("post revocation auth sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"token":           tokenMarker,
			"token_type_hint": "refresh_token",
			"client_id":       "revoke-client",
			"client_secret":   "revoke-secret-marker",
		})
	})

	t.Run("basic revocation auth omits hint when empty", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		meta := tokenTestMeta(server)
		meta.RevocationEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "revoke-basic-client",
			ClientSecret: "revoke-basic-secret",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if err := RevokeToken(context.Background(), server.Client, meta.RevocationEndpoint, tokenMarker, "", auth); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/revoke")
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "revoke-basic-client" || clientSecret != "revoke-basic-secret" {
			t.Fatalf("Basic credentials = %q:%q", clientID, clientSecret)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"token": tokenMarker,
		})
	})

	t.Run("public revocation auth sends client id only", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		meta := tokenTestMeta(server)
		meta.RevocationEndpointAuthMethodsSupported = []string{authMethodNone}
		rec := ClientRecord{
			Version:     recordVersion,
			Issuer:      server.URL,
			Source:      ClientSourceDCR,
			ClientID:    "revoke-public-client",
			RedirectURI: tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if err := RevokeToken(context.Background(), server.Client, meta.RevocationEndpoint, tokenMarker, "refresh_token", auth); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/revoke")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("public revocation auth sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"token":           tokenMarker,
			"token_type_hint": "refresh_token",
			"client_id":       "revoke-public-client",
		})
	})
}

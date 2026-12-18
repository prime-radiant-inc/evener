package mcpauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	flowTestEndpoint = "https://mcp.example.test/mcp"
	flowTestName     = "docs"
)

var flowTestBaseTime = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

type flowTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *flowTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *flowTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type flowResolveCall struct {
	Name string
	CWD  string
}

type flowFakeResolver struct {
	mu      sync.Mutex
	resolve func(ctx context.Context, name, cwd string) (ResolvedServer, error)
	calls   []flowResolveCall
}

func (r *flowFakeResolver) Resolve(ctx context.Context, name, cwd string) (ResolvedServer, error) {
	r.mu.Lock()
	r.calls = append(r.calls, flowResolveCall{Name: name, CWD: cwd})
	fn := r.resolve
	r.mu.Unlock()
	if fn == nil {
		return ResolvedServer{}, errors.New("resolver not configured")
	}
	return fn(ctx, name, cwd)
}

func (r *flowFakeResolver) recordedCalls() []flowResolveCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func flowTestResolved(t *testing.T, name, endpoint string, cfg Config) ResolvedServer {
	t.Helper()
	canonical, err := CanonicalEndpoint(endpoint)
	if err != nil {
		t.Fatalf("CanonicalEndpoint(%q): %v", endpoint, err)
	}
	return ResolvedServer{
		Name:        name,
		Endpoint:    canonical,
		Fingerprint: EndpointFingerprint(canonical, &cfg),
		OAuth:       cfg,
	}
}

func newFlowTestService(t *testing.T, server *oauthTestServer, resolver *flowFakeResolver) (*Service, *Store, string, *flowTestClock) {
	t.Helper()
	store, root := newStoreTestRoot(t)
	clock := &flowTestClock{now: flowTestBaseTime}
	svc := NewService(store, server.Client, resolver.Resolve)
	svc.Now = clock.Now
	return svc, store, root, clock
}

func flowTestAuthMetadata(issuer string, edit func(map[string]any)) map[string]any {
	meta := oauthAuthServerMetadata(issuer)
	if edit != nil {
		edit(meta)
	}
	return meta
}

func flowTestProtectedResource(resource string, scopes []string, issuers ...string) map[string]any {
	payload := map[string]any{
		"resource":              resource,
		"authorization_servers": issuers,
	}
	if len(scopes) > 0 {
		payload["scopes_supported"] = scopes
	}
	return payload
}

func flowTestTokenSuccess(accessToken, refreshToken, scope string) map[string]any {
	body := map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   3600,
	}
	if refreshToken != "" {
		body["refresh_token"] = refreshToken
	}
	if scope != "" {
		body["scope"] = scope
	}
	return body
}

func flowTestChallenge(endpoint, fingerprint, metadataURL string, scopes, required []string, observedAt time.Time) ChallengeRecord {
	return ChallengeRecord{
		Endpoint:            endpoint,
		ConfigFingerprint:   fingerprint,
		ResourceMetadataURL: metadataURL,
		Scopes:              scopes,
		RequiredScopes:      required,
		ObservedAt:          observedAt,
	}
}

func saveFlowTestChallenge(t *testing.T, store *Store, record ChallengeRecord) {
	t.Helper()
	if err := store.SaveChallenge(record); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}
}

func flowTestAuthQuery(t *testing.T, rawURL string) url.Values {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	return parsed.Query()
}

func flowTestAuthEndpoint(t *testing.T, rawURL string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	return parsed
}

func flowTestCodeRedirect(t *testing.T, redirectURI, code, state, issuer string) string {
	t.Helper()
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		t.Fatalf("parse redirect URI: %v", err)
	}
	query := parsed.Query()
	if code != "" {
		query.Set("code", code)
	}
	if state != "" {
		query.Set("state", state)
	}
	if issuer != "" {
		query.Set("iss", issuer)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func flowTestErrorRedirect(t *testing.T, redirectURI, state, issuer, errorCode, description string) string {
	t.Helper()
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		t.Fatalf("parse redirect URI: %v", err)
	}
	query := parsed.Query()
	query.Set("error", errorCode)
	if description != "" {
		query.Set("error_description", description)
	}
	if state != "" {
		query.Set("state", state)
	}
	if issuer != "" {
		query.Set("iss", issuer)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func flowTestRequestsAt(server *oauthTestServer, path string) []oauthRecordedRequest {
	var matched []oauthRecordedRequest
	for _, request := range server.Requests() {
		if request.Path == path {
			matched = append(matched, request)
		}
	}
	return matched
}

func flowTestStoreFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if mode := info.Mode().Perm(); mode&0o077 != 0 {
				t.Errorf("directory %s mode = %04o, want owner-only", path, mode)
			}
			return nil
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("file %s mode = %04o, want 0600", path, mode)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = data
		return nil
	}); err != nil {
		t.Fatalf("walk store: %v", err)
	}
	return files
}

func flowTestFlow(t *testing.T, svc *Service, flowID string) loginFlow {
	t.Helper()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	flow, ok := svc.flows[flowID]
	if !ok {
		t.Fatalf("flow %q not found", flowID)
	}
	return *flow
}

func flowTestFlowCount(svc *Service) int {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return len(svc.flows)
}

func seedFlowToken(t *testing.T, store *Store, record TokenRecord) {
	t.Helper()
	if record.Version == 0 {
		record.Version = recordVersion
	}
	if record.Resource == "" {
		record.Resource = flowTestEndpoint
	}
	if record.TokenEndpoint == "" {
		record.TokenEndpoint = record.Issuer + "/token"
	}
	if record.AccessToken == "" {
		record.AccessToken = "stored-access-token"
	}
	if record.TokenType == "" {
		record.TokenType = "Bearer"
	}
	if record.State == "" {
		record.State = TokenStateOK
	}
	if record.TokenEndpointAuthMethod == "" {
		record.TokenEndpointAuthMethod = authMethodNone
	}
	saveStoreTestToken(t, store, record)
}

func TestServiceBeginCompleteLogin(t *testing.T) {
	t.Parallel()

	cfg := Config{ClientID: "config-client"}
	script := newOAuthScript().
		handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"prm:scope"}, "{{base}}")).
		handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
			meta["revocation_endpoint"] = "{{base}}/revoke"
		})).
		handleJSON("/token", flowTestTokenSuccess("access-token-1", "refresh-token-1", "files:read files:write"))
	server := startTLSOAuthTestServer(t, script)

	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
	}}
	svc, store, root, clock := newFlowTestService(t, server, resolver)
	fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
	saveFlowTestChallenge(t, store, flowTestChallenge(
		flowTestEndpoint, fingerprint, server.URL+"/prm",
		[]string{"files:read", "files:write"}, nil, clock.Now(),
	))

	login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
		Name:                        flowTestName,
		CWD:                         "/workspace/docs",
		ExpectedEndpointFingerprint: fingerprint,
	})
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	if login.Name != flowTestName || login.ClientRequired {
		t.Fatalf("login response = %+v", login)
	}
	if login.ClientRequired || login.AuthURL == "" || login.FlowID == "" {
		t.Fatalf("login response missing flow fields: %+v", login)
	}
	if login.RedirectURI != DefaultRedirectURI {
		t.Fatalf("RedirectURI = %q, want %q", login.RedirectURI, DefaultRedirectURI)
	}
	if login.Continuation != "" {
		t.Fatalf("Continuation = %q, want empty", login.Continuation)
	}
	if login.Issuer != server.URL {
		t.Fatalf("Issuer = %q, want %q", login.Issuer, server.URL)
	}
	if login.Resource != flowTestEndpoint {
		t.Fatalf("Resource = %q, want %q", login.Resource, flowTestEndpoint)
	}
	wantScopes := []string{"files:read", "files:write"}
	if !slices.Equal(login.Scopes, wantScopes) {
		t.Fatalf("Scopes = %v, want %v", login.Scopes, wantScopes)
	}

	flow := flowTestFlow(t, svc, login.FlowID)
	if flow.verifier == "" || flow.state == "" {
		t.Fatalf("flow missing PKCE verifier or state: verifier=%q state=%q", flow.verifier, flow.state)
	}
	authorizeURL := flowTestAuthEndpoint(t, login.AuthURL)
	if authorizeURL.Scheme+"://"+authorizeURL.Host != server.URL || authorizeURL.Path != "/authorize" {
		t.Fatalf("authorize URL endpoint = %q, want %q", authorizeURL.String(), server.URL+"/authorize")
	}
	query := authorizeURL.Query()
	wantQuery := map[string]string{
		"response_type":         "code",
		"client_id":             "config-client",
		"redirect_uri":          DefaultRedirectURI,
		"scope":                 "files:read files:write",
		"state":                 flow.state,
		"code_challenge_method": "S256",
		"resource":              flowTestEndpoint,
	}
	for name, want := range wantQuery {
		if got := query.Get(name); got != want {
			t.Fatalf("authorize query %s = %q, want %q", name, got, want)
		}
	}
	challenge := query.Get("code_challenge")
	if challenge == "" {
		t.Fatal("authorize query missing code_challenge")
	}
	sum := sha256.Sum256([]byte(flow.verifier))
	if wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:]); challenge != wantChallenge {
		t.Fatalf("code_challenge = %q, want S256(%q) = %q", challenge, flow.verifier, wantChallenge)
	}
	if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/prm", "/.well-known/oauth-authorization-server"}) {
		t.Fatalf("request paths before completion = %v", paths)
	}

	complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
		Name:        flowTestName,
		FlowID:      login.FlowID,
		RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "auth-code-1", flow.state, server.URL),
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	if complete != (CompleteResponse{Name: flowTestName}) {
		t.Fatalf("complete response = %+v", complete)
	}
	if count := flowTestFlowCount(svc); count != 0 {
		t.Fatalf("flow count after completion = %d, want 0", count)
	}

	wantPaths := []string{
		"/prm",
		"/.well-known/oauth-authorization-server",
		"/prm",
		"/.well-known/oauth-authorization-server",
		"/token",
	}
	if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
		t.Fatalf("request paths = %v, want %v", paths, wantPaths)
	}
	tokenRequests := flowTestRequestsAt(server, "/token")
	if len(tokenRequests) != 1 {
		t.Fatalf("token requests = %d, want 1", len(tokenRequests))
	}
	form := tokenTestForm(t, tokenRequests[0])
	wantForm := map[string]string{
		"grant_type":    "authorization_code",
		"code":          "auth-code-1",
		"redirect_uri":  DefaultRedirectURI,
		"code_verifier": flow.verifier,
		"resource":      flowTestEndpoint,
		"client_id":     "config-client",
	}
	if len(form) != len(wantForm) {
		t.Fatalf("token form keys = %v, want %v", form, wantForm)
	}
	for name, want := range wantForm {
		if got := form.Get(name); got != want {
			t.Fatalf("token form %s = %q, want %q", name, got, want)
		}
	}

	record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if !found {
		t.Fatal("token record was not stored")
	}
	wantExpiry := clock.Now().Add(time.Hour)
	if record.Version != recordVersion ||
		record.Issuer != server.URL ||
		record.Endpoint != flowTestEndpoint ||
		record.Resource != flowTestEndpoint ||
		record.TokenEndpoint != server.URL+"/token" ||
		record.RevocationEndpoint != server.URL+"/revoke" ||
		record.TokenEndpointAuthMethod != authMethodNone ||
		record.ClientID != "config-client" ||
		record.ClientSource != ClientSourceConfig ||
		record.RedirectURI != DefaultRedirectURI ||
		!slices.Equal(record.RequestedScopes, wantScopes) ||
		!slices.Equal(record.GrantedScopes, wantScopes) ||
		len(record.PendingRequiredScopes) != 0 ||
		len(record.DeniedScopeSets) != 0 ||
		record.SignInGeneration != 1 ||
		record.AccessToken != "access-token-1" ||
		record.RefreshToken != "refresh-token-1" ||
		record.TokenType != "Bearer" ||
		record.State != TokenStateOK ||
		record.Expiry == nil ||
		!record.Expiry.Equal(wantExpiry) {
		t.Fatalf("stored token record = %+v, want expiry %v", record, wantExpiry)
	}

	files := flowTestStoreFiles(t, root)
	if len(files) == 0 {
		t.Fatal("store contains no files")
	}
	for path, data := range files {
		for name, marker := range map[string][]byte{
			"verifier": []byte(flow.verifier),
			"state":    []byte(flow.state),
			"code":     []byte("auth-code-1"),
		} {
			if bytes.Contains(data, marker) {
				t.Fatalf("store file %s contains %s marker", path, name)
			}
		}
	}
	tokenPath := storeTestTokenPath(root, server.URL, flowTestEndpoint)
	tokenData, ok := files[tokenPath]
	if !ok {
		t.Fatalf("token record file %s not found in %v", tokenPath, files)
	}
	var tokenPayload map[string]any
	if err := json.Unmarshal(tokenData, &tokenPayload); err != nil {
		t.Fatalf("decode token record: %v", err)
	}
	for _, forbidden := range []string{"verifier", "code_verifier"} {
		if _, present := tokenPayload[forbidden]; present {
			t.Fatalf("token record contains %q field", forbidden)
		}
	}
}

func TestServiceContinuationPreservesIssuer(t *testing.T) {
	t.Parallel()

	t.Run("client required continuation completes at same issuer", func(t *testing.T) {
		t.Parallel()
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		cfg := Config{Scopes: []string{"docs:read"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}"+issuerASuffix, "{{base}}"+issuerBSuffix)).
			handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata("{{base}}"+issuerASuffix, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-a"
				meta["token_endpoint"] = "{{base}}/token-a"
				meta["authorization_response_iss_parameter_supported"] = true
				meta["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
			})).
			handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata("{{base}}"+issuerBSuffix, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-b"
				meta["token_endpoint"] = "{{base}}/token-b"
				meta["authorization_response_iss_parameter_supported"] = true
				meta["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
			})).
			handleJSON("/token-a", flowTestTokenSuccess("access-a", "refresh-a", "docs:read")).
			handleJSON("/token-b", flowTestTokenSuccess("access-b", "refresh-b", "docs:read"))
		server := startTLSOAuthTestServer(t, script)
		issuerB := server.URL + issuerBSuffix

		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, root, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace/docs",
			Issuer: issuerB,
		})
		if err != nil {
			t.Fatalf("BeginLogin clientRequired: %v", err)
		}
		if !first.ClientRequired || first.Continuation == "" || first.FlowID != "" || first.AuthURL != "" {
			t.Fatalf("clientRequired response = %+v", first)
		}
		if first.Issuer != issuerB {
			t.Fatalf("clientRequired Issuer = %q, want %q", first.Issuer, issuerB)
		}
		if first.Resource != flowTestEndpoint {
			t.Fatalf("clientRequired Resource = %q, want %q", first.Resource, flowTestEndpoint)
		}
		if first.RedirectURI != DefaultRedirectURI {
			t.Fatalf("clientRequired RedirectURI = %q, want %q", first.RedirectURI, DefaultRedirectURI)
		}
		if !slices.Equal(first.Scopes, []string{"docs:read"}) {
			t.Fatalf("clientRequired Scopes = %v, want [docs:read]", first.Scopes)
		}
		if _, found, err := store.LoadClient(issuerB, DefaultRedirectURI); err != nil || found {
			t.Fatalf("client cache before completion: found=%v err=%v, want absent", found, err)
		}

		retry, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-b",
			ClientSecret: "manual-secret-b",
		})
		if err != nil {
			t.Fatalf("BeginLogin continuation: %v", err)
		}
		if retry.ClientRequired || retry.FlowID == "" || retry.AuthURL == "" || retry.Continuation != "" {
			t.Fatalf("continuation response = %+v", retry)
		}
		if retry.Issuer != issuerB {
			t.Fatalf("continuation Issuer = %q, want %q", retry.Issuer, issuerB)
		}
		if !slices.Equal(retry.Scopes, []string{"docs:read"}) {
			t.Fatalf("continuation Scopes = %v, want [docs:read]", retry.Scopes)
		}
		authURL := flowTestAuthEndpoint(t, retry.AuthURL)
		if authURL.Scheme+"://"+authURL.Host != server.URL || authURL.Path != "/authorize-b" {
			t.Fatalf("authorize URL endpoint = %q, want %q", authURL.String(), server.URL+"/authorize-b")
		}
		if got := authURL.Query().Get("client_id"); got != "manual-b" {
			t.Fatalf("authorize client_id = %q, want manual-b", got)
		}
		if got := authURL.Query().Get("scope"); got != "docs:read" {
			t.Fatalf("authorize scope = %q, want docs:read", got)
		}
		if _, found, err := store.LoadClient(issuerB, DefaultRedirectURI); err != nil || found {
			t.Fatalf("manual client cached before exchange: found=%v err=%v, want absent", found, err)
		}

		flow := flowTestFlow(t, svc, retry.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      retry.FlowID,
			RedirectURL: flowTestCodeRedirect(t, retry.RedirectURI, "code-b", flow.state, issuerB),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("complete response = %+v", complete)
		}
		if len(flowTestRequestsAt(server, "/token-a")) != 0 {
			t.Fatal("token request was sent to the wrong issuer")
		}
		tokenRequests := flowTestRequestsAt(server, "/token-b")
		if len(tokenRequests) != 1 {
			t.Fatalf("issuer B token requests = %d, want 1", len(tokenRequests))
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("manual-b:manual-secret-b"))
		if got := tokenRequests[0].Header.Get("Authorization"); got != wantAuth {
			t.Fatalf("token Authorization header = %q, want basic auth for manual client", got)
		}
		form := tokenTestForm(t, tokenRequests[0])
		if form.Get("grant_type") != "authorization_code" || form.Get("code") != "code-b" || form.Get("redirect_uri") != DefaultRedirectURI {
			t.Fatalf("token form = %v", form)
		}

		record, found, err := store.LoadToken(issuerB, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken(issuerB): found=%v err=%v", found, err)
		}
		if record.Issuer != issuerB ||
			record.ClientID != "manual-b" ||
			record.ClientSource != ClientSourceManual ||
			record.TokenEndpoint != server.URL+"/token-b" ||
			record.TokenEndpointAuthMethod != authMethodClientSecretBasic ||
			record.RedirectURI != DefaultRedirectURI ||
			!slices.Equal(record.RequestedScopes, []string{"docs:read"}) ||
			!slices.Equal(record.GrantedScopes, []string{"docs:read"}) ||
			record.SignInGeneration != 1 {
			t.Fatalf("stored token record = %+v", record)
		}
		cached, found, err := store.LoadClient(issuerB, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient(manual): found=%v err=%v", found, err)
		}
		if cached.Source != ClientSourceManual ||
			cached.ClientID != "manual-b" ||
			cached.ClientSecret != "manual-secret-b" ||
			cached.Issuer != issuerB ||
			cached.RedirectURI != DefaultRedirectURI ||
			cached.TokenEndpointAuthMethod != authMethodClientSecretBasic {
			t.Fatalf("cached manual client = %+v", cached)
		}
		if modes := flowTestStoreFiles(t, root); len(modes) == 0 {
			t.Fatal("store contains no files")
		}
	})

	t.Run("continuation carries prmURL after challenge expires and refreshes challenge ObservedAt on reuse", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handle("/mcp", oauthScriptResponse{Status: http.StatusOK, Body: `{}`}).
			handleJSON("/custom-prm", flowTestProtectedResource("{{base}}/mcp", []string{"custom:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handle("/token",
				oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_client"}},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-ok", "refresh-ok", "custom:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(endpoint, &cfg)
		t0 := clock.Now()
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, fingerprint, server.URL+"/custom-prm", []string{"custom:read"}, nil, t0))

		clock.Advance(10 * time.Minute)
		t1 := clock.Now()
		first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin(first): %v", err)
		}
		if !first.ClientRequired || first.Continuation == "" {
			t.Fatalf("first = %+v, want clientRequired continuation", first)
		}
		refreshedChallenge, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge after reuse = (%+v, %v, %v)", refreshedChallenge, found, err)
		}
		if !refreshedChallenge.ObservedAt.Equal(t1) {
			t.Fatalf("challenge ObservedAt after reuse = %v, want refreshed %v", refreshedChallenge.ObservedAt, t1)
		}

		// Expire the challenge record on disk while the continuation from t1 is still live.
		clock.Advance(6 * time.Minute)
		t2 := clock.Now()
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, fingerprint, server.URL+"/custom-prm", []string{"custom:read"}, nil, t0))

		second, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			Continuation: first.Continuation,
			ClientID:     "bad-client",
			ClientSecret: "bad-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(retry after challenge expired): %v", err)
		}
		if second.ClientRequired || second.FlowID == "" {
			t.Fatalf("second = %+v, want live flow", second)
		}
		rehydratedChallenge, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found || rehydratedChallenge.ResourceMetadataURL != server.URL+"/custom-prm" || !rehydratedChallenge.ObservedAt.Equal(t2) {
			t.Fatalf("challenge after continuation retry = (%+v, %v, %v), want custom-prm at %v", rehydratedChallenge, found, err, t2)
		}

		// invalid_client at CompleteLogin produces a restart continuation that must also carry prmURL.
		flow2 := flowTestFlow(t, svc, second.FlowID)
		completeBad, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      second.FlowID,
			RedirectURL: flowTestCodeRedirect(t, second.RedirectURI, "code-bad", flow2.state, server.URL),
		})
		if err != nil || !completeBad.Restart || !completeBad.ClientRequired || completeBad.Continuation == "" {
			t.Fatalf("CompleteLogin(invalid_client) = (%+v, %v), want restart+clientRequired+continuation", completeBad, err)
		}

		// Remove challenge so only the restart continuation holds prmURL.
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}
		third, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			Continuation: completeBad.Continuation,
			ClientID:     "good-client",
			ClientSecret: "good-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(after invalid_client continuation): %v", err)
		}
		flow3 := flowTestFlow(t, svc, third.FlowID)
		completeGood, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      third.FlowID,
			RedirectURL: flowTestCodeRedirect(t, third.RedirectURI, "code-good", flow3.state, server.URL),
		})
		if err != nil || completeGood.Restart {
			t.Fatalf("CompleteLogin(good) = (%+v, %v)", completeGood, err)
		}
	})

	t.Run("changed config or endpoint refuses continuation", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		endpoint := flowTestEndpoint
		const issuerASuffix = "/as-a"
		const issuerBSuffix = "/as-b"
		issuerA := "{{base}}" + issuerASuffix
		issuerB := "{{base}}" + issuerBSuffix
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, issuerA, issuerB)).
			handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata(issuerA, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-a"
				meta["token_endpoint"] = "{{base}}/token-a"
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata(issuerB, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-b"
				meta["token_endpoint"] = "{{base}}/token-b"
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace/docs",
			Issuer: server.URL + issuerASuffix,
		})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if !first.ClientRequired || first.Issuer != server.URL+issuerASuffix || first.Continuation == "" {
			t.Fatalf("clientRequired response = %+v", first)
		}

		cfg.Scopes = []string{"docs:read", "docs:write"}
		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-c",
		})
		requireAuthErrorKind(t, err, ErrKindEndpointMoved)

		cfg.Scopes = []string{"docs:read"}
		endpoint = "https://mcp.example.test/moved"
		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-c",
		})
		requireAuthErrorKind(t, err, ErrKindEndpointMoved)

		endpoint = flowTestEndpoint
		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			Issuer:       server.URL + issuerBSuffix,
			ClientID:     "manual-c",
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)

		retry, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-c",
		})
		if err != nil {
			t.Fatalf("BeginLogin after restoring config: %v", err)
		}
		if retry.FlowID == "" || retry.AuthURL == "" || retry.Issuer != server.URL+issuerASuffix {
			t.Fatalf("restored continuation response = %+v", retry)
		}
	})

	t.Run("continuation issuer must remain advertised", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		issuerA := "{{base}}" + issuerASuffix
		issuerB := "{{base}}" + issuerBSuffix
		script := newOAuthScript().
			handle("/prm",
				oauthScriptResponse{JSON: flowTestProtectedResource(flowTestEndpoint, nil, issuerA)},
				oauthScriptResponse{JSON: flowTestProtectedResource(flowTestEndpoint, nil, issuerB)},
			).
			handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata(issuerA, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-a"
				meta["token_endpoint"] = "{{base}}/token-a"
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata(issuerB, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-b"
				meta["token_endpoint"] = "{{base}}/token-b"
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if !first.ClientRequired || first.Issuer != server.URL+issuerASuffix || first.Continuation == "" {
			t.Fatalf("clientRequired response = %+v", first)
		}

		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-e",
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)

		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace/docs",
			Issuer: server.URL + issuerASuffix,
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("continuation expires with clock", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name: flowTestName,
			CWD:  "/workspace/docs",
		})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if first.Continuation == "" {
			t.Fatalf("response = %+v, want continuation", first)
		}
		clock.Advance(15 * time.Minute)
		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-d",
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)
	})

	t.Run("continuation refuses a different server name", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if first.Continuation == "" {
			t.Fatalf("response = %+v, want continuation", first)
		}
		_, err = svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         "other-server",
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-name",
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was created for a mismatched continuation name")
		}
		retry, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: first.Continuation,
			ClientID:     "manual-name",
		})
		if err != nil {
			t.Fatalf("BeginLogin with matching name: %v", err)
		}
		if retry.FlowID == "" || retry.AuthURL == "" {
			t.Fatalf("matching-name response = %+v", retry)
		}
	})

	t.Run("pinned issuer failure does not fall through", func(t *testing.T) {
		t.Parallel()
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		issuerA := "{{base}}" + issuerASuffix
		issuerB := "{{base}}" + issuerBSuffix
		healthyB := func() map[string]any {
			return flowTestAuthMetadata(issuerB, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-b"
				meta["token_endpoint"] = "{{base}}/token-b"
				meta["authorization_response_iss_parameter_supported"] = true
			})
		}
		newPinnedEnv := func(t *testing.T, script *oauthScript, cfg Config) (*oauthTestServer, *Service) {
			t.Helper()
			server := startTLSOAuthTestServer(t, script)
			resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
			}}
			svc, store, _, clock := newFlowTestService(t, server, resolver)
			fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
			saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
			return server, svc
		}

		t.Run("explicit issuer metadata failure", func(t *testing.T) {
			t.Parallel()
			cfg := Config{ClientID: "pinned-client"}
			script := newOAuthScript().
				handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, issuerA, issuerB)).
				handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, healthyB())
			server, svc := newPinnedEnv(t, script, cfg)
			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
				Name:   flowTestName,
				CWD:    "/workspace/docs",
				Issuer: server.URL + issuerASuffix,
			})
			if err == nil {
				t.Fatalf("BeginLogin succeeded with pinned failing issuer: %+v", login)
			}
			requireAuthErrorKind(t, err, ErrKindTransient)
			if len(flowTestRequestsAt(server, "/.well-known/oauth-authorization-server"+issuerBSuffix)) != 0 {
				t.Fatal("pinned issuer failure fell through to another issuer")
			}
		})

		t.Run("explicit issuer client auth negotiation failure", func(t *testing.T) {
			t.Parallel()
			cfg := Config{ClientID: "pinned-client", ClientSecret: "pinned-secret"}
			script := newOAuthScript().
				handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, issuerA, issuerB)).
				handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata(issuerA, func(meta map[string]any) {
					meta["authorization_endpoint"] = "{{base}}/authorize-a"
					meta["token_endpoint"] = "{{base}}/token-a"
					meta["authorization_response_iss_parameter_supported"] = true
					meta["token_endpoint_auth_methods_supported"] = []string{"private_key_jwt"}
				})).
				handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, healthyB())
			server, svc := newPinnedEnv(t, script, cfg)
			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
				Name:   flowTestName,
				CWD:    "/workspace/docs",
				Issuer: server.URL + issuerASuffix,
			})
			if err == nil {
				t.Fatalf("BeginLogin succeeded with pinned client auth failure: %+v", login)
			}
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if len(flowTestRequestsAt(server, "/.well-known/oauth-authorization-server"+issuerBSuffix)) != 0 {
				t.Fatal("pinned client auth failure fell through to another issuer")
			}
		})

		t.Run("continuation pinned issuer metadata failure", func(t *testing.T) {
			t.Parallel()
			cfg := Config{Scopes: []string{"docs:read"}}
			script := newOAuthScript().
				handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, issuerA, issuerB)).
				handle("/.well-known/oauth-authorization-server"+issuerASuffix,
					oauthScriptResponse{JSON: flowTestAuthMetadata(issuerA, func(meta map[string]any) {
						meta["authorization_endpoint"] = "{{base}}/authorize-a"
						meta["token_endpoint"] = "{{base}}/token-a"
						meta["authorization_response_iss_parameter_supported"] = true
					})},
					oauthScriptResponse{Status: http.StatusInternalServerError},
				).
				handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, healthyB())
			server, svc := newPinnedEnv(t, script, cfg)
			first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
				Name:   flowTestName,
				CWD:    "/workspace/docs",
				Issuer: server.URL + issuerASuffix,
			})
			if err != nil {
				t.Fatalf("BeginLogin: %v", err)
			}
			if !first.ClientRequired || first.Continuation == "" || first.Issuer != server.URL+issuerASuffix {
				t.Fatalf("clientRequired response = %+v", first)
			}
			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
				Name:         flowTestName,
				CWD:          "/workspace/docs",
				Continuation: first.Continuation,
				ClientID:     "manual-pinned",
			})
			if err == nil {
				t.Fatalf("continuation fell through to healthy issuer: %+v", login)
			}
			requireAuthErrorKind(t, err, ErrKindTransient)
			if len(flowTestRequestsAt(server, "/.well-known/oauth-authorization-server"+issuerBSuffix)) != 0 {
				t.Fatal("continuation pinned failure fell through to another issuer")
			}
		})
	})
}

func TestServiceScopeAssembly(t *testing.T) {
	t.Parallel()

	newScopeEnv := func(t *testing.T, cfg Config, prmPayload map[string]any, challenge *ChallengeRecord) (*oauthTestServer, *Service, *Store, *flowTestClock, string) {
		t.Helper()
		script := newOAuthScript().
			handleJSON("/prm", prmPayload).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("scope-access", "scope-refresh", ""))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		if challenge != nil {
			record := *challenge
			if record.Endpoint == "" {
				record.Endpoint = flowTestEndpoint
			}
			if record.ConfigFingerprint == "" {
				record.ConfigFingerprint = EndpointFingerprint(flowTestEndpoint, &cfg)
			}
			if record.ResourceMetadataURL == "" {
				record.ResourceMetadataURL = server.URL + "/prm"
			}
			if record.ObservedAt.IsZero() {
				record.ObservedAt = clock.Now()
			}
			saveFlowTestChallenge(t, store, record)
		}
		return server, svc, store, clock, server.URL
	}

	t.Run("fresh login uses challenge scopes and required scopes", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client", Scopes: []string{"cfg:one"}}
		prm := flowTestProtectedResource(flowTestEndpoint, []string{"prm:first", "prm:second"}, "{{base}}")
		_, svc, _, _, _ := newScopeEnv(t, cfg, prm, &ChallengeRecord{
			Scopes:         []string{"challenge:two", "challenge:one"},
			RequiredScopes: []string{"required:one"},
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		want := []string{"challenge:two", "challenge:one", "required:one"}
		if !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, want)
		}
		query := flowTestAuthQuery(t, login.AuthURL)
		if got := strings.Fields(query.Get("scope")); !slices.Equal(got, want) {
			t.Fatalf("authorize scope = %v, want %v", got, want)
		}
	})

	t.Run("explicit scopes union live challenge scopes", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client", Scopes: []string{"cfg:one"}}
		prm := flowTestProtectedResource(flowTestEndpoint, []string{"prm:first"}, "{{base}}")
		_, svc, _, _, _ := newScopeEnv(t, cfg, prm, &ChallengeRecord{
			Scopes:         []string{"challenge:one"},
			RequiredScopes: []string{"required:one"},
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace",
			Scopes: []string{"explicit:two", "explicit:one", "challenge:one"},
		})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		want := []string{"explicit:two", "explicit:one", "challenge:one", "required:one"}
		if !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, want)
		}
	})

	t.Run("configured scopes fall back when no challenge exists", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client", Scopes: []string{"cfg:two", "cfg:one"}}
		prm := flowTestProtectedResource(flowTestEndpoint, []string{"prm:first", "prm:second"}, "{{base}}")
		_, svc, _, _, _ := newScopeEnv(t, cfg, prm, &ChallengeRecord{})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		want := []string{"cfg:two", "cfg:one"}
		if !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, want)
		}
	})

	t.Run("PRM scopes preserve advertised order", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client"}
		prm := flowTestProtectedResource(flowTestEndpoint, []string{"prm:third", "prm:first", "prm:second"}, "{{base}}")
		_, svc, _, _, _ := newScopeEnv(t, cfg, prm, &ChallengeRecord{})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		want := []string{"prm:third", "prm:first", "prm:second"}
		if !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, want)
		}
	})

	t.Run("step-up unions explicit challenge pending requested and granted scopes", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client", Scopes: []string{"cfg:ignored"}}
		prm := flowTestProtectedResource(flowTestEndpoint, []string{"prm:ignored"}, "{{base}}")
		_, svc, store, _, issuer := newScopeEnv(t, cfg, prm, &ChallengeRecord{
			Scopes:         []string{"challenge:one"},
			RequiredScopes: []string{"challenge:required"},
		})
		seedFlowToken(t, store, TokenRecord{
			Issuer:                issuer,
			Endpoint:              flowTestEndpoint,
			Resource:              flowTestEndpoint,
			ClientID:              "scope-client",
			ClientSource:          ClientSourceConfig,
			RedirectURI:           DefaultRedirectURI,
			RequestedScopes:       []string{"old:requested"},
			GrantedScopes:         []string{"old:granted"},
			PendingRequiredScopes: []string{"pending:one"},
			DeniedScopeSets:       [][]string{{"pending:one"}},
			SignInGeneration:      4,
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace",
			Scopes: []string{"explicit:one", "pending:one"},
		})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		want := []string{"explicit:one", "pending:one", "challenge:one", "challenge:required", "old:requested", "old:granted"}
		if !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, want)
		}
		if login.Issuer != issuer {
			t.Fatalf("Issuer = %q, want %q", login.Issuer, issuer)
		}
	})

	t.Run("stored record issuer preferred and explicit issuer wins", func(t *testing.T) {
		t.Parallel()
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		cfg := Config{ClientID: "scope-client"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}"+issuerASuffix, "{{base}}"+issuerBSuffix)).
			handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata("{{base}}"+issuerASuffix, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-a"
				meta["token_endpoint"] = "{{base}}/token-a"
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata("{{base}}"+issuerBSuffix, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-b"
				meta["token_endpoint"] = "{{base}}/token-b"
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		issuerA := server.URL + issuerASuffix
		issuerB := server.URL + issuerBSuffix
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		seedFlowToken(t, store, TokenRecord{
			Issuer:                issuerB,
			Endpoint:              flowTestEndpoint,
			Resource:              flowTestEndpoint,
			TokenEndpoint:         server.URL + "/token-b",
			ClientID:              "scope-client",
			ClientSource:          ClientSourceConfig,
			RedirectURI:           DefaultRedirectURI,
			RequestedScopes:       []string{"files:read"},
			GrantedScopes:         []string{"files:read"},
			PendingRequiredScopes: []string{"step:up"},
			SignInGeneration:      2,
		})

		preferred, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin stored issuer: %v", err)
		}
		if preferred.Issuer != issuerB {
			t.Fatalf("preferred Issuer = %q, want %q", preferred.Issuer, issuerB)
		}
		if want := []string{"step:up", "files:read"}; !slices.Equal(preferred.Scopes, want) {
			t.Fatalf("preferred Scopes = %v, want %v", preferred.Scopes, want)
		}
		if endpoint := flowTestAuthEndpoint(t, preferred.AuthURL); endpoint.Path != "/authorize-b" {
			t.Fatalf("authorize endpoint = %q, want %q", endpoint.Path, "/authorize-b")
		}

		explicit, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace",
			Issuer: issuerA,
		})
		if err != nil {
			t.Fatalf("BeginLogin explicit issuer: %v", err)
		}
		if explicit.Issuer != issuerA {
			t.Fatalf("explicit Issuer = %q, want %q", explicit.Issuer, issuerA)
		}
		if endpoint := flowTestAuthEndpoint(t, explicit.AuthURL); endpoint.Path != "/authorize-a" {
			t.Fatalf("authorize endpoint = %q, want %q", endpoint.Path, "/authorize-a")
		}
	})

	t.Run("multi-issuer selection matches StatusForConfig on SignInGeneration, expired non-refreshable, and lexical tie-break", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "multi-client"}
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		newMultiEnv := func(t *testing.T) (*Service, *Store, *flowTestClock, string, string) {
			t.Helper()
			script := newOAuthScript().
				handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}"+issuerBSuffix, "{{base}}"+issuerASuffix)).
				handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata("{{base}}"+issuerASuffix, func(meta map[string]any) {
					meta["authorization_endpoint"] = "{{base}}/authorize-a"
					meta["authorization_response_iss_parameter_supported"] = true
				})).
				handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata("{{base}}"+issuerBSuffix, func(meta map[string]any) {
					meta["authorization_endpoint"] = "{{base}}/authorize-b"
					meta["authorization_response_iss_parameter_supported"] = true
				}))
			server := startTLSOAuthTestServer(t, script)
			resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
			}}
			svc, store, _, clock := newFlowTestService(t, server, resolver)
			fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
			saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
			return svc, store, clock, server.URL + issuerASuffix, server.URL + issuerBSuffix
		}

		t.Run("higher SignInGeneration wins regardless of credential hash order", func(t *testing.T) {
			t.Parallel()
			svc, store, _, issuerA, issuerB := newMultiEnv(t)
			// Pick the issuer whose credential key sorts second so raw ReadDir order disagrees with SignInGeneration.
			lowIssuer, highIssuer := issuerA, issuerB
			if CredentialKey(issuerA, flowTestEndpoint) > CredentialKey(issuerB, flowTestEndpoint) {
				lowIssuer, highIssuer = issuerB, issuerA
			}
			seedFlowToken(t, store, TokenRecord{
				Issuer:           lowIssuer,
				Endpoint:         flowTestEndpoint,
				Resource:         flowTestEndpoint,
				TokenEndpoint:    lowIssuer + "/token",
				ClientID:         cfg.ClientID,
				ClientSource:     ClientSourceConfig,
				SignInGeneration: 1,
				State:            TokenStateOK,
			})
			seedFlowToken(t, store, TokenRecord{
				Issuer:           highIssuer,
				Endpoint:         flowTestEndpoint,
				Resource:         flowTestEndpoint,
				TokenEndpoint:    highIssuer + "/token",
				ClientID:         cfg.ClientID,
				ClientSource:     ClientSourceConfig,
				SignInGeneration: 3,
				State:            TokenStateOK,
			})
			status, err := svc.Manager.StatusForConfig(context.Background(), flowTestEndpoint, cfg)
			if err != nil {
				t.Fatalf("StatusForConfig: %v", err)
			}
			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
			if err != nil {
				t.Fatalf("BeginLogin: %v", err)
			}
			if login.Issuer != status.Issuer || login.Issuer != highIssuer {
				t.Fatalf("login Issuer = %q, status Issuer = %q, want %q", login.Issuer, status.Issuer, highIssuer)
			}
		})

		t.Run("expired non-refreshable loses to live token of same generation", func(t *testing.T) {
			t.Parallel()
			svc, store, clock, issuerA, issuerB := newMultiEnv(t)
			expiredIssuer, liveIssuer := issuerA, issuerB
			if CredentialKey(issuerA, flowTestEndpoint) > CredentialKey(issuerB, flowTestEndpoint) {
				expiredIssuer, liveIssuer = issuerB, issuerA
			}
			past := clock.Now().Add(-time.Minute)
			future := clock.Now().Add(time.Hour)
			seedFlowToken(t, store, TokenRecord{
				Issuer:           expiredIssuer,
				Endpoint:         flowTestEndpoint,
				Resource:         flowTestEndpoint,
				TokenEndpoint:    expiredIssuer + "/token",
				ClientID:         cfg.ClientID,
				ClientSource:     ClientSourceConfig,
				SignInGeneration: 2,
				Expiry:           &past,
				RefreshToken:     "",
				State:            TokenStateOK,
			})
			seedFlowToken(t, store, TokenRecord{
				Issuer:           liveIssuer,
				Endpoint:         flowTestEndpoint,
				Resource:         flowTestEndpoint,
				TokenEndpoint:    liveIssuer + "/token",
				ClientID:         cfg.ClientID,
				ClientSource:     ClientSourceConfig,
				SignInGeneration: 2,
				Expiry:           &future,
				RefreshToken:     "refresh-live",
				State:            TokenStateOK,
			})
			status, err := svc.Manager.StatusForConfig(context.Background(), flowTestEndpoint, cfg)
			if err != nil {
				t.Fatalf("StatusForConfig: %v", err)
			}
			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
			if err != nil {
				t.Fatalf("BeginLogin: %v", err)
			}
			if login.Issuer != status.Issuer || login.Issuer != liveIssuer {
				t.Fatalf("login Issuer = %q, status Issuer = %q, want %q", login.Issuer, status.Issuer, liveIssuer)
			}
		})

		t.Run("equal generation and state tie-break lexically independent of input order", func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
			recA := TokenRecord{Issuer: "https://a.example", SignInGeneration: 2, State: TokenStateOK}
			recZ := TokenRecord{Issuer: "https://z.example", SignInGeneration: 2, State: TokenStateOK}
			advertised := []string{recZ.Issuer, recA.Issuer}
			gotZA := loginIssuerCandidates(advertised, "", []TokenRecord{recZ, recA}, now)
			gotAZ := loginIssuerCandidates(advertised, "", []TokenRecord{recA, recZ}, now)
			want := []string{recA.Issuer, recZ.Issuer}
			if !slices.Equal(gotZA, want) || !slices.Equal(gotAZ, want) {
				t.Fatalf("loginIssuerCandidates = (%v, %v), want %v for both orderings", gotZA, gotAZ, want)
			}
			past := now.Add(-time.Minute)
			recExpiredNonRefresh := TokenRecord{
				Issuer:           "https://a.example",
				SignInGeneration: 2,
				State:            TokenStateOK,
				Expiry:           &past,
				RefreshToken:     "",
			}
			recRefreshing := TokenRecord{Issuer: "https://z.example", SignInGeneration: 2, State: TokenStateRefreshPending}
			gotRank := loginIssuerCandidates(advertised, "", []TokenRecord{recExpiredNonRefresh, recRefreshing}, now)
			if wantRank := []string{recRefreshing.Issuer, recExpiredNonRefresh.Issuer}; !slices.Equal(gotRank, wantRank) {
				t.Fatalf("loginIssuerCandidates(expired non-refreshable vs refresh_pending) = %v, want %v", gotRank, wantRank)
			}
		})
	})

	t.Run("advertised order skips issuer with failing metadata", func(t *testing.T) {
		t.Parallel()
		const issuerASuffix = "/as-a"
		cfg := Config{ClientID: "scope-client"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}/broken", "{{base}}"+issuerASuffix)).
			handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata("{{base}}"+issuerASuffix, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-a"
				meta["token_endpoint"] = "{{base}}/token-a"
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if login.Issuer != server.URL+issuerASuffix {
			t.Fatalf("Issuer = %q, want %q", login.Issuer, server.URL+issuerASuffix)
		}
		if endpoint := flowTestAuthEndpoint(t, login.AuthURL); endpoint.Path != "/authorize-a" {
			t.Fatalf("authorize endpoint = %q, want %q", endpoint.Path, "/authorize-a")
		}
	})

	t.Run("transient issuer metadata or registration failure returns without trying next issuer", func(t *testing.T) {
		t.Parallel()
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		for _, tc := range []struct {
			name         string
			seedStoredA  bool
			cfg          Config
			scriptA      func(*oauthScript)
			wantFallback bool
		}{
			{
				name:        "stored issuer metadata 500 returns transient with zero B requests",
				seedStoredA: true,
				cfg:         Config{ClientID: "scope-client"},
				scriptA: func(s *oauthScript) {
					s.handle("/.well-known/oauth-authorization-server"+issuerASuffix, oauthScriptResponse{Status: http.StatusInternalServerError})
				},
			},
			{
				name: "advertised issuer DCR 503 returns transient with zero B requests",
				scriptA: func(s *oauthScript) {
					s.handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata("{{base}}"+issuerASuffix, func(meta map[string]any) {
						meta["authorization_endpoint"] = "{{base}}/authorize-a"
						meta["token_endpoint"] = "{{base}}/token-a"
						meta["registration_endpoint"] = "{{base}}/register-a"
						meta["authorization_response_iss_parameter_supported"] = true
					}))
					s.handle("/register-a", oauthScriptResponse{Status: http.StatusServiceUnavailable})
				},
			},
			{
				name:         "terminal 404 metadata falls through to B",
				cfg:          Config{ClientID: "scope-client"},
				scriptA:      func(*oauthScript) {},
				wantFallback: true,
			},
			{
				name: "terminal DCR 400 falls through to B",
				scriptA: func(s *oauthScript) {
					s.handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata("{{base}}"+issuerASuffix, func(meta map[string]any) {
						meta["authorization_endpoint"] = "{{base}}/authorize-a"
						meta["token_endpoint"] = "{{base}}/token-a"
						meta["registration_endpoint"] = "{{base}}/register-a"
						meta["authorization_response_iss_parameter_supported"] = true
					}))
					s.handle("/register-a", oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_client_metadata"}})
				},
				wantFallback: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				script := newOAuthScript().
					handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}"+issuerASuffix, "{{base}}"+issuerBSuffix)).
					handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata("{{base}}"+issuerBSuffix, func(meta map[string]any) {
						meta["authorization_endpoint"] = "{{base}}/authorize-b"
						meta["token_endpoint"] = "{{base}}/token-b"
						meta["registration_endpoint"] = "{{base}}/register-b"
						meta["authorization_response_iss_parameter_supported"] = true
					})).
					handleJSON("/register-b", registrationTestDCRResponse(DefaultRedirectURI, "dcr-b"))
				tc.scriptA(script)
				server := startTLSOAuthTestServer(t, script)
				resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, flowTestEndpoint, tc.cfg), nil
				}}
				svc, store, _, clock := newFlowTestService(t, server, resolver)
				fingerprint := EndpointFingerprint(flowTestEndpoint, &tc.cfg)
				saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
				if tc.seedStoredA {
					seedFlowToken(t, store, TokenRecord{
						Issuer:       server.URL + issuerASuffix,
						Endpoint:     flowTestEndpoint,
						Resource:     flowTestEndpoint,
						ClientID:     tc.cfg.ClientID,
						ClientSource: ClientSourceConfig,
						RedirectURI:  DefaultRedirectURI,
					})
				}
				login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
				if tc.wantFallback {
					if err != nil || login.Issuer != server.URL+issuerBSuffix {
						t.Fatalf("BeginLogin = (%+v, %v), want fallback to %q", login, err, server.URL+issuerBSuffix)
					}
					return
				}
				if err == nil {
					t.Fatalf("BeginLogin unexpectedly fell through to %q", login.Issuer)
				}
				requireAuthErrorKind(t, err, ErrKindTransient)
				if bReqs := flowTestRequestsAt(server, "/.well-known/oauth-authorization-server"+issuerBSuffix); len(bReqs) != 0 {
					t.Fatalf("issuer B received %d metadata requests after transient issuer A failure, want 0", len(bReqs))
				}
			})
		}
	})

	t.Run("omitted token scope treats requested as granted and clears pending", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client"}
		prm := flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")
		_, svc, store, _, issuer := newScopeEnv(t, cfg, prm, &ChallengeRecord{})
		seedFlowToken(t, store, TokenRecord{
			Issuer:                issuer,
			Endpoint:              flowTestEndpoint,
			Resource:              flowTestEndpoint,
			ClientID:              "scope-client",
			ClientSource:          ClientSourceConfig,
			RedirectURI:           DefaultRedirectURI,
			RequestedScopes:       []string{"files:read"},
			GrantedScopes:         []string{"files:read"},
			PendingRequiredScopes: []string{"files:write"},
			DeniedScopeSets:       [][]string{{"files:write"}},
			SignInGeneration:      2,
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		wantScopes := []string{"files:write", "files:read"}
		if !slices.Equal(login.Scopes, wantScopes) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, wantScopes)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "scope-code", flow.state, issuer),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if complete.Name != flowTestName {
			t.Fatalf("complete response = %+v", complete)
		}
		record, found, err := store.LoadToken(issuer, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		if !slices.Equal(record.RequestedScopes, wantScopes) ||
			!slices.Equal(record.GrantedScopes, wantScopes) ||
			len(record.PendingRequiredScopes) != 0 ||
			len(record.DeniedScopeSets) != 0 ||
			record.SignInGeneration != 3 ||
			record.AccessToken != "scope-access" {
			t.Fatalf("stored token record = %+v", record)
		}
	})

	t.Run("narrowed token scope keeps uncovered pending scopes", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client"}
		prm := flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")
		script := newOAuthScript().
			handleJSON("/prm", prm).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("narrow-access", "narrow-refresh", "files:read files:write"))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		seedFlowToken(t, store, TokenRecord{
			Issuer:                server.URL,
			Endpoint:              flowTestEndpoint,
			Resource:              flowTestEndpoint,
			TokenEndpoint:         server.URL + "/token",
			ClientID:              "scope-client",
			ClientSource:          ClientSourceConfig,
			RedirectURI:           DefaultRedirectURI,
			RequestedScopes:       []string{"files:read"},
			GrantedScopes:         []string{"files:read"},
			PendingRequiredScopes: []string{"files:write", "files:admin"},
			DeniedScopeSets:       [][]string{{"files:write"}},
			SignInGeneration:      1,
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		wantRequested := []string{"files:write", "files:admin", "files:read"}
		if !slices.Equal(login.Scopes, wantRequested) {
			t.Fatalf("Scopes = %v, want %v", login.Scopes, wantRequested)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "narrow-code", flow.state, server.URL),
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		if !slices.Equal(record.RequestedScopes, wantRequested) ||
			!slices.Equal(record.GrantedScopes, []string{"files:read", "files:write"}) ||
			!slices.Equal(record.PendingRequiredScopes, []string{"files:admin"}) ||
			len(record.DeniedScopeSets) != 0 ||
			record.SignInGeneration != 2 {
			t.Fatalf("stored token record = %+v", record)
		}
	})

	t.Run("stale or changed-config challenge record is ignored", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client"}
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource", flowTestProtectedResource("{{base}}", []string{"fresh:scope"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(endpoint, &cfg)

		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, fingerprint, "", []string{"stale:scope"}, nil, clock.Now().Add(-16*time.Minute)))
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin with expired challenge: %v", err)
		}
		if want := []string{"fresh:scope"}; !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes with expired challenge = %v, want %v", login.Scopes, want)
		}

		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, "other-config-fingerprint", "", []string{"changed:scope"}, nil, clock.Now()))
		login, err = svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin with changed-config challenge: %v", err)
		}
		if want := []string{"fresh:scope"}; !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes with changed-config challenge = %v, want %v", login.Scopes, want)
		}

		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, fingerprint, "", []string{"challenge:scope"}, nil, clock.Now()))
		login, err = svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin with live challenge: %v", err)
		}
		if want := []string{"challenge:scope"}; !slices.Equal(login.Scopes, want) {
			t.Fatalf("Scopes with live challenge = %v, want %v", login.Scopes, want)
		}
	})
}

func TestService_BeginLoginHonorsInjectedClockForDCRSecretExpiry(t *testing.T) {
	t.Parallel()

	expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	script := newOAuthScript().
		handleJSON("/.well-known/oauth-protected-resource", flowTestProtectedResource("{{base}}", []string{"files:read"}, "{{base}}")).
		handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
			meta["registration_endpoint"] = "{{base}}/register"
		})).
		handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "reregistered-dcr-client"))
	server := startTLSOAuthTestServer(t, script)
	endpoint := server.URL + "/mcp"
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, endpoint, Config{}), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	clock.Advance(expiry.Sub(clock.Now()) - time.Second)

	cached := ClientRecord{
		Version:                 recordVersion,
		Issuer:                  server.URL,
		Source:                  ClientSourceDCR,
		ClientID:                "cached-dcr-client",
		ClientSecret:            "cached-dcr-secret",
		RedirectURI:             DefaultRedirectURI,
		TokenEndpointAuthMethod: authMethodClientSecretBasic,
		RevocationAuthMethod:    authMethodClientSecretBasic,
		GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
		ResponseTypes:           []string{"code"},
		ClientSecretExpiresAt:   &expiry,
	}
	if err := store.SaveClient(cached); err != nil {
		t.Fatalf("SaveClient: %v", err)
	}

	beforeResp, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil {
		t.Fatalf("BeginLogin before secret expiry: %v", err)
	}
	if got := flowTestAuthQuery(t, beforeResp.AuthURL).Get("client_id"); got != cached.ClientID {
		t.Fatalf("client_id before expiry = %q, want cached %q", got, cached.ClientID)
	}
	if regReqs := flowTestRequestsAt(server, "/register"); len(regReqs) != 0 {
		t.Fatalf("/register received %d requests before expiry, want 0", len(regReqs))
	}

	clock.Advance(time.Second)
	atExpiryResp, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil {
		t.Fatalf("BeginLogin at secret expiry: %v", err)
	}
	if got := flowTestAuthQuery(t, atExpiryResp.AuthURL).Get("client_id"); got != "reregistered-dcr-client" {
		t.Fatalf("client_id at expiry = %q, want reregistered-dcr-client", got)
	}
	if regReqs := flowTestRequestsAt(server, "/register"); len(regReqs) != 1 {
		t.Fatalf("/register received %d requests at expiry, want 1", len(regReqs))
	}
}

func TestService_BeginLoginRevalidatesStoredInvalidChallengeMetadataURL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		badMetaURL string
	}{
		{name: "insecure http url", badMetaURL: "http://evil.example.test/prm"},
		{name: "malformed url", badMetaURL: "://bad-url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{ClientID: "live-client"}
			script := newOAuthScript().
				handleJSON("/probed-prm", flowTestProtectedResource("{{base}}/mcp", []string{"probe:read"}, "{{base}}")).
				handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
					meta["authorization_response_iss_parameter_supported"] = true
				}))
			server := startTLSOAuthTestServer(t, script)
			script.handle("/mcp", oauthScriptResponse{
				Status: http.StatusUnauthorized,
				Headers: map[string]string{
					"WWW-Authenticate": `Bearer resource_metadata="` + server.URL + `/probed-prm", scope="probe:read"`,
				},
			})
			endpoint := server.URL + "/mcp"
			resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, endpoint, cfg), nil
			}}
			svc, store, _, clock := newFlowTestService(t, server, resolver)
			fingerprint := EndpointFingerprint(endpoint, &cfg)

			// Seed a raw on-disk challenge file containing an invalid resource_metadata_url.
			rawChallenge, err := json.Marshal(ChallengeRecord{
				Version:             recordVersion,
				Endpoint:            endpoint,
				ConfigFingerprint:   fingerprint,
				ResourceMetadataURL: tc.badMetaURL,
				Scopes:              []string{"live:read"},
				ObservedAt:          clock.Now(),
			})
			if err != nil {
				t.Fatalf("marshal raw challenge: %v", err)
			}
			if err := os.WriteFile(store.challengePath(endpoint), rawChallenge, 0o600); err != nil {
				t.Fatalf("write raw challenge: %v", err)
			}

			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
			if err != nil {
				t.Fatalf("BeginLogin with invalid stored challenge URL: %v", err)
			}
			if login.Issuer != server.URL || login.Resource != endpoint {
				t.Fatalf("login = %+v, want issuer %q resource %q", login, server.URL, endpoint)
			}
			if !slices.Contains(login.Scopes, "live:read") || !slices.Contains(login.Scopes, "probe:read") {
				t.Fatalf("login scopes = %v, want union containing live:read and probe:read", login.Scopes)
			}
			if mcpReqs := flowTestRequestsAt(server, "/mcp"); len(mcpReqs) != 1 {
				t.Fatalf("/mcp received %d probe requests, want 1 when stored resource_metadata_url is invalid", len(mcpReqs))
			}
			repaired, found, loadErr := store.LoadChallenge(endpoint)
			if loadErr != nil || !found || repaired.ResourceMetadataURL != server.URL+"/probed-prm" {
				t.Fatalf("repaired stored challenge = (%+v, found=%v, err=%v), want probed-prm", repaired, found, loadErr)
			}
		})
	}
}

func TestService_CompleteLoginPostCommitChallengeCleanupFailure(t *testing.T) {
	cases := []struct {
		name   string
		inject func(t *testing.T, svc *Service, store *Store, root, endpoint, issuer string)
	}{
		{
			name: "challenge lock timeout after token save returns success and logs sanitized warning",
			inject: func(t *testing.T, svc *Service, store *Store, _, endpoint, _ string) {
				holder, err := store.AcquireChallengeLock(context.Background(), endpoint)
				if err != nil {
					t.Fatalf("AcquireChallengeLock: %v", err)
				}
				t.Cleanup(holder.Unlock)
				svc.Manager = NewTokenManager(store, ManagerOptions{
					HTTPClient:      svc.HTTPClient,
					LockWaitTimeout: 40 * time.Millisecond,
				})
			},
		},
		{
			name: "challenge delete failure after token save returns success and logs sanitized warning",
			inject: func(t *testing.T, _ *Service, store *Store, root, endpoint, _ string) {
				requireMCPAuthUnwritableDirEnforced(t)
				// Stale-fingerprint challenge forces clearLoginChallenge onto lock.Delete().
				saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, "stale-fingerprint", "", []string{"old:scope"}, nil, flowTestBaseTime))
				challengesDir := filepath.Join(root, "challenges")
				if err := os.Chmod(challengesDir, 0o500); err != nil {
					t.Fatalf("Chmod challengesDir 0500: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(challengesDir, 0o700) })
			},
		},
		{
			name: "challenge generation write failure after token save returns success and logs sanitized warning",
			inject: func(t *testing.T, _ *Service, store *Store, root, endpoint, issuer string) {
				requireMCPAuthUnwritableDirEnforced(t)
				// Pre-create all locks so token save succeeds while gen write in locks/ fails.
				tokenLock, err := store.AcquireTokenLock(context.Background(), issuer, endpoint)
				if err != nil {
					t.Fatalf("AcquireTokenLock: %v", err)
				}
				tokenLock.Unlock()
				releaseEp, err := store.acquireEndpointLock(context.Background(), endpoint)
				if err != nil {
					t.Fatalf("acquireEndpointLock: %v", err)
				}
				releaseEp()
				chLock, err := store.AcquireChallengeLock(context.Background(), endpoint)
				if err != nil {
					t.Fatalf("AcquireChallengeLock: %v", err)
				}
				chLock.Unlock()
				locksDir := filepath.Join(root, "locks")
				if err := os.Chmod(locksDir, 0o500); err != nil {
					t.Fatalf("Chmod locksDir 0500: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(locksDir, 0o700) })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const (
				accessSecret  = "post-commit-access-secret"
				refreshSecret = "post-commit-refresh-secret"
				authCode      = "post-commit-auth-code"
			)
			var logBuf bytes.Buffer
			previousLog := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLog) })

			cfg := Config{ClientID: "post-commit-client"}
			script := newOAuthScript().
				handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource("{{base}}/mcp", []string{"files:read"}, "{{base}}")).
				handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
					meta["authorization_response_iss_parameter_supported"] = true
				})).
				handleJSON("/token", flowTestTokenSuccess(accessSecret, refreshSecret, "files:read"))
			server := startTLSOAuthTestServer(t, script)
			endpoint := server.URL + "/mcp"
			resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, endpoint, cfg), nil
			}}
			svc, store, root, _ := newFlowTestService(t, server, resolver)

			login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
			if err != nil {
				t.Fatalf("BeginLogin: %v", err)
			}
			flow := flowTestFlow(t, svc, login.FlowID)
			redirect := flowTestCodeRedirect(t, login.RedirectURI, authCode, flow.state, server.URL)
			tc.inject(t, svc, store, root, endpoint, server.URL)

			complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
				Name:        flowTestName,
				FlowID:      login.FlowID,
				RedirectURL: redirect,
			})
			if err != nil {
				t.Fatalf("CompleteLogin failed despite stored token: %v", err)
			}
			if complete != (CompleteResponse{Name: flowTestName}) {
				t.Fatalf("CompleteLogin response = %+v, want {Name:%q}", complete, flowTestName)
			}
			stored, found, loadErr := store.LoadToken(server.URL, endpoint)
			if loadErr != nil || !found || stored.State != TokenStateOK || stored.AccessToken != accessSecret || stored.RefreshToken != refreshSecret {
				t.Fatalf("stored token = (%+v, found=%v, err=%v), want committed token", stored, found, loadErr)
			}
			if logBuf.Len() == 0 {
				t.Fatal("expected sanitized warning log when post-commit challenge cleanup failed")
			}
			for _, secret := range []string{accessSecret, refreshSecret, authCode, root} {
				if strings.Contains(logBuf.String(), secret) {
					t.Fatalf("post-commit cleanup warning leaked %q: %s", secret, logBuf.String())
				}
			}
			// Retrying the consumed flow consistently returns ErrKindFlowExpired.
			_, retryErr := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
				Name:        flowTestName,
				FlowID:      login.FlowID,
				RedirectURL: redirect,
			})
			requireAuthErrorKind(t, retryErr, ErrKindFlowExpired)
		})
	}
}

func TestService_ClearLoginChallengePropagatesGenerationErrors(t *testing.T) {
	t.Parallel()

	t.Run("clearLoginChallenge returns error when endpoint generation write fails", func(t *testing.T) {
		t.Parallel()
		requireMCPAuthUnwritableDirEnforced(t)
		store, root := newStoreTestRoot(t)
		endpoint := "https://mcp.example.test/mcp"
		fingerprint := EndpointFingerprint(endpoint, nil)
		lock, err := store.AcquireChallengeLock(context.Background(), endpoint)
		if err != nil {
			t.Fatalf("AcquireChallengeLock: %v", err)
		}
		lock.Unlock()
		locksDir := filepath.Join(root, "locks")
		if err := os.Chmod(locksDir, 0o500); err != nil {
			t.Fatalf("Chmod locksDir 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locksDir, 0o700) })

		svc := NewService(store, nil, nil)
		err = svc.clearLoginChallenge(context.Background(), store, endpoint, fingerprint, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
		authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(authErr.Error(), root) {
			t.Fatalf("clearLoginChallenge generation error leaked store root: %v", authErr)
		}
	})

	t.Run("clearLoginChallenge returns error when endpoint generation file is unsafe symlink", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		endpoint := "https://mcp.example.test/mcp"
		fingerprint := EndpointFingerprint(endpoint, nil)
		outside := filepath.Join(t.TempDir(), "outside.gen")
		if err := os.WriteFile(outside, []byte("2"), 0o600); err != nil {
			t.Fatalf("WriteFile outside: %v", err)
		}
		genPath := store.challengeGenPathForKey(EndpointKey(endpoint))
		if err := os.Symlink(outside, genPath); err != nil {
			t.Fatalf("Symlink genPath: %v", err)
		}
		svc := NewService(store, nil, nil)
		err := svc.clearLoginChallenge(context.Background(), store, endpoint, fingerprint, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
		authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
		if !isUnsafeStoreFileError(err) {
			t.Fatalf("clearLoginChallenge unsafe gen err = %v, want wrapped unsafeStoreFileError", err)
		}
		if strings.Contains(authErr.Error(), root) {
			t.Fatalf("clearLoginChallenge unsafe gen error leaked store root: %v", authErr)
		}
	})

	t.Run("clearLoginChallenge normal path bumps endpoint generation", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		endpoint := "https://mcp.example.test/mcp"
		fingerprint := EndpointFingerprint(endpoint, nil)
		svc := NewService(store, nil, nil)
		if err := svc.clearLoginChallenge(context.Background(), store, endpoint, fingerprint, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatalf("clearLoginChallenge: %v", err)
		}
		gen, err := store.challengeClearGenerationByKey(EndpointKey(endpoint))
		if err != nil || gen != 1 {
			t.Fatalf("endpoint gen after clearLoginChallenge = (%d, %v), want (1, nil)", gen, err)
		}
	})
}

func TestService_CompleteLoginRestartsAndConsumesFlowOnPinnedIssuerMetadataChange(t *testing.T) {
	t.Parallel()
	cfg := Config{ClientID: "pinned-client"}
	script := newOAuthScript().
		handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
		handle("/.well-known/oauth-authorization-server",
			oauthScriptResponse{JSON: flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})},
			oauthScriptResponse{JSON: flowTestAuthMetadata("https://drifted-issuer.example.test", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})},
		)
	server := startTLSOAuthTestServer(t, script)
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, EndpointFingerprint(flowTestEndpoint, &cfg), server.URL+"/prm", nil, nil, clock.Now()))

	login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	flow := flowTestFlow(t, svc, login.FlowID)
	redirect := flowTestCodeRedirect(t, login.RedirectURI, "code-1", flow.state, server.URL)

	complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
		Name:        flowTestName,
		FlowID:      login.FlowID,
		RedirectURL: redirect,
	})
	if err != nil {
		t.Fatalf("CompleteLogin on drifted AS metadata issuer returned error %v, want Restart=true", err)
	}
	if !complete.Restart || complete.Name != flowTestName || complete.ClientRequired || complete.Continuation != "" {
		t.Fatalf("CompleteLogin = %+v, want Restart=true for %q", complete, flowTestName)
	}
	if tokenReqs := flowTestRequestsAt(server, "/token"); len(tokenReqs) != 0 {
		t.Fatalf("/token received %d request(s) after issuer drift, want 0", len(tokenReqs))
	}

	// Flow must have been consumed.
	_, retryErr := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
		Name:        flowTestName,
		FlowID:      login.FlowID,
		RedirectURL: redirect,
	})
	if authErr, ok := errors.AsType[*AuthError](retryErr); !ok || authErr.Kind != ErrKindFlowExpired {
		t.Fatalf("second CompleteLogin error = %v, want %q", retryErr, ErrKindFlowExpired)
	}
}

func TestService_BoundsPRMAndTokenScopeLists(t *testing.T) {
	t.Parallel()
	rawPRMScopes := make([]string, 0, maxChallengeScopes+10)
	rawPRMScopes = append(rawPRMScopes, strings.Repeat("z", maxChallengeScopeLength+1), `bad"scope`)
	for i := range maxChallengeScopes + 6 {
		rawPRMScopes = append(rawPRMScopes, "prm:"+string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
	}
	tooManyGranted := make([]string, maxChallengeScopes+2)
	for i := range tooManyGranted {
		tooManyGranted[i] = "grant:" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
	}

	cfg := Config{ClientID: "bounded-client"}
	script := newOAuthScript().
		handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, rawPRMScopes, "{{base}}")).
		handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		})).
		handleJSON("/token", flowTestTokenSuccess("access-bounded", "refresh-bounded", strings.Join(tooManyGranted, " ")))
	server := startTLSOAuthTestServer(t, script)
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, EndpointFingerprint(flowTestEndpoint, &cfg), server.URL+"/prm", nil, nil, clock.Now()))

	login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil {
		t.Fatalf("BeginLogin with large PRM scopes_supported: %v", err)
	}
	if len(login.Scopes) != maxChallengeScopes {
		t.Fatalf("len(login.Scopes) = %d, want capped %d", len(login.Scopes), maxChallengeScopes)
	}
	for _, sc := range login.Scopes {
		if len(sc) > maxChallengeScopeLength || !isValidScopeToken(sc) {
			t.Fatalf("invalid or overlong login scope: %q", sc)
		}
	}

	flow := flowTestFlow(t, svc, login.FlowID)
	_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
		Name:        flowTestName,
		FlowID:      login.FlowID,
		RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-bounded", flow.state, server.URL),
	})
	if authErr, ok := errors.AsType[*AuthError](err); !ok || authErr.Kind != ErrKindConfiguration {
		t.Fatalf("CompleteLogin with excess token response scopes = %v, want %q", err, ErrKindConfiguration)
	}
	if _, found, loadErr := store.LoadToken(server.URL, flowTestEndpoint); loadErr != nil || found {
		t.Fatalf("unbounded token scopes persisted record: found=%v err=%v, want absent", found, loadErr)
	}
}

func TestService_ConcurrentDifferentConfidentialClientsDoNotPersistUnrefreshableRecord(t *testing.T) {
	t.Parallel()

	t.Run("same endpoint concurrent manual confidential clients restarts loser and keeps winner refreshable", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-winner", "refresh-winner", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-loser", "refresh-loser", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-refreshed", "refresh-rotated", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		loginLoser, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-loser",
			ClientSecret: "loser-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(loser): %v", err)
		}
		loginWinner, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-winner",
			ClientSecret: "winner-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(winner): %v", err)
		}
		flowWinner := flowTestFlow(t, svc, loginWinner.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginWinner.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginWinner.RedirectURI, "code-winner", flowWinner.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(winner) = (%+v, %v), want clean completion", complete, err)
		}

		flowLoser := flowTestFlow(t, svc, loginLoser.FlowID)
		completeLoser, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginLoser.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginLoser.RedirectURI, "code-loser", flowLoser.state, server.URL),
		})
		if err != nil || !completeLoser.Restart {
			t.Fatalf("CompleteLogin(loser) = (%+v, %v), want Restart=true when confidential client cache CAS skipped", completeLoser, err)
		}

		stored, found, loadErr := store.LoadToken(server.URL, flowTestEndpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = (%+v, %v, %v)", stored, found, loadErr)
		}
		if stored.ClientID != "manual-winner" || stored.AccessToken != "access-winner" {
			t.Fatalf("loser overwrote stored TokenRecord with unrefreshable client: got ClientID=%q AccessToken=%q, want manual-winner/access-winner", stored.ClientID, stored.AccessToken)
		}
		if refreshed, err := svc.Manager.Refresh(context.Background(), flowTestEndpoint, server.URL, "access-winner", cfg); err != nil || refreshed.AccessToken != "access-refreshed" {
			t.Fatalf("Refresh after concurrent confidential logins = (%+v, %v), want access-refreshed", refreshed, err)
		}
	})

	t.Run("distinct endpoints same issuer concurrent different confidential clients does not persist unrefreshable record", func(t *testing.T) {
		t.Parallel()
		const (
			ep1 = "https://mcp1.example.test/mcp"
			ep2 = "https://mcp2.example.test/mcp"
		)
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm1", flowTestProtectedResource(ep1, []string{"docs:read"}, "{{base}}")).
			handleJSON("/prm2", flowTestProtectedResource(ep2, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-ep1", "refresh-ep1", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-ep2", "refresh-ep2", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			if name == "srv2" {
				return flowTestResolved(t, name, ep2, cfg), nil
			}
			return flowTestResolved(t, name, ep1, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		saveFlowTestChallenge(t, store, flowTestChallenge(ep1, EndpointFingerprint(ep1, &cfg), server.URL+"/prm1", nil, nil, clock.Now()))
		saveFlowTestChallenge(t, store, flowTestChallenge(ep2, EndpointFingerprint(ep2, &cfg), server.URL+"/prm2", nil, nil, clock.Now()))

		login1, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "srv1", CWD: "/w", ClientID: "client-1", ClientSecret: "secret-1"})
		if err != nil {
			t.Fatalf("BeginLogin(srv1): %v", err)
		}
		login2, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "srv2", CWD: "/w", ClientID: "client-2", ClientSecret: "secret-2"})
		if err != nil {
			t.Fatalf("BeginLogin(srv2): %v", err)
		}
		flow1 := flowTestFlow(t, svc, login1.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        "srv1",
			FlowID:      login1.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login1.RedirectURI, "code-1", flow1.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(srv1) = (%+v, %v)", complete, err)
		}
		flow2 := flowTestFlow(t, svc, login2.FlowID)
		complete2, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        "srv2",
			FlowID:      login2.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login2.RedirectURI, "code-2", flow2.state, server.URL),
		})
		if err != nil || !complete2.Restart {
			t.Fatalf("CompleteLogin(srv2) = (%+v, %v), want Restart=true", complete2, err)
		}
		if _, found, loadErr := store.LoadToken(server.URL, ep2); loadErr != nil || found {
			t.Fatalf("ep2 TokenRecord persisted without cached secret: found=%v err=%v, want absent", found, loadErr)
		}
	})
}

func TestService_MonotonicSignInGenerationAcrossIssuers(t *testing.T) {
	t.Parallel()
	cfg := Config{ClientID: "multi-issuer-client"}
	issuerASuffix := "/as-a"
	issuerBSuffix := "/as-b"
	issuerA := "{{base}}" + issuerASuffix
	issuerB := "{{base}}" + issuerBSuffix
	script := newOAuthScript().
		handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, issuerA, issuerB)).
		handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata(issuerA, func(meta map[string]any) {
			meta["authorization_endpoint"] = "{{base}}/authorize-a"
			meta["token_endpoint"] = "{{base}}/token-a"
			meta["authorization_response_iss_parameter_supported"] = true
		})).
		handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata(issuerB, func(meta map[string]any) {
			meta["authorization_endpoint"] = "{{base}}/authorize-b"
			meta["token_endpoint"] = "{{base}}/token-b"
			meta["authorization_response_iss_parameter_supported"] = true
		})).
		handle("/token-a",
			oauthScriptResponse{JSON: flowTestTokenSuccess("tok-a-1", "ref-a-1", "docs:read")},
			oauthScriptResponse{JSON: flowTestTokenSuccess("tok-a-2", "ref-a-2", "docs:read")},
		).
		handleJSON("/token-b", flowTestTokenSuccess("tok-b-1", "ref-b-1", "docs:read"))
	server := startTLSOAuthTestServer(t, script)
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
	saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

	completeFor := func(issuer, code string) {
		t.Helper()
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:   flowTestName,
			CWD:    "/workspace",
			Issuer: issuer,
		})
		if err != nil {
			t.Fatalf("BeginLogin(%s): %v", issuer, err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, code, flow.state, issuer),
		})
		if err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(%s) = (%+v, %v)", issuer, complete, err)
		}
	}

	resolvedA := server.URL + issuerASuffix
	resolvedB := server.URL + issuerBSuffix
	completeFor(resolvedA, "code-a-1")
	completeFor(resolvedA, "code-a-2")
	if err := svc.Manager.MarkReauthRequired(context.Background(), flowTestEndpoint, resolvedA, "tok-a-2", 2); err != nil {
		t.Fatalf("MarkReauthRequired(A): %v", err)
	}

	completeFor(resolvedB, "code-b-1")
	recA, foundA, err := store.LoadToken(resolvedA, flowTestEndpoint)
	if err != nil || !foundA {
		t.Fatalf("LoadToken(A) = (%+v, %v, %v)", recA, foundA, err)
	}
	recB, foundB, err := store.LoadToken(resolvedB, flowTestEndpoint)
	if err != nil || !foundB {
		t.Fatalf("LoadToken(B) = (%+v, %v, %v)", recB, foundB, err)
	}
	if recB.SignInGeneration <= recA.SignInGeneration {
		t.Fatalf("issuer B SignInGeneration = %d, want > issuer A generation %d", recB.SignInGeneration, recA.SignInGeneration)
	}

	status, err := svc.Manager.StatusForConfig(context.Background(), flowTestEndpoint, cfg)
	if err != nil {
		t.Fatalf("StatusForConfig: %v", err)
	}
	if status.State != AuthStateSignedIn || status.Issuer != resolvedB {
		t.Fatalf("StatusForConfig = (%q, issuer=%q), want (%q, issuer=%q)", status.State, status.Issuer, AuthStateSignedIn, resolvedB)
	}
}

func TestService_BeginLoginProbesWhenLiveChallengeHasEmptyResourceMetadataURL(t *testing.T) {
	t.Parallel()
	cfg := Config{ClientID: "header-only-stepup-client"}
	script := newOAuthScript().
		handleJSON("/header-only-prm", flowTestProtectedResource("{{base}}/mcp", []string{"files:read"}, "{{base}}")).
		handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		})).
		handleJSON("/token", flowTestTokenSuccess("stepup-access", "stepup-refresh", "files:read files:write"))
	server := startTLSOAuthTestServer(t, script)
	script.handle("/mcp", oauthScriptResponse{
		Status: http.StatusUnauthorized,
		Headers: map[string]string{
			"WWW-Authenticate": `Bearer resource_metadata="` + server.URL + `/header-only-prm", scope="files:read"`,
		},
	})
	endpoint := server.URL + "/mcp"
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, endpoint, cfg), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	fingerprint := EndpointFingerprint(endpoint, &cfg)

	// Seed an existing granted token plus a live 403 challenge record whose
	// ResourceMetadataURL is empty (header-only PRM was not repeated on 403).
	saveStoreTestToken(t, store, TokenRecord{
		Version:               recordVersion,
		Issuer:                server.URL,
		Endpoint:              endpoint,
		Resource:              endpoint,
		TokenEndpoint:         server.URL + "/token",
		ClientID:              cfg.ClientID,
		ClientSource:          ClientSourceConfig,
		RedirectURI:           DefaultRedirectURI,
		RequestedScopes:       []string{"files:read"},
		GrantedScopes:         []string{"files:read"},
		PendingRequiredScopes: []string{"files:write"},
		SignInGeneration:      1,
		AccessToken:           "old-access",
		State:                 TokenStateOK,
	})
	saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, fingerprint, "", nil, []string{"files:write"}, clock.Now()))

	login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
		Name:   flowTestName,
		CWD:    "/workspace",
		Scopes: []string{"files:write"},
	})
	if err != nil {
		t.Fatalf("BeginLogin with empty ResourceMetadataURL challenge: %v", err)
	}
	if login.Issuer != server.URL || login.Resource != endpoint {
		t.Fatalf("login = %+v, want issuer=%q resource=%q", login, server.URL, endpoint)
	}
	for _, wantScope := range []string{"files:read", "files:write"} {
		if !slices.Contains(login.Scopes, wantScope) {
			t.Fatalf("login scopes = %v, missing %q", login.Scopes, wantScope)
		}
	}
	ch, found, chErr := store.LoadChallenge(endpoint)
	if chErr != nil || !found {
		t.Fatalf("LoadChallenge = (%+v, %v, %v)", ch, found, chErr)
	}
	if ch.ResourceMetadataURL != server.URL+"/header-only-prm" {
		t.Fatalf("merged challenge ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, server.URL+"/header-only-prm")
	}
	if !slices.Contains(ch.RequiredScopes, "files:write") {
		t.Fatalf("merged challenge RequiredScopes = %v, lost files:write", ch.RequiredScopes)
	}

	flow := flowTestFlow(t, svc, login.FlowID)
	complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
		Name:        flowTestName,
		FlowID:      login.FlowID,
		RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "stepup-code", flow.state, server.URL),
	})
	if err != nil || complete.Restart {
		t.Fatalf("CompleteLogin = (%+v, %v)", complete, err)
	}
}

func TestService_OverlappingInvalidClientDoesNotDeleteNewerCachedClient(t *testing.T) {
	t.Parallel()

	t.Run("stale manual invalid_client preserves newer cached manual secret", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("good-access", "good-refresh", "docs:read")},
				oauthScriptResponse{Status: http.StatusUnauthorized, JSON: map[string]any{"error": "invalid_client"}},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		loginOld, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-same-id",
			ClientSecret: "old-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(old): %v", err)
		}
		loginNew, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-same-id",
			ClientSecret: "new-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(new): %v", err)
		}

		// Newer login completes first and caches new-secret.
		flowNew := flowTestFlow(t, svc, loginNew.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginNew.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginNew.RedirectURI, "code-new", flowNew.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(new) = (%+v, %v)", complete, err)
		}

		// Stale login fails with invalid_client for old-secret; must NOT delete new-secret.
		flowOld := flowTestFlow(t, svc, loginOld.FlowID)
		completeOld, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginOld.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginOld.RedirectURI, "code-old", flowOld.state, server.URL),
		})
		if err != nil || !completeOld.Restart || !completeOld.ClientRequired {
			t.Fatalf("CompleteLogin(old) = (%+v, %v), want restart+clientRequired", completeOld, err)
		}
		cached, found, loadErr := store.LoadClient(server.URL, DefaultRedirectURI)
		if loadErr != nil || !found {
			t.Fatalf("newer cached manual client was deleted by stale invalid_client: found=%v err=%v", found, loadErr)
		}
		if cached.ClientSecret != "new-secret" {
			t.Fatalf("cached ClientSecret = %q, want %q", cached.ClientSecret, "new-secret")
		}
	})

	t.Run("stale DCR invalid_client preserves newer cached DCR secret", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handle("/token", oauthScriptResponse{Status: http.StatusUnauthorized, JSON: map[string]any{"error": "invalid_client"}})
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		oldDCR := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  server.URL,
			Source:                  ClientSourceDCR,
			ClientID:                "dcr-shared-id",
			ClientSecret:            "old-dcr-secret",
			RedirectURI:             DefaultRedirectURI,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
			ResponseTypes:           []string{responseTypeCode},
		}
		if err := store.SaveClient(oldDCR); err != nil {
			t.Fatalf("SaveClient(oldDCR): %v", err)
		}
		loginOld, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin(oldDCR): %v", err)
		}
		// Newer DCR registration with rotated secret replaces cache before old flow finishes.
		newDCR := oldDCR
		newDCR.ClientSecret = "new-dcr-secret"
		if err := store.SaveClient(newDCR); err != nil {
			t.Fatalf("SaveClient(newDCR): %v", err)
		}

		flowOld := flowTestFlow(t, svc, loginOld.FlowID)
		completeOld, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginOld.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginOld.RedirectURI, "code-old-dcr", flowOld.state, server.URL),
		})
		if err != nil || !completeOld.Restart {
			t.Fatalf("CompleteLogin(oldDCR) = (%+v, %v), want restart", completeOld, err)
		}
		cached, found, loadErr := store.LoadClient(server.URL, DefaultRedirectURI)
		if loadErr != nil || !found {
			t.Fatalf("newer cached DCR client was deleted by stale invalid_client: found=%v err=%v", found, loadErr)
		}
		if cached.ClientSecret != "new-dcr-secret" {
			t.Fatalf("cached DCR ClientSecret = %q, want %q", cached.ClientSecret, "new-dcr-secret")
		}
	})
}

func TestService_PersistLoginPreservesNewerCachedClientRegistration(t *testing.T) {
	t.Parallel()

	t.Run("older DCR completion preserves newer manual registration", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-new", "refresh-new", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-old", "refresh-old", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		oldDCR := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  server.URL,
			Source:                  ClientSourceDCR,
			ClientID:                "dcr-old",
			ClientSecret:            "dcr-old-secret",
			RedirectURI:             DefaultRedirectURI,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
			ResponseTypes:           []string{responseTypeCode},
		}
		if err := store.SaveClient(oldDCR); err != nil {
			t.Fatalf("SaveClient(oldDCR): %v", err)
		}
		loginOld, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin(oldDCR): %v", err)
		}

		loginNew, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-new",
			ClientSecret: "manual-new-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(manual-new): %v", err)
		}
		flowNew := flowTestFlow(t, svc, loginNew.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginNew.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginNew.RedirectURI, "code-new", flowNew.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(manual-new) = (%+v, %v)", complete, err)
		}

		flowOld := flowTestFlow(t, svc, loginOld.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginOld.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginOld.RedirectURI, "code-old", flowOld.state, server.URL),
		}); err != nil || !complete.Restart {
			t.Fatalf("CompleteLogin(oldDCR) = (%+v, %v), want Restart=true instead of persisting unrefreshable record", complete, err)
		}
		cached, found, loadErr := store.LoadClient(server.URL, DefaultRedirectURI)
		if loadErr != nil || !found {
			t.Fatalf("LoadClient = (%+v, %v, %v)", cached, found, loadErr)
		}
		if cached.Source != ClientSourceManual || cached.ClientID != "manual-new" || cached.ClientSecret != "manual-new-secret" {
			t.Fatalf("older persistLogin clobbered newer cached client: got %+v, want manual-new", cached)
		}
		tokenRec, tokenFound, tokenErr := store.LoadToken(server.URL, flowTestEndpoint)
		if tokenErr != nil || !tokenFound || tokenRec.ClientID != "manual-new" {
			t.Fatalf("LoadToken = (%+v, %v, %v), want manual-new preserved", tokenRec, tokenFound, tokenErr)
		}
	})

	t.Run("older manual completion preserves newer manual ClientID", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-new", "refresh-new", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-old", "refresh-old", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		loginOld, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-old",
			ClientSecret: "old-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(manual-old): %v", err)
		}
		loginNew, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-new",
			ClientSecret: "new-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin(manual-new): %v", err)
		}
		flowNew := flowTestFlow(t, svc, loginNew.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginNew.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginNew.RedirectURI, "code-new", flowNew.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(manual-new) = (%+v, %v)", complete, err)
		}

		flowOld := flowTestFlow(t, svc, loginOld.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginOld.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginOld.RedirectURI, "code-old", flowOld.state, server.URL),
		}); err != nil || !complete.Restart {
			t.Fatalf("CompleteLogin(manual-old) = (%+v, %v), want Restart=true instead of persisting unrefreshable record", complete, err)
		}
		cached, found, loadErr := store.LoadClient(server.URL, DefaultRedirectURI)
		if loadErr != nil || !found {
			t.Fatalf("LoadClient = (%+v, %v, %v)", cached, found, loadErr)
		}
		if cached.Source != ClientSourceManual || cached.ClientID != "manual-new" || cached.ClientSecret != "new-secret" {
			t.Fatalf("older manual persistLogin clobbered newer manual client: got %+v, want manual-new", cached)
		}
		tokenRec, tokenFound, tokenErr := store.LoadToken(server.URL, flowTestEndpoint)
		if tokenErr != nil || !tokenFound || tokenRec.ClientID != "manual-new" {
			t.Fatalf("LoadToken = (%+v, %v, %v), want manual-new preserved", tokenRec, tokenFound, tokenErr)
		}
	})

	t.Run("explicit manual switch A to B updates cached client for refresh and revocation", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["revocation_endpoint"] = "{{base}}/revoke"
				meta["token_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
				meta["revocation_endpoint_auth_methods_supported"] = []string{"client_secret_basic"}
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-a", "refresh-a", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-b", "refresh-b", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-b-rotated", "refresh-b-rotated", "docs:read")},
			).
			handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		loginA, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-a",
			ClientSecret: "secret-a",
		})
		if err != nil {
			t.Fatalf("BeginLogin(manual-a): %v", err)
		}
		flowA := flowTestFlow(t, svc, loginA.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginA.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginA.RedirectURI, "code-a", flowA.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(manual-a) = (%+v, %v)", complete, err)
		}

		loginB, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-b",
			ClientSecret: "secret-b",
		})
		if err != nil {
			t.Fatalf("BeginLogin(manual-b): %v", err)
		}
		flowB := flowTestFlow(t, svc, loginB.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginB.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginB.RedirectURI, "code-b", flowB.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(manual-b) = (%+v, %v)", complete, err)
		}

		cached, found, loadErr := store.LoadClient(server.URL, DefaultRedirectURI)
		if loadErr != nil || !found {
			t.Fatalf("LoadClient = (%+v, %v, %v)", cached, found, loadErr)
		}
		if cached.Source != ClientSourceManual || cached.ClientID != "manual-b" || cached.ClientSecret != "secret-b" {
			t.Fatalf("cached client after manual switch A->B = %+v, want manual-b/secret-b", cached)
		}

		refreshed, err := svc.Manager.Refresh(context.Background(), flowTestEndpoint, server.URL, "access-b", cfg)
		if err != nil {
			t.Fatalf("Refresh after manual switch A->B: %v", err)
		}
		if refreshed.AccessToken != "access-b-rotated" {
			t.Fatalf("refreshed AccessToken = %q, want access-b-rotated", refreshed.AccessToken)
		}
		tokenReqs := flowTestRequestsAt(server, "/token")
		if len(tokenReqs) != 3 {
			t.Fatalf("/token request count = %d, want 3", len(tokenReqs))
		}
		wantAuthB := "Basic " + base64.StdEncoding.EncodeToString([]byte("manual-b:secret-b"))
		if got := tokenReqs[2].Header.Get("Authorization"); got != wantAuthB {
			t.Fatalf("refresh Authorization = %q, want Basic for manual-b", got)
		}
		logoutRes, err := svc.Manager.Logout(context.Background(), flowTestEndpoint)
		if err != nil {
			t.Fatalf("Logout after manual switch A->B: %v", err)
		}
		if !logoutRes.Removed || logoutRes.Warning != "" {
			t.Fatalf("Logout result = %+v, want Removed=true and empty Warning", logoutRes)
		}
		revokeReqs := flowTestRequestsAt(server, "/revoke")
		if len(revokeReqs) != 1 || revokeReqs[0].Header.Get("Authorization") != wantAuthB {
			t.Fatalf("revoke requests = %+v, want 1 with Basic for manual-b", revokeReqs)
		}
	})

	t.Run("older overlapping same-client manual flow preserves newer rotated secret", func(t *testing.T) {
		t.Parallel()
		cfg := Config{}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"docs:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handle("/token",
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-v2", "refresh-v2", "docs:read")},
				oauthScriptResponse{JSON: flowTestTokenSuccess("access-v1", "refresh-v1", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		if err := store.SaveClient(ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceManual,
			ClientID:     "manual-same",
			ClientSecret: "secret-v0",
			RedirectURI:  DefaultRedirectURI,
		}); err != nil {
			t.Fatalf("SaveClient(v0): %v", err)
		}

		loginOld, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-same",
			ClientSecret: "secret-v1",
		})
		if err != nil {
			t.Fatalf("BeginLogin(v1): %v", err)
		}
		loginNew, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-same",
			ClientSecret: "secret-v2",
		})
		if err != nil {
			t.Fatalf("BeginLogin(v2): %v", err)
		}
		flowNew := flowTestFlow(t, svc, loginNew.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginNew.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginNew.RedirectURI, "code-v2", flowNew.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(v2) = (%+v, %v)", complete, err)
		}
		flowOld := flowTestFlow(t, svc, loginOld.FlowID)
		if complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginOld.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginOld.RedirectURI, "code-v1", flowOld.state, server.URL),
		}); err != nil || complete.Restart {
			t.Fatalf("CompleteLogin(v1) = (%+v, %v)", complete, err)
		}
		cached, found, loadErr := store.LoadClient(server.URL, DefaultRedirectURI)
		if loadErr != nil || !found {
			t.Fatalf("LoadClient = (%+v, %v, %v)", cached, found, loadErr)
		}
		if cached.Source != ClientSourceManual || cached.ClientID != "manual-same" || cached.ClientSecret != "secret-v2" {
			t.Fatalf("older same-client manual flow clobbered newer secret: got %+v, want secret-v2", cached)
		}
	})
}

func TestService_LoginProbeTransportAndHeaders(t *testing.T) {
	t.Parallel()

	t.Run("legacy SSE probes with GET text/event-stream and non-Authorization static headers", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "sse-probe-client"}
		script := newOAuthScript().
			handleJSON("/custom-prm", flowTestProtectedResource("{{base}}/sse", []string{"sse:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		script.handle("/sse", oauthScriptResponse{
			Status: http.StatusUnauthorized,
			Headers: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + server.URL + `/custom-prm", scope="sse:read"`,
			},
		})
		endpoint := server.URL + "/sse"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			r := flowTestResolved(t, name, endpoint, cfg)
			r.Transport = "sse"
			r.Headers = map[string]string{
				"X-Tenant":      "acme",
				"Authorization": "Bearer must-not-be-sent",
			}
			return r, nil
		}}
		svc, _, _, _ := newFlowTestService(t, server, resolver)
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin(sse): %v", err)
		}
		if login.Issuer != server.URL || !slices.Equal(login.Scopes, []string{"sse:read"}) {
			t.Fatalf("login = %+v, want issuer %q and scopes [sse:read]", login, server.URL)
		}
		sseReqs := flowTestRequestsAt(server, "/sse")
		if len(sseReqs) != 1 {
			t.Fatalf("/sse probe count = %d, want 1", len(sseReqs))
		}
		if sseReqs[0].Method != http.MethodGet {
			t.Fatalf("/sse probe method = %q, want GET", sseReqs[0].Method)
		}
		if got := sseReqs[0].Header.Get("Accept"); !strings.Contains(strings.ToLower(got), "text/event-stream") {
			t.Fatalf("/sse probe Accept = %q, want text/event-stream", got)
		}
		if got := sseReqs[0].Header.Get("X-Tenant"); got != "acme" {
			t.Fatalf("/sse probe X-Tenant = %q, want acme", got)
		}
		if got := sseReqs[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("/sse probe Authorization = %q, want empty", got)
		}
	})

	t.Run("HTTP probe forwards non-Authorization static headers and strips Authorization", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "http-probe-client"}
		script := newOAuthScript().
			handleJSON("/custom-prm", flowTestProtectedResource("{{base}}/mcp", []string{"http:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		script.handle("/mcp", oauthScriptResponse{
			Status: http.StatusUnauthorized,
			Headers: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + server.URL + `/custom-prm", scope="http:read"`,
			},
		})
		endpoint := server.URL + "/mcp"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			r := flowTestResolved(t, name, endpoint, cfg)
			r.Transport = "http"
			r.Headers = map[string]string{
				"X-Workspace":   "team-a",
				"authorization": "Bearer must-not-be-sent",
			}
			return r, nil
		}}
		svc, _, _, _ := newFlowTestService(t, server, resolver)
		if _, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"}); err != nil {
			t.Fatalf("BeginLogin(http): %v", err)
		}
		mcpReqs := flowTestRequestsAt(server, "/mcp")
		if len(mcpReqs) != 1 || mcpReqs[0].Method != http.MethodPost {
			t.Fatalf("/mcp probe requests = %+v, want one POST", mcpReqs)
		}
		if got := mcpReqs[0].Header.Get("X-Workspace"); got != "team-a" {
			t.Fatalf("/mcp probe X-Workspace = %q, want team-a", got)
		}
		if got := mcpReqs[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("/mcp probe Authorization = %q, want empty", got)
		}
	})
}

func TestService_ConfiguredClientMismatchFiltering(t *testing.T) {
	t.Parallel()

	t.Run("BeginLogin ignores mismatched client records for issuer preference and scope carry-over", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource("{{base}}/mcp", []string{"default:read"}, "{{base}}/issuer-a", "{{base}}/issuer-b")).
			handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata("{{base}}/issuer-a", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/.well-known/oauth-authorization-server/issuer-b", flowTestAuthMetadata("{{base}}/issuer-b", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		cfg := Config{ClientID: "client-new"}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, _ := newFlowTestService(t, server, resolver)

		// Seed issuer-a with a mismatched old client that has pending scopes, and
		// issuer-b with a matching client.
		recOld := TokenRecord{
			Version:               recordVersion,
			Issuer:                server.URL + "/issuer-a",
			Endpoint:              endpoint,
			Resource:              endpoint,
			TokenEndpoint:         server.URL + "/issuer-a/token",
			ClientID:              "client-old",
			ClientSource:          ClientSourceConfig,
			RequestedScopes:       []string{"stale:scope"},
			GrantedScopes:         []string{"stale:scope"},
			PendingRequiredScopes: []string{"stale:pending"},
			SignInGeneration:      1,
			AccessToken:           "old-token",
			State:                 TokenStateOK,
		}
		recMatch := recOld
		recMatch.Issuer = server.URL + "/issuer-b"
		recMatch.TokenEndpoint = server.URL + "/issuer-b/token"
		recMatch.ClientID = "client-new"
		recMatch.RequestedScopes = []string{"good:read"}
		recMatch.GrantedScopes = []string{"good:read"}
		recMatch.PendingRequiredScopes = nil
		saveStoreTestToken(t, store, recOld)
		saveStoreTestToken(t, store, recMatch)

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if login.Issuer != server.URL+"/issuer-b" {
			t.Fatalf("login Issuer = %q, want compatible issuer %q", login.Issuer, server.URL+"/issuer-b")
		}
		if slices.Contains(login.Scopes, "stale:pending") || slices.Contains(login.Scopes, "stale:scope") {
			t.Fatalf("login Scopes = %v leaked mismatched client scopes", login.Scopes)
		}
	})

	t.Run("persistLogin does not carry over pending scopes from mismatched client record", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource("{{base}}/mcp", []string{"fresh:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("new-access", "new-refresh", "fresh:read"))
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		cfg := Config{ClientID: "client-new"}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, _ := newFlowTestService(t, server, resolver)

		saveStoreTestToken(t, store, TokenRecord{
			Version:               recordVersion,
			Issuer:                server.URL,
			Endpoint:              endpoint,
			Resource:              endpoint,
			TokenEndpoint:         server.URL + "/token",
			ClientID:              "client-old",
			ClientSource:          ClientSourceConfig,
			PendingRequiredScopes: []string{"old-client:admin"},
			SignInGeneration:      3,
			AccessToken:           "old-access",
			State:                 TokenStateOK,
		})

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-1", flow.state, server.URL),
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		stored, found, err := store.LoadToken(server.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
		}
		if stored.SignInGeneration != 4 {
			t.Fatalf("SignInGeneration = %d, want 4", stored.SignInGeneration)
		}
		if len(stored.PendingRequiredScopes) != 0 {
			t.Fatalf("PendingRequiredScopes = %v, want empty (must not inherit from mismatched old client)", stored.PendingRequiredScopes)
		}
	})

	t.Run("explicit manual client override ignores old manual client records in BeginLogin and persistLogin", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource("{{base}}/mcp", []string{"default:read"}, "{{base}}/issuer-a", "{{base}}/issuer-b")).
			handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata("{{base}}/issuer-a", func(meta map[string]any) {
				meta["token_endpoint"] = "{{base}}/issuer-a/token"
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/.well-known/oauth-authorization-server/issuer-b", flowTestAuthMetadata("{{base}}/issuer-b", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/issuer-a/token", flowTestTokenSuccess("new-b-access", "new-b-refresh", "default:read"))
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		cfg := Config{}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, _ := newFlowTestService(t, server, resolver)

		saveStoreTestToken(t, store, TokenRecord{
			Version:               recordVersion,
			Issuer:                server.URL + "/issuer-a",
			Endpoint:              endpoint,
			Resource:              endpoint,
			TokenEndpoint:         server.URL + "/issuer-a/token",
			ClientID:              "manual-a",
			ClientSource:          ClientSourceManual,
			RequestedScopes:       []string{"stale:scope"},
			GrantedScopes:         []string{"stale:scope"},
			PendingRequiredScopes: []string{"stale:pending"},
			SignInGeneration:      2,
			AccessToken:           "old-a-token",
			State:                 TokenStateOK,
		})
		saveStoreTestToken(t, store, TokenRecord{
			Version:          recordVersion,
			Issuer:           server.URL + "/issuer-b",
			Endpoint:         endpoint,
			Resource:         endpoint,
			TokenEndpoint:    server.URL + "/issuer-b/token",
			ClientID:         "manual-b",
			ClientSource:     ClientSourceManual,
			RequestedScopes:  []string{"b:read"},
			GrantedScopes:    []string{"b:read"},
			SignInGeneration: 1,
			AccessToken:      "b-token",
			State:            TokenStateOK,
		})

		loginAuto, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			ClientID:     "manual-b",
			ClientSecret: "secret-b",
		})
		if err != nil {
			t.Fatalf("BeginLogin(auto manual-b): %v", err)
		}
		if loginAuto.Issuer != server.URL+"/issuer-b" {
			t.Fatalf("auto Issuer = %q, want %q", loginAuto.Issuer, server.URL+"/issuer-b")
		}
		if slices.Contains(loginAuto.Scopes, "stale:pending") || slices.Contains(loginAuto.Scopes, "stale:scope") {
			t.Fatalf("auto Scopes = %v leaked old manual-a scopes", loginAuto.Scopes)
		}

		loginPinned, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace",
			Issuer:       server.URL + "/issuer-a",
			ClientID:     "manual-b",
			ClientSecret: "secret-b",
		})
		if err != nil {
			t.Fatalf("BeginLogin(pinned issuer-a manual-b): %v", err)
		}
		if slices.Contains(loginPinned.Scopes, "stale:pending") || slices.Contains(loginPinned.Scopes, "stale:scope") {
			t.Fatalf("pinned Scopes = %v leaked old manual-a scopes", loginPinned.Scopes)
		}
		flowPinned := flowTestFlow(t, svc, loginPinned.FlowID)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginPinned.FlowID,
			RedirectURL: flowTestCodeRedirect(t, loginPinned.RedirectURI, "code-b", flowPinned.state, server.URL+"/issuer-a"),
		}); err != nil {
			t.Fatalf("CompleteLogin(pinned manual-b): %v", err)
		}
		stored, found, err := store.LoadToken(server.URL+"/issuer-a", endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken(issuer-a) = (%+v, %v, %v)", stored, found, err)
		}
		if stored.ClientID != "manual-b" || len(stored.PendingRequiredScopes) != 0 {
			t.Fatalf("stored record = %+v, want ClientID=manual-b and empty PendingRequiredScopes", stored)
		}
	})
}

func TestServiceCompletionValidation(t *testing.T) {
	t.Parallel()

	newValidationEnv := func(t *testing.T, cfg Config, metaEdit func(map[string]any)) (*oauthTestServer, *Service, *Store, *flowTestClock, *flowFakeResolver) {
		t.Helper()
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				if metaEdit != nil {
					metaEdit(meta)
				} else {
					meta["authorization_response_iss_parameter_supported"] = true
				}
			})).
			handleJSON("/token", flowTestTokenSuccess("validation-access", "validation-refresh", ""))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		return server, svc, store, clock, resolver
	}

	beginValidationFlow := func(t *testing.T, svc *Service) (LoginResponse, loginFlow) {
		t.Helper()
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if login.AuthURL == "" || login.FlowID == "" {
			t.Fatalf("login response = %+v", login)
		}
		return login, flowTestFlow(t, svc, login.FlowID)
	}

	t.Run("state and redirect parse errors keep flow live", func(t *testing.T) {
		t.Parallel()
		server, svc, store, _, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)
		login, flow := beginValidationFlow(t, svc)

		wrongState := flowTestCodeRedirect(t, login.RedirectURI, "code-1", "wrong-state", server.URL)
		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{Name: flowTestName, FlowID: login.FlowID, RedirectURL: wrongState})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 1 {
			t.Fatal("flow was consumed by a state mismatch")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran on a state mismatch")
		}

		wrongRedirect := flowTestCodeRedirect(t, "http://127.0.0.1:18901/other/callback", "code-1", flow.state, server.URL)
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{Name: flowTestName, FlowID: login.FlowID, RedirectURL: wrongRedirect})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 1 {
			t.Fatal("flow was consumed by a redirect mismatch")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran on a redirect mismatch")
		}

		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-1", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin after corrections: %v", err)
		}
		if complete.Name != flowTestName || complete.Restart {
			t.Fatalf("complete response = %+v", complete)
		}
		if len(flowTestRequestsAt(server, "/token")) != 1 {
			t.Fatal("token exchange did not run once after correction")
		}
		if record, found, err := store.LoadToken(server.URL, flowTestEndpoint); err != nil || !found || record.AccessToken != "validation-access" {
			t.Fatalf("stored token record: found=%v err=%v record=%+v", found, err, record)
		}
	})

	t.Run("missing or wrong required issuer consumes flow without exchange", func(t *testing.T) {
		t.Parallel()
		server, svc, _, _, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)

		login, flow := beginValidationFlow(t, svc)
		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-missing-iss", flow.state, ""),
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by a missing issuer")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran without required issuer")
		}
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-missing-iss", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)

		login, flow = beginValidationFlow(t, svc)
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-wrong-iss", flow.state, "https://other-issuer.example.test"),
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by a wrong issuer")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran with wrong issuer")
		}
	})

	t.Run("empty or duplicate iss consumes flow without exchange while malformed state remains live", func(t *testing.T) {
		t.Parallel()
		server, svc, store, _, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)

		consumingCases := []struct {
			name        string
			redirectURL func(base, state string) string
		}{
			{
				name: "empty iss",
				redirectURL: func(base, state string) string {
					return base + "?code=code-empty-iss&state=" + url.QueryEscape(state) + "&iss="
				},
			},
			{
				name: "bare iss without value",
				redirectURL: func(base, state string) string {
					return base + "?code=code-bare-iss&state=" + url.QueryEscape(state) + "&iss"
				},
			},
			{
				name: "duplicate iss",
				redirectURL: func(base, state string) string {
					return base + "?code=code-dup-iss&state=" + url.QueryEscape(state) +
						"&iss=" + url.QueryEscape(server.URL) +
						"&iss=" + url.QueryEscape("https://other-issuer.example.test")
				},
			},
			{
				name: "empty iss before duplicate iss",
				redirectURL: func(base, state string) string {
					return base + "?code=code-dup-empty-iss&state=" + url.QueryEscape(state) +
						"&iss=&iss=" + url.QueryEscape(server.URL)
				},
			},
			{
				name: "empty iss without code or error",
				redirectURL: func(base, state string) string {
					return base + "?state=" + url.QueryEscape(state) + "&iss="
				},
			},
			{
				name: "duplicate iss without code or error",
				redirectURL: func(base, state string) string {
					return base + "?state=" + url.QueryEscape(state) +
						"&iss=" + url.QueryEscape(server.URL) +
						"&iss=" + url.QueryEscape("https://other-issuer.example.test")
				},
			},
		}
		for _, tc := range consumingCases {
			login, flow := beginValidationFlow(t, svc)
			_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
				Name:        flowTestName,
				FlowID:      login.FlowID,
				RedirectURL: tc.redirectURL(login.RedirectURI, flow.state),
			})
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if flowTestFlowCount(svc) != 0 {
				t.Fatalf("%s: flow was not consumed", tc.name)
			}
			if len(flowTestRequestsAt(server, "/token")) != 0 {
				t.Fatalf("%s: token exchange ran on invalid iss", tc.name)
			}
			_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
				Name:        flowTestName,
				FlowID:      login.FlowID,
				RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-retry", flow.state, server.URL),
			})
			requireAuthErrorKind(t, err, ErrKindFlowExpired)
		}

		login, flow := beginValidationFlow(t, svc)
		for _, badRedirect := range []string{
			login.RedirectURI + "?code=c&state=wrong-state&iss=",
			login.RedirectURI + "?code=c&state=" + url.QueryEscape(flow.state) + "&state=dup&iss=" + url.QueryEscape(server.URL),
		} {
			_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
				Name:        flowTestName,
				FlowID:      login.FlowID,
				RedirectURL: badRedirect,
			})
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if flowTestFlowCount(svc) != 1 {
				t.Fatalf("malformed/mismatched state redirect %q consumed live flow", badRedirect)
			}
		}
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-valid", flow.state, server.URL),
		})
		if err != nil || complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("CompleteLogin after retryable state error = (%+v, %v), want success", complete, err)
		}
		if record, found, loadErr := store.LoadToken(server.URL, flowTestEndpoint); loadErr != nil || !found || record.AccessToken != "validation-access" {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want validation-access", record, found, loadErr)
		}
	})

	t.Run("returned issuer is verified when not required", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = false
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handleJSON("/token", flowTestTokenSuccess("unused", "unused", ""))
		server := startTLSOAuthTestServer(t, script)
		// Config clients require issuer identification support; DCR without it
		// derives an issuer-specific redirect URI for mix-up defense.
		derived, err := DeriveIssuerRedirectURI(DefaultRedirectURI, server.URL)
		if err != nil {
			t.Fatalf("DeriveIssuerRedirectURI: %v", err)
		}
		server.script.handleJSON("/register", registrationTestDCRResponse(derived, "dcr-issuer-check"))
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, Config{}), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &Config{})
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, flow := beginValidationFlow(t, svc)
		if login.RedirectURI != derived {
			t.Fatalf("RedirectURI = %q, want %q", login.RedirectURI, derived)
		}
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, derived, "code-unexpected-iss", flow.state, "https://other-issuer.example.test"),
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by an unexpected issuer")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran with wrong returned issuer")
		}

		login, flow = beginValidationFlow(t, svc)
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: derived + "?code=code-empty-returned-iss&state=" + url.QueryEscape(flow.state) + "&iss=",
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by an empty returned issuer")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran with empty returned issuer")
		}
	})

	t.Run("changed config returns restart", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "validation-client", Scopes: []string{"one"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("unused", "unused", ""))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		login, flow := beginValidationFlow(t, svc)

		cfg.Scopes = []string{"one", "two"}
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-config-change", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if !complete.Restart || complete.Name != flowTestName || complete.ClientRequired || complete.Continuation != "" {
			t.Fatalf("complete response = %+v, want restart", complete)
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by config change")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran after config change")
		}
	})

	t.Run("changed endpoint returns restart", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "validation-client"}
		endpoint := flowTestEndpoint
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("unused", "unused", ""))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		login, flow := beginValidationFlow(t, svc)

		endpoint = "https://mcp.example.test/moved"
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-endpoint-change", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if !complete.Restart || complete.Name != flowTestName || complete.ClientRequired || complete.Continuation != "" {
			t.Fatalf("complete response = %+v, want restart", complete)
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by endpoint change")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran after endpoint change")
		}
	})

	t.Run("changed resource returns restart", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("unused", "unused", ""))
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		server.script.handle("/.well-known/oauth-protected-resource/mcp",
			oauthScriptResponse{Status: http.StatusNotFound},
			oauthScriptResponse{JSON: flowTestProtectedResource(endpoint, nil, "{{base}}")},
		)
		server.script.handleJSON("/.well-known/oauth-protected-resource", flowTestProtectedResource("{{base}}", nil, "{{base}}"))
		cfg := Config{ClientID: "validation-client"}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, _, _, _ := newFlowTestService(t, server, resolver)
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if login.Resource != server.URL {
			t.Fatalf("Resource = %q, want origin root %q", login.Resource, server.URL)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-resource-change", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if !complete.Restart || complete.Name != flowTestName || complete.ClientRequired || complete.Continuation != "" {
			t.Fatalf("complete response = %+v, want restart", complete)
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by resource change")
		}
		if count := len(flowTestRequestsAt(server, "/.well-known/oauth-protected-resource/mcp")); count != 2 {
			t.Fatalf("path-scoped metadata requests = %d, want 2", count)
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran after resource change")
		}
	})

	t.Run("issuer no longer advertised returns restart", func(t *testing.T) {
		t.Parallel()
		const (
			issuerASuffix = "/as-a"
			issuerBSuffix = "/as-b"
		)
		issuerA := "{{base}}" + issuerASuffix
		issuerB := "{{base}}" + issuerBSuffix
		cfg := Config{ClientID: "validation-client"}
		script := newOAuthScript().
			handle("/prm",
				oauthScriptResponse{JSON: flowTestProtectedResource(flowTestEndpoint, nil, issuerA)},
				oauthScriptResponse{JSON: flowTestProtectedResource(flowTestEndpoint, nil, issuerB)},
			).
			handleJSON("/.well-known/oauth-authorization-server"+issuerASuffix, flowTestAuthMetadata(issuerA, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-a"
				meta["token_endpoint"] = "{{base}}/token-a"
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/.well-known/oauth-authorization-server"+issuerBSuffix, flowTestAuthMetadata(issuerB, func(meta map[string]any) {
				meta["authorization_endpoint"] = "{{base}}/authorize-b"
				meta["token_endpoint"] = "{{base}}/token-b"
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("unused", "unused", ""))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		login, flow := beginValidationFlow(t, svc)
		if login.Issuer != server.URL+issuerASuffix {
			t.Fatalf("Issuer = %q, want %q", login.Issuer, server.URL+issuerASuffix)
		}

		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-issuer-change", flow.state, server.URL+issuerASuffix),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if !complete.Restart || complete.Name != flowTestName || complete.ClientRequired || complete.Continuation != "" {
			t.Fatalf("complete response = %+v, want restart", complete)
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by issuer change")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran after issuer change")
		}
	})

	t.Run("one-time flow consumed after exchange attempt", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handle("/token",
				oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_grant"}},
				oauthScriptResponse{JSON: flowTestTokenSuccess("should-not-run", "should-not-run", "")},
			)
		server := startTLSOAuthTestServer(t, script)
		cfg := Config{ClientID: "validation-client"}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		login, flow := beginValidationFlow(t, svc)
		redirect := flowTestCodeRedirect(t, login.RedirectURI, "code-once", flow.state, server.URL)

		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{Name: flowTestName, FlowID: login.FlowID, RedirectURL: redirect})
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed by the exchange attempt")
		}
		if len(flowTestRequestsAt(server, "/token")) != 1 {
			t.Fatal("token exchange did not run once")
		}
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{Name: flowTestName, FlowID: login.FlowID, RedirectURL: redirect})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)
		if len(flowTestRequestsAt(server, "/token")) != 1 {
			t.Fatal("token exchange ran twice for one flow")
		}
	})

	t.Run("error redirect handled without exchange", func(t *testing.T) {
		t.Parallel()
		server, svc, _, _, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)
		login, flow := beginValidationFlow(t, svc)
		loginMissingISS, flowMissingISS := beginValidationFlow(t, svc)
		server.script.handle("/prm", oauthScriptResponse{Status: http.StatusInternalServerError})
		server.script.handle("/.well-known/oauth-authorization-server", oauthScriptResponse{Status: http.StatusInternalServerError})
		server.ResetRequests()

		errorRedirect := flowTestErrorRedirect(t, login.RedirectURI, flow.state, server.URL, "access_denied", "description-marker")
		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{Name: flowTestName, FlowID: login.FlowID, RedirectURL: errorRedirect})
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(err.Error(), "description-marker") {
			t.Fatalf("error leaked the authorization error description: %v", err)
		}
		if reqs := server.Requests(); len(reqs) != 0 {
			t.Fatalf("error redirect triggered unexpected HTTP requests %v, want 0", server.RequestPaths())
		}
		// Consumed flow cannot be replayed.
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-after-error", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)

		// Required issuer is still validated on an error redirect without discovery.
		missingISSRedirect := flowTestErrorRedirect(t, loginMissingISS.RedirectURI, flowMissingISS.state, "", "access_denied", "")
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      loginMissingISS.FlowID,
			RedirectURL: missingISSRedirect,
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("error redirect with missing required iss did not consume flow")
		}
		if reqs := server.Requests(); len(reqs) != 0 {
			t.Fatalf("missing-iss error redirect triggered unexpected HTTP requests %v, want 0", server.RequestPaths())
		}
	})

	t.Run("flow expires after default TTL with injected clock", func(t *testing.T) {
		t.Parallel()
		server, svc, _, clock, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)
		login, flow := beginValidationFlow(t, svc)

		clock.Advance(14 * time.Minute)
		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-late", "wrong-state", server.URL),
		})
		if authErr, ok := errors.AsType[*AuthError](err); !ok || authErr.Kind == ErrKindFlowExpired {
			t.Fatalf("flow expired before 15m: %v", err)
		}
		if flowTestFlowCount(svc) != 1 {
			t.Fatal("flow was consumed before expiry")
		}

		clock.Advance(1 * time.Minute)
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-late", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("expired flow was not discarded")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran on an expired flow")
		}
	})

	t.Run("custom FlowTTL bounds flow lifetime", func(t *testing.T) {
		t.Parallel()
		server, svc, _, clock, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)
		svc.FlowTTL = 2 * time.Minute
		login, flow := beginValidationFlow(t, svc)

		clock.Advance(1 * time.Minute)
		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-short-ttl", "wrong-state", server.URL),
		})
		if authErr, ok := errors.AsType[*AuthError](err); !ok || authErr.Kind == ErrKindFlowExpired {
			t.Fatalf("flow expired before FlowTTL: %v", err)
		}
		clock.Advance(1 * time.Minute)
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-short-ttl", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("custom-TTL flow was not discarded")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran on an expired custom-TTL flow")
		}
	})

	t.Run("flow expiring during completion discovery does not exchange", func(t *testing.T) {
		t.Parallel()
		server, svc, _, clock, _ := newValidationEnv(t, Config{ClientID: "validation-client"}, nil)
		login, flow := beginValidationFlow(t, svc)
		cfg := Config{ClientID: "validation-client"}
		svc.Resolve = func(_ context.Context, name, _ string) (ResolvedServer, error) {
			clock.Advance(15 * time.Minute)
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}
		_, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-clock-during-discovery", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran after flow expired during discovery")
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("expired flow was not discarded")
		}
	})
}

func TestServiceClientRejectionOutcomes(t *testing.T) {
	t.Parallel()

	t.Run("manual cached client invalid_client deletes cache and returns restart clientRequired continuation", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["token_endpoint_auth_methods_supported"] = []string{authMethodClientSecretBasic}
			})).
			handle("/token",
				oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_client"}},
				oauthScriptResponse{JSON: flowTestTokenSuccess("manual-access-2", "manual-refresh-2", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		baseTransport := server.Client.Transport
		svc.HTTPClient = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodPost && request.URL.Path == "/token" {
				clock.Advance(5 * time.Minute)
			}
			return baseTransport.RoundTrip(request)
		})}
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		if err := store.SaveClient(ClientRecord{
			Version:                 recordVersion,
			Issuer:                  server.URL,
			Source:                  ClientSourceManual,
			ClientID:                "manual-1",
			ClientSecret:            "manual-secret-1",
			RedirectURI:             DefaultRedirectURI,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin cached manual: %v", err)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("client_id"); got != "manual-1" {
			t.Fatalf("authorize client_id = %q, want manual-1", got)
		}
		if !slices.Equal(login.Scopes, []string{"docs:read"}) {
			t.Fatalf("Scopes = %v, want [docs:read]", login.Scopes)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "manual-code-1", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if !complete.Restart || !complete.ClientRequired || complete.Continuation == "" || complete.Name != flowTestName {
			t.Fatalf("complete response = %+v, want restart+clientRequired+continuation", complete)
		}
		if _, found, err := store.LoadClient(server.URL, DefaultRedirectURI); err != nil || found {
			t.Fatalf("rejected cached manual client still present: found=%v err=%v", found, err)
		}
		tokenRequests := flowTestRequestsAt(server, "/token")
		if len(tokenRequests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(tokenRequests))
		}
		wantOldAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("manual-1:manual-secret-1"))
		if got := tokenRequests[0].Header.Get("Authorization"); got != wantOldAuth {
			t.Fatalf("first token Authorization header = %q, want manual-1 basic auth", got)
		}
		clock.Advance(10*time.Minute + time.Second)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		retry, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: complete.Continuation,
			ClientID:     "manual-2",
			ClientSecret: "manual-secret-2",
		})
		if err != nil {
			t.Fatalf("BeginLogin retry: %v", err)
		}
		if retry.ClientRequired || retry.Continuation != "" || retry.FlowID == "" || retry.Issuer != server.URL {
			t.Fatalf("retry response = %+v", retry)
		}
		if got := flowTestAuthQuery(t, retry.AuthURL).Get("client_id"); got != "manual-2" {
			t.Fatalf("retry authorize client_id = %q, want manual-2", got)
		}
		if !slices.Equal(retry.Scopes, []string{"docs:read"}) {
			t.Fatalf("retry Scopes = %v, want [docs:read]", retry.Scopes)
		}
		if _, found, err := store.LoadClient(server.URL, DefaultRedirectURI); err != nil || found {
			t.Fatalf("retry manual client cached before exchange: found=%v err=%v", found, err)
		}
		flow2 := flowTestFlow(t, svc, retry.FlowID)
		complete2, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      retry.FlowID,
			RedirectURL: flowTestCodeRedirect(t, retry.RedirectURI, "manual-code-2", flow2.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin retry: %v", err)
		}
		if complete2 != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("retry complete response = %+v", complete2)
		}
		tokenRequests = flowTestRequestsAt(server, "/token")
		if len(tokenRequests) != 2 {
			t.Fatalf("token requests = %d, want 2", len(tokenRequests))
		}
		wantNewAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("manual-2:manual-secret-2"))
		if got := tokenRequests[1].Header.Get("Authorization"); got != wantNewAuth {
			t.Fatalf("second token Authorization header = %q, want manual-2 basic auth", got)
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		if record.ClientID != "manual-2" ||
			record.ClientSource != ClientSourceManual ||
			record.TokenEndpointAuthMethod != authMethodClientSecretBasic ||
			record.AccessToken != "manual-access-2" ||
			!slices.Equal(record.RequestedScopes, []string{"docs:read"}) ||
			!slices.Equal(record.GrantedScopes, []string{"docs:read"}) {
			t.Fatalf("stored token record = %+v", record)
		}
		if record.Expiry == nil || !record.Expiry.Equal(clock.Now().Add(time.Hour)) {
			t.Fatalf("stored token expiry = %v, want %v", record.Expiry, clock.Now().Add(time.Hour))
		}
		cached, found, err := store.LoadClient(server.URL, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient: found=%v err=%v", found, err)
		}
		if cached.Source != ClientSourceManual ||
			cached.ClientID != "manual-2" ||
			cached.ClientSecret != "manual-secret-2" ||
			cached.RedirectURI != DefaultRedirectURI ||
			cached.TokenEndpointAuthMethod != authMethodClientSecretBasic {
			t.Fatalf("cached manual client = %+v", cached)
		}
	})

	t.Run("cached manual client invalid_client under configured CIMD allows continuation retry", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["client_id_metadata_document_supported"] = true
				meta["token_endpoint_auth_methods_supported"] = []string{authMethodNone, authMethodClientSecretBasic}
			})).
			handleJSON("/client.json", map[string]any{
				"client_id":     "{{base}}/client.json",
				"client_name":   "Evener",
				"redirect_uris": []string{DefaultRedirectURI},
			}).
			handle("/token",
				oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_client"}},
				oauthScriptResponse{JSON: flowTestTokenSuccess("manual-cimd-access", "manual-cimd-refresh", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		cfg := Config{ClientMetadataURL: server.URL + "/client.json", Scopes: []string{"docs:read"}}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		if err := store.SaveClient(ClientRecord{
			Version:                 recordVersion,
			Issuer:                  server.URL,
			Source:                  ClientSourceManual,
			ClientID:                "manual-old",
			ClientSecret:            "manual-old-secret",
			RedirectURI:             DefaultRedirectURI,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin cached manual under CIMD: %v", err)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("client_id"); got != "manual-old" {
			t.Fatalf("authorize client_id = %q, want manual-old", got)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "code-old", flow.state, server.URL),
		})
		if err != nil || !complete.Restart || !complete.ClientRequired || complete.Continuation == "" {
			t.Fatalf("CompleteLogin(invalid_client) = (%+v, %v), want restart+clientRequired+continuation", complete, err)
		}
		retry, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
			Name:         flowTestName,
			CWD:          "/workspace/docs",
			Continuation: complete.Continuation,
			ClientID:     "manual-new",
			ClientSecret: "manual-new-secret",
		})
		if err != nil {
			t.Fatalf("BeginLogin continuation retry under CIMD: %v", err)
		}
		if got := flowTestAuthQuery(t, retry.AuthURL).Get("client_id"); got != "manual-new" {
			t.Fatalf("retry authorize client_id = %q, want manual-new", got)
		}
		flow2 := flowTestFlow(t, svc, retry.FlowID)
		complete2, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      retry.FlowID,
			RedirectURL: flowTestCodeRedirect(t, retry.RedirectURI, "code-new", flow2.state, server.URL),
		})
		if err != nil || complete2 != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("CompleteLogin retry = (%+v, %v), want success", complete2, err)
		}
		if err := store.DeleteClient(server.URL, DefaultRedirectURI); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		cimdLogin, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil || flowTestAuthQuery(t, cimdLogin.AuthURL).Get("client_id") != cfg.ClientMetadataURL {
			t.Fatalf("plain BeginLogin without manual cache = (%+v, %v), want CIMD client_id %q", cimdLogin, err, cfg.ClientMetadataURL)
		}
	})

	t.Run("cached DCR invalid_client deletes cache and returns restart", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handle("/register",
				oauthScriptResponse{JSON: registrationTestDCRResponse(DefaultRedirectURI, "dcr-1")},
				oauthScriptResponse{JSON: registrationTestDCRResponse(DefaultRedirectURI, "dcr-2")},
			).
			handle("/token",
				oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_client"}},
				oauthScriptResponse{JSON: flowTestTokenSuccess("dcr-access-2", "dcr-refresh-2", "docs:read")},
			)
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("client_id"); got != "dcr-1" {
			t.Fatalf("authorize client_id = %q, want dcr-1", got)
		}
		if cached, found, err := store.LoadClient(server.URL, DefaultRedirectURI); err != nil || !found || cached.ClientID != "dcr-1" {
			t.Fatalf("cached DCR client before completion: found=%v err=%v record=%+v", found, err, cached)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "dcr-code-1", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if !complete.Restart || complete.ClientRequired || complete.Continuation != "" || complete.Name != flowTestName {
			t.Fatalf("complete response = %+v, want restart only", complete)
		}
		if _, found, err := store.LoadClient(server.URL, DefaultRedirectURI); err != nil || found {
			t.Fatalf("rejected cached DCR client still present: found=%v err=%v", found, err)
		}
		if len(flowTestRequestsAt(server, "/register")) != 1 {
			t.Fatalf("register requests = %d, want 1", len(flowTestRequestsAt(server, "/register")))
		}
		if len(flowTestRequestsAt(server, "/token")) != 1 {
			t.Fatalf("token requests = %d, want 1", len(flowTestRequestsAt(server, "/token")))
		}

		second, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("second BeginLogin: %v", err)
		}
		if got := flowTestAuthQuery(t, second.AuthURL).Get("client_id"); got != "dcr-2" {
			t.Fatalf("second authorize client_id = %q, want dcr-2", got)
		}
		if len(flowTestRequestsAt(server, "/register")) != 2 {
			t.Fatalf("register requests = %d, want 2", len(flowTestRequestsAt(server, "/register")))
		}
		flow2 := flowTestFlow(t, svc, second.FlowID)
		complete2, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      second.FlowID,
			RedirectURL: flowTestCodeRedirect(t, second.RedirectURI, "dcr-code-2", flow2.state, server.URL),
		})
		if err != nil {
			t.Fatalf("second CompleteLogin: %v", err)
		}
		if complete2 != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("second complete response = %+v", complete2)
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		if record.ClientID != "dcr-2" || record.ClientSource != ClientSourceDCR || record.AccessToken != "dcr-access-2" {
			t.Fatalf("stored token record = %+v", record)
		}
	})

	t.Run("config pre-registered rejection is configuration error without fallback", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "config-client", ClientSecret: "config-secret-marker"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
				meta["token_endpoint_auth_methods_supported"] = []string{authMethodClientSecretBasic}
			})).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "dcr-fallback")).
			handle("/token", oauthScriptResponse{Status: http.StatusBadRequest, JSON: map[string]any{"error": "invalid_client"}})
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("client_id"); got != "config-client" {
			t.Fatalf("authorize client_id = %q, want config-client", got)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "config-code-marker", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), "config-secret-marker") || strings.Contains(err.Error(), "config-code-marker") {
			t.Fatalf("configuration error leaked secret or code: %v", err)
		}
		if len(flowTestRequestsAt(server, "/register")) != 0 {
			t.Fatal("config client rejection fell back to dynamic registration")
		}
		if len(flowTestRequestsAt(server, "/token")) != 1 {
			t.Fatalf("token requests = %d, want 1", len(flowTestRequestsAt(server, "/token")))
		}
		if tokens, err := store.ListTokens(flowTestEndpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("stored tokens after config rejection: len=%d err=%v", len(tokens), err)
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was not consumed after config client rejection")
		}
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "config-code-marker", flow.state, server.URL),
		})
		requireAuthErrorKind(t, err, ErrKindFlowExpired)
	})

	t.Run("DCR issuer-specific redirect used without issuer identification", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"docs:read"}}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = false
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handleJSON("/token", flowTestTokenSuccess("derived-access", "derived-refresh", "docs:read"))
		server := startTLSOAuthTestServer(t, script)
		derived, err := DeriveIssuerRedirectURI(DefaultRedirectURI, server.URL)
		if err != nil {
			t.Fatalf("DeriveIssuerRedirectURI: %v", err)
		}
		if derived == DefaultRedirectURI {
			t.Fatalf("derived redirect URI = %q, want issuer-specific", derived)
		}
		server.script.handleJSON("/register", registrationTestDCRResponse(derived, "dcr-derived"))
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if login.RedirectURI != derived {
			t.Fatalf("RedirectURI = %q, want derived %q", login.RedirectURI, derived)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("redirect_uri"); got != derived {
			t.Fatalf("authorize redirect_uri = %q, want derived %q", got, derived)
		}
		registerRequests := flowTestRequestsAt(server, "/register")
		if len(registerRequests) != 1 {
			t.Fatalf("register requests = %d, want 1", len(registerRequests))
		}
		registration := decodeRegistrationRequest(t, registerRequests[0])
		if !slices.Equal(registration.RedirectURIs, []string{derived}) {
			t.Fatalf("registration redirect_uris = %v, want [%s]", registration.RedirectURIs, derived)
		}

		flow := flowTestFlow(t, svc, login.FlowID)
		baseRedirect := flowTestCodeRedirect(t, DefaultRedirectURI, "derived-code", flow.state, "")
		_, err = svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: baseRedirect,
		})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if flowTestFlowCount(svc) != 1 {
			t.Fatal("flow was consumed by a redirect URI mismatch")
		}
		if len(flowTestRequestsAt(server, "/token")) != 0 {
			t.Fatal("token exchange ran on a redirect URI mismatch")
		}

		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, derived, "derived-code", flow.state, ""),
		})
		if err != nil {
			t.Fatalf("CompleteLogin with derived redirect: %v", err)
		}
		if complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("complete response = %+v", complete)
		}
		tokenRequests := flowTestRequestsAt(server, "/token")
		if len(tokenRequests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(tokenRequests))
		}
		form := tokenTestForm(t, tokenRequests[0])
		if form.Get("redirect_uri") != derived || form.Get("grant_type") != "authorization_code" {
			t.Fatalf("token form = %v", form)
		}
		if got := form.Get("client_id"); got != "dcr-derived" {
			t.Fatalf("token form client_id = %q, want dcr-derived", got)
		}
		if form.Get("code_verifier") == "" || form.Get("code_verifier") != flow.verifier {
			t.Fatalf("token form code_verifier = %q, want flow verifier", form.Get("code_verifier"))
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		if record.RedirectURI != derived ||
			record.ClientSource != ClientSourceDCR ||
			record.ClientID != "dcr-derived" ||
			record.AccessToken != "derived-access" {
			t.Fatalf("stored token record = %+v", record)
		}
	})

	t.Run("config client refused without issuer identification", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "config-client", ClientSecret: "config-secret-marker"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = false
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "dcr-fallback"))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err == nil {
			t.Fatalf("BeginLogin succeeded with config client without issuer identification: %+v", login)
		}
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if len(flowTestRequestsAt(server, "/register")) != 0 {
			t.Fatal("config client refusal fell back to dynamic registration")
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was created for refused config client")
		}
	})

	t.Run("CIMD client refused without issuer identification", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = false
				meta["client_id_metadata_document_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "dcr-fallback")).
			handleJSON("/client.json", map[string]any{
				"client_id":     "{{base}}/client.json",
				"client_name":   "Evener",
				"redirect_uris": []string{DefaultRedirectURI},
			})
		server := startTLSOAuthTestServer(t, script)
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err == nil {
			t.Fatalf("BeginLogin succeeded with CIMD client without issuer identification: %+v", login)
		}
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if len(flowTestRequestsAt(server, "/register")) != 0 {
			t.Fatal("CIMD client refusal fell back to dynamic registration")
		}
		if len(flowTestRequestsAt(server, "/client.json")) != 0 {
			t.Fatal("CIMD client refusal fetched the client metadata document")
		}
		if flowTestFlowCount(svc) != 0 {
			t.Fatal("flow was created for refused CIMD client")
		}
	})
}

func TestServiceDCRRegistrationUsesContinuationAndCache(t *testing.T) {
	t.Parallel()

	t.Run("DCR registration cache reused and negotiated methods stored", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"files:read"}}
		const secretExpiryUnix = int64(4102444800)
		registrationResponse := map[string]any{
			"client_id":                  "dcr-confidential",
			"client_secret":              "dcr-secret-marker",
			"client_secret_expires_at":   secretExpiryUnix,
			"redirect_uris":              []string{DefaultRedirectURI},
			"grant_types":                []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
			"response_types":             []string{responseTypeCode},
			"token_endpoint_auth_method": authMethodClientSecretPost,
			"registration_access_token":  "registration-token-marker",
			"registration_client_uri":    "{{base}}/register/1",
		}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
				meta["revocation_endpoint"] = "{{base}}/revoke"
				meta["token_endpoint_auth_methods_supported"] = []string{authMethodNone, authMethodClientSecretBasic, authMethodClientSecretPost}
			})).
			handleJSON("/register", registrationResponse).
			handleJSON("/token", flowTestTokenSuccess("dcr-access-1", "dcr-refresh-1", "files:read"))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, root, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", []string{"files:read"}, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if login.RedirectURI != DefaultRedirectURI || login.Issuer != server.URL {
			t.Fatalf("login response = %+v", login)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("client_id"); got != "dcr-confidential" {
			t.Fatalf("authorize client_id = %q, want dcr-confidential", got)
		}
		if !slices.Equal(login.Scopes, []string{"files:read"}) {
			t.Fatalf("Scopes = %v, want [files:read]", login.Scopes)
		}
		registerRequests := flowTestRequestsAt(server, "/register")
		if len(registerRequests) != 1 {
			t.Fatalf("register requests = %d, want 1", len(registerRequests))
		}
		registration := decodeRegistrationRequest(t, registerRequests[0])
		if !slices.Equal(registration.RedirectURIs, []string{DefaultRedirectURI}) ||
			!slices.Equal(registration.GrantTypes, []string{grantTypeAuthorizationCode, grantTypeRefreshToken}) ||
			!slices.Equal(registration.ResponseTypes, []string{responseTypeCode}) ||
			registration.TokenEndpointAuthMethod != authMethodNone {
			t.Fatalf("registration request = %+v", registration)
		}

		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "dcr-confidential-code", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("complete response = %+v", complete)
		}
		tokenRequests := flowTestRequestsAt(server, "/token")
		if len(tokenRequests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(tokenRequests))
		}
		if header := tokenRequests[0].Header.Get("Authorization"); header != "" {
			t.Fatalf("token Authorization header = %q, want client_secret_post form auth", header)
		}
		form := tokenTestForm(t, tokenRequests[0])
		if form.Get("client_id") != "dcr-confidential" ||
			form.Get("client_secret") != "dcr-secret-marker" ||
			form.Get("redirect_uri") != DefaultRedirectURI ||
			form.Get("resource") != flowTestEndpoint ||
			form.Get("code_verifier") != flow.verifier {
			t.Fatalf("token form = %v", form)
		}

		wantSecretExpiry := time.Unix(secretExpiryUnix, 0).UTC()
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		wantExpiry := clock.Now().Add(time.Hour)
		if record.ClientID != "dcr-confidential" ||
			record.ClientSource != ClientSourceDCR ||
			record.RedirectURI != DefaultRedirectURI ||
			record.TokenEndpoint != server.URL+"/token" ||
			record.RevocationEndpoint != server.URL+"/revoke" ||
			record.TokenEndpointAuthMethod != authMethodClientSecretPost ||
			record.RevocationAuthMethod != authMethodClientSecretBasic ||
			!slices.Equal(record.RequestedScopes, []string{"files:read"}) ||
			!slices.Equal(record.GrantedScopes, []string{"files:read"}) ||
			record.SignInGeneration != 1 ||
			record.AccessToken != "dcr-access-1" ||
			record.RefreshToken != "dcr-refresh-1" ||
			record.Expiry == nil ||
			!record.Expiry.Equal(wantExpiry) {
			t.Fatalf("stored token record = %+v, want expiry %v", record, wantExpiry)
		}
		tokenData, err := os.ReadFile(storeTestTokenPath(root, server.URL, flowTestEndpoint))
		if err != nil {
			t.Fatalf("read token record: %v", err)
		}
		if bytes.Contains(tokenData, []byte("dcr-secret-marker")) {
			t.Fatal("token record contains the registered client secret")
		}
		cached, found, err := store.LoadClient(server.URL, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient: found=%v err=%v", found, err)
		}
		if cached.Source != ClientSourceDCR ||
			cached.ClientID != "dcr-confidential" ||
			cached.ClientSecret != "dcr-secret-marker" ||
			cached.RedirectURI != DefaultRedirectURI ||
			cached.TokenEndpointAuthMethod != authMethodClientSecretPost ||
			cached.RevocationAuthMethod != authMethodClientSecretBasic ||
			cached.RegistrationAccessToken != "registration-token-marker" ||
			cached.RegistrationClientURI != server.URL+"/register/1" ||
			!slices.Equal(cached.GrantTypes, []string{grantTypeAuthorizationCode, grantTypeRefreshToken}) ||
			!slices.Equal(cached.ResponseTypes, []string{responseTypeCode}) ||
			cached.ClientSecretExpiresAt == nil ||
			!cached.ClientSecretExpiresAt.Equal(wantSecretExpiry) {
			t.Fatalf("cached DCR client = %+v", cached)
		}

		second, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("second BeginLogin: %v", err)
		}
		if got := flowTestAuthQuery(t, second.AuthURL).Get("client_id"); got != "dcr-confidential" {
			t.Fatalf("second authorize client_id = %q, want cached dcr-confidential", got)
		}
		if len(flowTestRequestsAt(server, "/register")) != 1 {
			t.Fatal("cached DCR registration was not reused")
		}
	})

	t.Run("expired cached DCR secret re-registers during login", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "fresh-dcr"))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, Config{}), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &Config{})
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
		expired := clock.Now().Add(-time.Hour)
		if err := store.SaveClient(ClientRecord{
			Version:                 recordVersion,
			Issuer:                  server.URL,
			Source:                  ClientSourceDCR,
			ClientID:                "stale-dcr",
			ClientSecret:            "stale-secret",
			RedirectURI:             DefaultRedirectURI,
			TokenEndpointAuthMethod: authMethodNone,
			GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
			ResponseTypes:           []string{responseTypeCode},
			ClientSecretExpiresAt:   &expired,
		}); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		if got := flowTestAuthQuery(t, login.AuthURL).Get("client_id"); got != "fresh-dcr" {
			t.Fatalf("authorize client_id = %q, want fresh-dcr", got)
		}
		if len(flowTestRequestsAt(server, "/register")) != 1 {
			t.Fatalf("register requests = %d, want 1", len(flowTestRequestsAt(server, "/register")))
		}
		cached, found, err := store.LoadClient(server.URL, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient: found=%v err=%v", found, err)
		}
		if cached.ClientID != "fresh-dcr" || cached.Source != ClientSourceDCR {
			t.Fatalf("cached client after re-registration = %+v", cached)
		}
	})

	t.Run("completion re-resolves recorded cwd", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "cwd-client"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("cwd-access", "cwd-refresh", ""))
		server := startTLSOAuthTestServer(t, script)
		endpointByCWD := map[string]string{
			"/workspace/one": flowTestEndpoint,
			"/workspace/two": "https://mcp.example.test/other",
		}
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, cwd string) (ResolvedServer, error) {
			endpoint, ok := endpointByCWD[cwd]
			if !ok {
				return ResolvedServer{}, errors.New("resolver received unexpected cwd")
			}
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/one"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			CWD:         "/workspace/two",
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "cwd-code", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("complete response = %+v", complete)
		}
		calls := resolver.recordedCalls()
		wantCalls := []flowResolveCall{
			{Name: flowTestName, CWD: "/workspace/one"},
			{Name: flowTestName, CWD: "/workspace/one"},
		}
		if !reflect.DeepEqual(calls, wantCalls) {
			t.Fatalf("resolver calls = %+v, want %+v", calls, wantCalls)
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found || record.AccessToken != "cwd-access" {
			t.Fatalf("stored token record: found=%v err=%v record=%+v", found, err, record)
		}
	})

	t.Run("completion with empty recorded cwd does not use request cwd", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "cwd-client"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("empty-cwd-access", "empty-cwd-refresh", ""))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, cwd string) (ResolvedServer, error) {
			if cwd != "" {
				return ResolvedServer{}, errors.New("resolver received unexpected cwd")
			}
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: ""})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			CWD:         "/workspace/other",
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "empty-cwd-code", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("complete response = %+v", complete)
		}
		calls := resolver.recordedCalls()
		wantCalls := []flowResolveCall{
			{Name: flowTestName, CWD: ""},
			{Name: flowTestName, CWD: ""},
		}
		if !reflect.DeepEqual(calls, wantCalls) {
			t.Fatalf("resolver calls = %+v, want %+v", calls, wantCalls)
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found || record.AccessToken != "empty-cwd-access" {
			t.Fatalf("stored token record: found=%v err=%v record=%+v", found, err, record)
		}
	})

	t.Run("DCR without refresh grant stores no refresh token", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Scopes: []string{"files:read"}}
		registrationResponse := registrationTestDCRResponse(DefaultRedirectURI, "dcr-no-refresh")
		registrationResponse["grant_types"] = []string{grantTypeAuthorizationCode}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
				meta["registration_endpoint"] = "{{base}}/register"
			})).
			handleJSON("/register", registrationResponse).
			handleJSON("/token", flowTestTokenSuccess("no-refresh-access", "unexpected-refresh-token", "files:read"))
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", []string{"files:read"}, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace/docs"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "no-refresh-code", flow.state, server.URL),
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		record, found, err := store.LoadToken(server.URL, flowTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken: found=%v err=%v", found, err)
		}
		if record.AccessToken != "no-refresh-access" || record.RefreshToken != "" {
			t.Fatalf("stored token record = %+v, want no refresh token", record)
		}
		cached, found, err := store.LoadClient(server.URL, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient: found=%v err=%v", found, err)
		}
		if !slices.Equal(cached.GrantTypes, []string{grantTypeAuthorizationCode}) {
			t.Fatalf("cached client grant types = %v, want authorization_code only", cached.GrantTypes)
		}
	})
}

func TestServiceBeginLoginExpectedFingerprint(t *testing.T) {
	t.Parallel()
	cfg := Config{ClientID: "validation-client"}
	script := newOAuthScript().
		handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
		handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		}))
	server := startTLSOAuthTestServer(t, script)
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
	saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

	login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
		Name:                        flowTestName,
		CWD:                         "/workspace",
		ExpectedEndpointFingerprint: "stale-fingerprint",
	})
	if err == nil {
		t.Fatalf("BeginLogin succeeded on stale fingerprint: %+v", login)
	}
	requireAuthErrorKind(t, err, ErrKindEndpointMoved)
	if paths := server.RequestPaths(); len(paths) != 0 {
		t.Fatalf("metadata requests before fingerprint refusal = %v", paths)
	}
	if flowTestFlowCount(svc) != 0 {
		t.Fatal("flow was created for a stale expected fingerprint")
	}
}

func TestServiceSweepExpiredEntries(t *testing.T) {
	t.Parallel()
	cfg := Config{Scopes: []string{"docs:read"}}
	script := newOAuthScript().
		handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, nil, "{{base}}")).
		handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		}))
	server := startTLSOAuthTestServer(t, script)
	resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
		return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
	}}
	svc, store, _, clock := newFlowTestService(t, server, resolver)
	fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
	saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))

	first, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil || first.Continuation == "" {
		t.Fatalf("first BeginLogin: response=%+v err=%v", first, err)
	}
	second, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil || second.Continuation == "" {
		t.Fatalf("second BeginLogin: response=%+v err=%v", second, err)
	}
	flowLogin, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
		Name:         flowTestName,
		CWD:          "/workspace",
		Continuation: first.Continuation,
		ClientID:     "manual-sweep",
		ClientSecret: "manual-sweep-secret",
	})
	if err != nil || flowLogin.FlowID == "" {
		t.Fatalf("continuation BeginLogin: response=%+v err=%v", flowLogin, err)
	}

	clock.Advance(15 * time.Minute)
	saveFlowTestChallenge(t, store, flowTestChallenge(flowTestEndpoint, fingerprint, server.URL+"/prm", nil, nil, clock.Now()))
	third, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
	if err != nil || third.Continuation == "" {
		t.Fatalf("third BeginLogin: response=%+v err=%v", third, err)
	}

	svc.mu.Lock()
	flowCount := len(svc.flows)
	continuationCount := len(svc.continuations)
	_, oldFlowPresent := svc.flows[flowLogin.FlowID]
	_, oldContinuationPresent := svc.continuations[second.Continuation]
	_, newContinuationPresent := svc.continuations[third.Continuation]
	svc.mu.Unlock()
	if flowCount != 0 || continuationCount != 1 || oldFlowPresent || oldContinuationPresent || !newContinuationPresent {
		t.Fatalf("after sweep: flows=%d continuations=%d oldFlow=%v oldContinuation=%v newContinuation=%v",
			flowCount, continuationCount, oldFlowPresent, oldContinuationPresent, newContinuationPresent)
	}
}

func TestServiceCompleteLoginClearsStaleChallengeScopes(t *testing.T) {
	t.Parallel()

	t.Run("header-only PRM preserves resource_metadata while clearing stale challenge scopes", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client"}
		script := newOAuthScript().
			handleJSON("/prm", flowTestProtectedResource(flowTestEndpoint, []string{"files:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", map[string]any{
				"access_token": "canonical-access-token",
				"token_type":   "Bearer",
				"scope":        "files:read",
				"expires_in":   3600,
			})
		server := startTLSOAuthTestServer(t, script)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, flowTestEndpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(flowTestEndpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(
			flowTestEndpoint,
			fingerprint,
			server.URL+"/prm",
			[]string{"alias:read", "files:read"},
			[]string{"alias:write"},
			clock.Now(),
		))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "canonical-code", flow.state, server.URL),
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}

		after, found, err := store.LoadChallenge(flowTestEndpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record deleted, want ResourceMetadataURL preserved for header-only PRM")
		}
		if after.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("ResourceMetadataURL = %q, want %q", after.ResourceMetadataURL, server.URL+"/prm")
		}
		if len(after.Scopes) != 0 || len(after.RequiredScopes) != 0 {
			t.Fatalf("stale challenge scopes survived CompleteLogin: scopes=%v required=%v", after.Scopes, after.RequiredScopes)
		}
	})

	t.Run("well-known challenge without resource_metadata is deleted on CompleteLogin", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "scope-client"}
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource", flowTestProtectedResource("{{base}}", []string{"files:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", map[string]any{
				"access_token": "wk-access-token",
				"token_type":   "Bearer",
				"scope":        "files:read",
				"expires_in":   3600,
			})
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(endpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(
			endpoint,
			fingerprint,
			"",
			[]string{"alias:read"},
			[]string{"alias:write"},
			clock.Now(),
		))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		flow := flowTestFlow(t, svc, login.FlowID)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "wk-code", flow.state, server.URL),
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if remaining, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want deleted", remaining, found, err)
		}
	})
}

func TestServiceBeginLoginRejectsConflictingOrIncompleteManualClient(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cfg  Config
		req  BeginLoginRequest
	}{
		{name: "manual clientId conflicts with configured clientId", cfg: Config{ClientID: "cfg-client"}, req: BeginLoginRequest{Name: flowTestName, ClientID: "manual-client"}},
		{name: "manual clientSecret without clientId", cfg: Config{}, req: BeginLoginRequest{Name: flowTestName, ClientSecret: "orphan-secret"}},
		{name: "whitespace-only manual clientId", cfg: Config{}, req: BeginLoginRequest{Name: flowTestName, ClientID: "   "}},
		{name: "whitespace-only manual clientSecret", cfg: Config{}, req: BeginLoginRequest{Name: flowTestName, ClientID: "manual-client", ClientSecret: "   "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := newOAuthScript().
				handleJSON("/.well-known/oauth-protected-resource", flowTestProtectedResource("{{base}}", []string{"files:read"}, "{{base}}")).
				handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
					meta["authorization_response_iss_parameter_supported"] = true
				}))
			server := startTLSOAuthTestServer(t, script)
			resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, server.URL+"/mcp", tc.cfg), nil
			}}
			svc, _, _, _ := newFlowTestService(t, server, resolver)
			_, err := svc.BeginLogin(context.Background(), tc.req)
			if err == nil {
				t.Fatal("BeginLogin succeeded, want configuration AuthError")
			}
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if reqs := server.Requests(); len(reqs) != 0 {
				t.Fatalf("unexpected HTTP requests = %v, want 0", server.RequestPaths())
			}
		})
	}
}

func TestServiceBeginLogin_AnonymousProbeDiscovery(t *testing.T) {
	t.Parallel()

	t.Run("probes endpoint anonymously once for header-only PRM and challenge scopes", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "probe-login-client"}
		script := newOAuthScript().
			handleJSON("/custom-prm", flowTestProtectedResource("{{base}}/mcp", []string{"prm:fallback"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			})).
			handleJSON("/token", flowTestTokenSuccess("probe-login-access", "probe-login-refresh", "files:read files:write"))
		server := startTLSOAuthTestServer(t, script)
		script.handle("/mcp", oauthScriptResponse{
			Status: http.StatusUnauthorized,
			Headers: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + server.URL + `/custom-prm", scope="files:read files:write"`,
			},
		})
		endpoint := server.URL + "/mcp"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, _ := newFlowTestService(t, server, resolver)

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin header-only PRM: %v", err)
		}
		if login.Issuer != server.URL || login.Resource != endpoint {
			t.Fatalf("login = %+v, want issuer %q resource %q", login, server.URL, endpoint)
		}
		wantScopes := []string{"files:read", "files:write"}
		if !slices.Equal(login.Scopes, wantScopes) {
			t.Fatalf("login Scopes = %v, want %v", login.Scopes, wantScopes)
		}
		mcpReqs := flowTestRequestsAt(server, "/mcp")
		if len(mcpReqs) != 1 {
			t.Fatalf("/mcp probe count = %d, want 1", len(mcpReqs))
		}
		if mcpReqs[0].Method != http.MethodPost {
			t.Fatalf("/mcp probe method = %q, want POST", mcpReqs[0].Method)
		}
		if auth := mcpReqs[0].Header.Get("Authorization"); auth != "" {
			t.Fatalf("/mcp probe sent Authorization = %q, want empty", auth)
		}
		var rpcBody struct {
			JSONRPC string `json:"jsonrpc"`
			Method  string `json:"method"`
		}
		if err := json.Unmarshal(mcpReqs[0].Body, &rpcBody); err != nil {
			t.Fatalf("decode /mcp probe body: %v", err)
		}
		if rpcBody.JSONRPC != "2.0" || rpcBody.Method != "initialize" {
			t.Fatalf("/mcp probe body = %+v, want JSON-RPC 2.0 initialize", rpcBody)
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted probed challenge", challenge, found, err)
		}
		if challenge.ResourceMetadataURL != server.URL+"/custom-prm" || !slices.Equal(challenge.Scopes, wantScopes) {
			t.Fatalf("persisted challenge = %+v, want resource_metadata and scopes", challenge)
		}

		flow := flowTestFlow(t, svc, login.FlowID)
		complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			Name:        flowTestName,
			FlowID:      login.FlowID,
			RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, "probe-code", flow.state, server.URL),
		})
		if err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		if complete != (CompleteResponse{Name: flowTestName}) {
			t.Fatalf("complete response = %+v", complete)
		}
	})

	t.Run("falls back to well-known without credentials on non-challenge or unreachable probe", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			failProbe   bool
			mcpResponse oauthScriptResponse
		}{
			{name: "anonymous 200 non-challenge", mcpResponse: oauthScriptResponse{Status: http.StatusOK, JSON: map[string]any{"ok": true}}},
			{name: "plain 403 non-challenge", mcpResponse: oauthScriptResponse{Status: http.StatusForbidden}},
			{name: "unreachable endpoint probe", failProbe: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				cfg := Config{ClientID: "fallback-client"}
				script := newOAuthScript().
					handleJSON("/.well-known/oauth-protected-resource", flowTestProtectedResource("{{base}}", []string{"wk:read"}, "{{base}}")).
					handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
						meta["authorization_response_iss_parameter_supported"] = true
					}))
				if !tc.failProbe {
					script.handle("/mcp", tc.mcpResponse)
				}
				server := startTLSOAuthTestServer(t, script)
				endpoint := server.URL + "/mcp"
				resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, endpoint, cfg), nil
				}}
				svc, _, _, _ := newFlowTestService(t, server, resolver)
				if tc.failProbe {
					baseTransport := server.Client.Transport
					svc.HTTPClient = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
						if request.URL.Path == "/mcp" {
							return nil, errors.New("simulated endpoint dial refusal")
						}
						return baseTransport.RoundTrip(request)
					})}
				}

				login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
				if err != nil {
					t.Fatalf("BeginLogin fallback: %v", err)
				}
				if login.Resource != server.URL || !slices.Equal(login.Scopes, []string{"wk:read"}) {
					t.Fatalf("login = %+v, want well-known resource %q and scope [wk:read]", login, server.URL)
				}
				for _, request := range server.Requests() {
					if auth := request.Header.Get("Authorization"); auth != "" {
						t.Fatalf("request %s %s sent Authorization = %q, want empty", request.Method, request.Path, auth)
					}
				}
			})
		}
	})

	t.Run("live challenge skips anonymous endpoint probe", func(t *testing.T) {
		t.Parallel()
		cfg := Config{ClientID: "live-client"}
		script := newOAuthScript().
			handle("/mcp", oauthScriptResponse{Status: http.StatusUnauthorized}).
			handleJSON("/custom-prm", flowTestProtectedResource("{{base}}/mcp", []string{"live:read"}, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata("{{base}}", func(meta map[string]any) {
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		server := startTLSOAuthTestServer(t, script)
		endpoint := server.URL + "/mcp"
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc, store, _, clock := newFlowTestService(t, server, resolver)
		fingerprint := EndpointFingerprint(endpoint, &cfg)
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, fingerprint, server.URL+"/custom-prm", []string{"live:read"}, nil, clock.Now()))

		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: flowTestName, CWD: "/workspace"})
		if err != nil {
			t.Fatalf("BeginLogin with live challenge: %v", err)
		}
		if login.Issuer != server.URL {
			t.Fatalf("login issuer = %q, want %q", login.Issuer, server.URL)
		}
		if mcpReqs := flowTestRequestsAt(server, "/mcp"); len(mcpReqs) != 0 {
			t.Fatalf("/mcp received %d probe requests despite live challenge, want 0", len(mcpReqs))
		}
	})
}

package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func requireAuthErrorKind(t *testing.T, err error, want AuthErrorKind) *AuthError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s error, got nil", want)
	}
	var authErr *AuthError
	if !errors.As(err, &authErr) {
		t.Fatalf("error %v is not *AuthError", err)
	}
	if authErr.Kind != want {
		t.Fatalf("AuthError kind = %q, want %q (error: %v)", authErr.Kind, want, err)
	}
	return authErr
}

func assertNoAuthorizationSent(t *testing.T, server *oauthTestServer) {
	t.Helper()
	for _, request := range server.Requests() {
		if got := request.Header.Get("Authorization"); got != "" {
			t.Fatalf("%s %s sent Authorization header", request.Method, request.Path)
		}
	}
}

func TestDiscoverProtectedResource_ChallengeAndWellKnownOrder(t *testing.T) {
	t.Parallel()

	t.Run("challenge resource_metadata wins over well-known", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/custom-prm", map[string]any{
				"resource":              "{{base}}/mcp",
				"authorization_servers": []string{"{{base}}/as-challenge"},
				"scopes_supported":      []string{"challenge:scope"},
			}).
			handleJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{
				"resource":              "{{base}}/mcp",
				"authorization_servers": []string{"{{base}}/as-well-known"},
				"scopes_supported":      []string{"well-known-path:scope"},
			}).
			handleJSON("/.well-known/oauth-protected-resource", map[string]any{
				"resource":              "{{base}}",
				"authorization_servers": []string{"{{base}}/as-well-known-root"},
				"scopes_supported":      []string{"well-known-root:scope"},
			}))

		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/custom-prm",
			"scope":             "challenge:scope",
		}}
		got, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", challenge)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		want := ProtectedResource{
			Resource:             server.URL + "/mcp",
			AuthorizationServers: []string{server.URL + "/as-challenge"},
			ScopesSupported:      []string{"challenge:scope"},
			SourceURL:            server.URL + "/custom-prm",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ProtectedResource = %+v, want %+v", got, want)
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/custom-prm"}) {
			t.Fatalf("request paths = %v, want only challenge metadata URL", paths)
		}
		assertNoAuthorizationSent(t, server)
	})

	t.Run("absent resource_metadata prefers path-rooted well-known", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{
				"resource":              "{{base}}/mcp",
				"authorization_servers": []string{"{{base}}/as-path"},
				"scopes_supported":      []string{"path:scope"},
			}).
			handleJSON("/.well-known/oauth-protected-resource", map[string]any{
				"resource":              "{{base}}",
				"authorization_servers": []string{"{{base}}/as-root"},
			}))

		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}}
		got, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", challenge)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		if got.SourceURL != server.URL+"/.well-known/oauth-protected-resource/mcp" {
			t.Fatalf("SourceURL = %q, want path-rooted well-known URL", got.SourceURL)
		}
		if !slices.Equal(got.AuthorizationServers, []string{server.URL + "/as-path"}) {
			t.Fatalf("AuthorizationServers = %v, want path-rooted metadata", got.AuthorizationServers)
		}
		wantPaths := []string{"/.well-known/oauth-protected-resource/mcp"}
		if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
	})

	t.Run("absent resource_metadata falls back to root well-known", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource", map[string]any{
				"resource":              "{{base}}",
				"authorization_servers": []string{"{{base}}/as-root"},
				"scopes_supported":      []string{"root:scope"},
			}))

		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}}
		got, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", challenge)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		want := ProtectedResource{
			Resource:             server.URL,
			AuthorizationServers: []string{server.URL + "/as-root"},
			ScopesSupported:      []string{"root:scope"},
			SourceURL:            server.URL + "/.well-known/oauth-protected-resource",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ProtectedResource = %+v, want %+v", got, want)
		}
		wantPaths := []string{
			"/.well-known/oauth-protected-resource/mcp",
			"/.well-known/oauth-protected-resource",
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
	})

	t.Run("nil challenge uses well-known fallback without credentials", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, nil)

		_, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", nil)
		requireAuthErrorKind(t, err, ErrKindTransient)
		wantPaths := []string{
			"/.well-known/oauth-protected-resource/mcp",
			"/.well-known/oauth-protected-resource",
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
		for _, request := range server.Requests() {
			if request.Method != http.MethodGet {
				t.Fatalf("metadata request method = %q, want GET", request.Method)
			}
		}
		assertNoAuthorizationSent(t, server)
	})

	t.Run("root well-known rejects endpoint resource", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource", map[string]any{
				"resource":              "{{base}}/mcp",
				"authorization_servers": []string{"{{base}}/as"},
			}))
		_, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", nil)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("path-rooted well-known retains endpoint query", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{
				"resource":              "{{base}}/mcp?mode=1",
				"authorization_servers": []string{"{{base}}/as"},
			}))
		endpoint := server.URL + "/mcp?mode=1"
		got, err := DiscoverProtectedResource(context.Background(), server.Client, endpoint, nil)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		wantSource := server.URL + "/.well-known/oauth-protected-resource/mcp?mode=1"
		if got.SourceURL != wantSource {
			t.Fatalf("SourceURL = %q, want %q", got.SourceURL, wantSource)
		}
		if got.Resource != endpoint {
			t.Fatalf("Resource = %q, want %q", got.Resource, endpoint)
		}
		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("requests = %d, want 1", len(requests))
		}
		if requests[0].Path != "/.well-known/oauth-protected-resource/mcp" || requests[0].RawQuery != "mode=1" {
			t.Fatalf("metadata request = %s?%s, want path-rooted well-known with query", requests[0].Path, requests[0].RawQuery)
		}
	})

	t.Run("empty path endpoint query uses endpoint-rooted well-known before root", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource", map[string]any{
				"resource":              "{{base}}?mode=1",
				"authorization_servers": []string{"{{base}}/as"},
			}))
		endpoint := server.URL + "?mode=1"
		got, err := DiscoverProtectedResource(context.Background(), server.Client, endpoint, nil)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		wantSource := server.URL + "/.well-known/oauth-protected-resource?mode=1"
		if got.SourceURL != wantSource {
			t.Fatalf("SourceURL = %q, want %q", got.SourceURL, wantSource)
		}
		if got.Resource != endpoint {
			t.Fatalf("Resource = %q, want %q", got.Resource, endpoint)
		}
		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("requests = %d, want 1", len(requests))
		}
		if requests[0].RawQuery != "mode=1" {
			t.Fatalf("metadata request query = %q, want mode=1", requests[0].RawQuery)
		}
	})

	t.Run("anonymous handshake does not preflight metadata", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/mcp", map[string]any{"ok": true}))

		request, err := http.NewRequestWithContext(
			context.Background(),
			http.MethodPost,
			server.URL+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`),
		)
		if err != nil {
			t.Fatalf("new anonymous handshake request: %v", err)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := server.Client.Do(request)
		if err != nil {
			t.Fatalf("anonymous handshake: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			_ = response.Body.Close()
			t.Fatalf("anonymous handshake status = %d, want 200", response.StatusCode)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("close anonymous handshake response: %v", err)
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/mcp"}) {
			t.Fatalf("anonymous handshake preflighted metadata: %v", paths)
		}
		assertNoAuthorizationSent(t, server)

		_, err = DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", nil)
		requireAuthErrorKind(t, err, ErrKindTransient)
		wantPaths := []string{
			"/mcp",
			"/.well-known/oauth-protected-resource/mcp",
			"/.well-known/oauth-protected-resource",
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths after discovery = %v, want %v", paths, wantPaths)
		}
	})
}

func TestDiscoverProtectedResource_ExactResourceValidation(t *testing.T) {
	t.Parallel()

	t.Run("exact resource comparison", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			endpoint string
			resource string
			wantErr  bool
		}{
			{name: "exact endpoint match", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test/mcp"},
			{name: "exact origin root match", endpoint: "https://mcp.example.test", resource: "https://mcp.example.test"},
			{name: "exact query match", endpoint: "https://mcp.example.test/mcp?mode=1", resource: "https://mcp.example.test/mcp?mode=1"},
			{name: "wrong scheme", endpoint: "https://mcp.example.test/mcp", resource: "http://mcp.example.test/mcp", wantErr: true},
			{name: "wrong port", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test:8443/mcp", wantErr: true},
			{name: "default port only in response", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test:443/mcp", wantErr: true},
			{name: "wrong host", endpoint: "https://mcp.example.test/mcp", resource: "https://other.example.test/mcp", wantErr: true},
			{name: "host case only in response", endpoint: "https://mcp.example.test/mcp", resource: "https://MCP.example.test/mcp", wantErr: true},
			{name: "wrong path", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test/other", wantErr: true},
			{name: "trailing slash only in response", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test/mcp/", wantErr: true},
			{name: "empty path does not match root slash", endpoint: "https://mcp.example.test", resource: "https://mcp.example.test/", wantErr: true},
			{name: "ancestor prefix rejected", endpoint: "https://mcp.example.test/mcp/calendar", resource: "https://mcp.example.test/mcp", wantErr: true},
			{name: "descendant path rejected", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test/mcp/calendar", wantErr: true},
			{name: "query omitted in response", endpoint: "https://mcp.example.test/mcp?mode=1", resource: "https://mcp.example.test/mcp", wantErr: true},
			{name: "percent decoding not applied", endpoint: "https://mcp.example.test/mcp", resource: "https://mcp.example.test/%6dcp", wantErr: true},
		}
		script := newOAuthScript()
		for i, tc := range cases {
			script.handleJSON(fmt.Sprintf("/prm/%d", i), map[string]any{
				"resource":              tc.resource,
				"authorization_servers": []string{"https://secret-marker.example.test"},
				"scopes_supported":      []string{"secret-marker"},
			})
		}
		server := startTLSOAuthTestServer(t, script)
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				metadataURL := server.URL + fmt.Sprintf("/prm/%d", i)
				challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": metadataURL,
				}}
				got, err := DiscoverProtectedResource(context.Background(), server.Client, tc.endpoint, challenge)
				if tc.wantErr {
					requireAuthErrorKind(t, err, ErrKindConfiguration)
					if strings.Contains(err.Error(), "secret-marker") {
						t.Fatalf("error leaked upstream metadata: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("DiscoverProtectedResource: %v", err)
				}
				if got.Resource != tc.resource {
					t.Fatalf("Resource = %q, want %q", got.Resource, tc.resource)
				}
				if got.SourceURL != metadataURL {
					t.Fatalf("SourceURL = %q, want %q", got.SourceURL, metadataURL)
				}
			})
		}
	})

	t.Run("resource JSON unescaping precedes exact comparison", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/escaped-prm", oauthScriptResponse{
				Body: `{"resource":"https://mcp.example.test/m\u0063p","authorization_servers":["https://as.example.test"]}`,
			}))

		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/escaped-prm",
		}}
		got, err := DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp", challenge)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		if got.Resource != "https://mcp.example.test/mcp" {
			t.Fatalf("Resource = %q, want decoded exact match", got.Resource)
		}
		if !slices.Equal(got.AuthorizationServers, []string{"https://as.example.test"}) {
			t.Fatalf("AuthorizationServers = %v", got.AuthorizationServers)
		}
	})

	t.Run("root challenge metadata accepts endpoint or origin-root resource", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			resource string
			want     string
			wantErr  bool
		}{
			{name: "endpoint resource", resource: "{{base}}/mcp", want: "{{base}}/mcp"},
			{name: "origin-root resource", resource: "{{base}}", want: "{{base}}"},
			{name: "other resource rejected", resource: "{{base}}/other", wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/.well-known/oauth-protected-resource", map[string]any{
						"resource":              tc.resource,
						"authorization_servers": []string{"{{base}}/as"},
					}))
				rootWellKnownURL := server.URL + "/.well-known/oauth-protected-resource"
				challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": rootWellKnownURL,
				}}
				got, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", challenge)
				if tc.wantErr {
					requireAuthErrorKind(t, err, ErrKindConfiguration)
					return
				}
				if err != nil {
					t.Fatalf("DiscoverProtectedResource: %v", err)
				}
				wantResource := strings.ReplaceAll(tc.want, "{{base}}", server.URL)
				if got.Resource != wantResource {
					t.Fatalf("Resource = %q, want %q", got.Resource, wantResource)
				}
				if got.SourceURL != rootWellKnownURL {
					t.Fatalf("SourceURL = %q, want %q", got.SourceURL, rootWellKnownURL)
				}
				if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/.well-known/oauth-protected-resource"}) {
					t.Fatalf("request paths = %v, want only root well-known URL", paths)
				}
			})
		}
	})

	t.Run("non-exact root well-known challenge URL only accepts endpoint resource", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/", map[string]any{
				"resource":              "{{base}}",
				"authorization_servers": []string{"{{base}}/as"},
			}))
		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/.well-known/oauth-protected-resource/",
		}}
		_, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", challenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("rejects non-loopback HTTP metadata and endpoints", func(t *testing.T) {
		t.Parallel()
		client := &http.Client{Timeout: 2 * time.Second}
		cases := []struct {
			name         string
			endpoint     string
			metadataURL  string
			useChallenge bool
		}{
			{
				name:         "non-loopback HTTP resource metadata",
				endpoint:     "https://mcp.example.test/mcp",
				metadataURL:  "http://169.254.169.254/latest/meta-data",
				useChallenge: true,
			},
			{
				name:         "non-loopback HTTP public metadata host",
				endpoint:     "https://mcp.example.test/mcp",
				metadataURL:  "http://metadata.example.test/.well-known/oauth-protected-resource",
				useChallenge: true,
			},
			{
				name:         "HTTP resource metadata on HTTPS endpoint",
				endpoint:     "https://mcp.example.test/mcp",
				metadataURL:  "http://127.0.0.1:18080/.well-known/oauth-protected-resource",
				useChallenge: true,
			},
			{
				name:         "non-loopback HTTP MCP endpoint with well-known",
				endpoint:     "http://mcp.example.test/mcp",
				useChallenge: false,
			},
			{
				name:         "non-loopback HTTP MCP endpoint with challenge",
				endpoint:     "http://mcp.example.test/mcp",
				metadataURL:  "https://mcp.example.test/.well-known/oauth-protected-resource",
				useChallenge: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var challenge *Challenge
				if tc.useChallenge {
					challenge = &Challenge{Scheme: "bearer", Params: map[string]string{
						"resource_metadata": tc.metadataURL,
					}}
				}
				_, err := DiscoverProtectedResource(context.Background(), client, tc.endpoint, challenge)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})

	t.Run("accepts loopback HTTP endpoint with same-origin loopback PRM", func(t *testing.T) {
		t.Parallel()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		baseURL := "http://" + listener.Addr().String()
		metadata := func() map[string]any {
			return map[string]any{
				"resource":              baseURL + "/mcp",
				"authorization_servers": []string{baseURL + "/as"},
				"scopes_supported":      []string{"files:read"},
			}
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(metadata())
		})
		mux.HandleFunc("/custom-prm", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(metadata())
		})
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: mux}}
		server.Start()
		t.Cleanup(server.Close)

		got, err := DiscoverProtectedResource(context.Background(), server.Client(), baseURL+"/mcp", nil)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource well-known: %v", err)
		}
		if got.Resource != baseURL+"/mcp" {
			t.Fatalf("Resource = %q, want %q", got.Resource, baseURL+"/mcp")
		}
		if got.SourceURL != baseURL+"/.well-known/oauth-protected-resource/mcp" {
			t.Fatalf("SourceURL = %q", got.SourceURL)
		}
		if !slices.Equal(got.AuthorizationServers, []string{baseURL + "/as"}) {
			t.Fatalf("AuthorizationServers = %v", got.AuthorizationServers)
		}
		if !slices.Equal(got.ScopesSupported, []string{"files:read"}) {
			t.Fatalf("ScopesSupported = %v", got.ScopesSupported)
		}

		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": baseURL + "/custom-prm",
		}}
		got, err = DiscoverProtectedResource(context.Background(), server.Client(), baseURL+"/mcp", challenge)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource challenge metadata: %v", err)
		}
		if got.SourceURL != baseURL+"/custom-prm" {
			t.Fatalf("SourceURL = %q, want %q", got.SourceURL, baseURL+"/custom-prm")
		}

		otherListener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen other: %v", err)
		}
		otherBaseURL := "http://" + otherListener.Addr().String()
		other := &httptest.Server{
			Listener: otherListener,
			Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			})},
		}
		other.Start()
		t.Cleanup(other.Close)

		crossOriginChallenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": otherBaseURL + "/.well-known/oauth-protected-resource/mcp",
		}}
		_, err = DiscoverProtectedResource(context.Background(), server.Client(), baseURL+"/mcp", crossOriginChallenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})
}

func TestDiscoverMetadata_BoundsScopesSupported(t *testing.T) {
	t.Parallel()
	overlong := strings.Repeat("s", maxChallengeScopeLength+1)
	rawScopes := make([]string, 0, maxChallengeScopes+12)
	rawScopes = append(rawScopes, overlong, `bad"scope`, "bad scope")
	for i := range maxChallengeScopes + 8 {
		rawScopes = append(rawScopes, "scope:"+strings.Repeat("a", 2)+string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
	}

	t.Run("PRM scopes_supported is capped and sanitized", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{
				"resource":              "{{base}}/mcp",
				"authorization_servers": []string{"{{base}}"},
				"scopes_supported":      rawScopes,
			}))
		prm, err := DiscoverProtectedResource(context.Background(), server.Client, server.URL+"/mcp", nil)
		if err != nil {
			t.Fatalf("DiscoverProtectedResource: %v", err)
		}
		if len(prm.ScopesSupported) != maxChallengeScopes {
			t.Fatalf("len(ScopesSupported) = %d, want %d", len(prm.ScopesSupported), maxChallengeScopes)
		}
		for _, sc := range prm.ScopesSupported {
			if len(sc) > maxChallengeScopeLength || !isValidScopeToken(sc) {
				t.Fatalf("invalid or overlong PRM scope survived: %q", sc)
			}
		}
	})

	t.Run("AS metadata scopes_supported is capped and sanitized", func(t *testing.T) {
		t.Parallel()
		metaBody := oauthAuthServerMetadata("{{base}}")
		metaBody["scopes_supported"] = rawScopes
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-authorization-server", metaBody))
		meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
		if err != nil {
			t.Fatalf("DiscoverAuthServer: %v", err)
		}
		if len(meta.ScopesSupported) != maxChallengeScopes {
			t.Fatalf("len(meta.ScopesSupported) = %d, want %d", len(meta.ScopesSupported), maxChallengeScopes)
		}
		for _, sc := range meta.ScopesSupported {
			if len(sc) > maxChallengeScopeLength || !isValidScopeToken(sc) {
				t.Fatalf("invalid or overlong AS scope survived: %q", sc)
			}
		}
	})
}

func TestDiscoverAuthServer_MetadataValidation(t *testing.T) {
	t.Parallel()

	t.Run("path issuer discovery order", func(t *testing.T) {
		t.Parallel()
		const (
			firstPath  = "/.well-known/oauth-authorization-server/tenant"
			secondPath = "/.well-known/openid-configuration/tenant"
			thirdPath  = "/tenant/.well-known/openid-configuration"
		)
		metadata := func(scope string) map[string]any {
			body := oauthAuthServerMetadata("{{base}}/tenant")
			body["scopes_supported"] = []string{scope}
			return body
		}
		cases := []struct {
			name      string
			script    *oauthScript
			wantPath  string
			wantPaths []string
			wantScope string
		}{
			{
				name: "RFC 8414 path insertion preferred",
				script: newOAuthScript().
					handleJSON(firstPath, metadata("first")).
					handleJSON(secondPath, metadata("second")).
					handleJSON(thirdPath, metadata("third")),
				wantPath:  firstPath,
				wantPaths: []string{firstPath},
				wantScope: "first",
			},
			{
				name: "falls back to OIDC path insertion",
				script: newOAuthScript().
					handleJSON(secondPath, metadata("second")).
					handleJSON(thirdPath, metadata("third")),
				wantPath:  secondPath,
				wantPaths: []string{firstPath, secondPath},
				wantScope: "second",
			},
			{
				name:      "falls back to OIDC path appending",
				script:    newOAuthScript().handleJSON(thirdPath, metadata("third")),
				wantPath:  thirdPath,
				wantPaths: []string{firstPath, secondPath, thirdPath},
				wantScope: "third",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, tc.script)
				meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL+"/tenant")
				if err != nil {
					t.Fatalf("DiscoverAuthServer: %v", err)
				}
				if meta.Issuer != server.URL+"/tenant" {
					t.Fatalf("Issuer = %q, want %q", meta.Issuer, server.URL+"/tenant")
				}
				if meta.AuthorizationEndpoint != server.URL+"/authorize" {
					t.Fatalf("AuthorizationEndpoint = %q", meta.AuthorizationEndpoint)
				}
				if meta.TokenEndpoint != server.URL+"/token" {
					t.Fatalf("TokenEndpoint = %q", meta.TokenEndpoint)
				}
				if !slices.Equal(meta.ScopesSupported, []string{tc.wantScope}) {
					t.Fatalf("ScopesSupported = %v, want [%s]", meta.ScopesSupported, tc.wantScope)
				}
				if paths := server.RequestPaths(); !slices.Equal(paths, tc.wantPaths) {
					t.Fatalf("request paths = %v, want %v", paths, tc.wantPaths)
				}
				assertNoAuthorizationSent(t, server)
			})
		}
	})

	t.Run("root issuer discovery order", func(t *testing.T) {
		t.Parallel()
		const (
			firstPath  = "/.well-known/oauth-authorization-server"
			secondPath = "/.well-known/openid-configuration"
		)
		metadata := func(scope string) map[string]any {
			body := oauthAuthServerMetadata("{{base}}")
			body["scopes_supported"] = []string{scope}
			return body
		}
		cases := []struct {
			name      string
			script    *oauthScript
			wantPaths []string
			wantScope string
		}{
			{
				name:      "RFC 8414 root preferred",
				script:    newOAuthScript().handleJSON(firstPath, metadata("first")).handleJSON(secondPath, metadata("second")),
				wantPaths: []string{firstPath},
				wantScope: "first",
			},
			{
				name:      "falls back to OIDC root",
				script:    newOAuthScript().handleJSON(secondPath, metadata("second")),
				wantPaths: []string{firstPath, secondPath},
				wantScope: "second",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, tc.script)
				meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
				if err != nil {
					t.Fatalf("DiscoverAuthServer: %v", err)
				}
				if meta.Issuer != server.URL {
					t.Fatalf("Issuer = %q, want %q", meta.Issuer, server.URL)
				}
				if !slices.Equal(meta.ScopesSupported, []string{tc.wantScope}) {
					t.Fatalf("ScopesSupported = %v, want [%s]", meta.ScopesSupported, tc.wantScope)
				}
				if paths := server.RequestPaths(); !slices.Equal(paths, tc.wantPaths) {
					t.Fatalf("request paths = %v, want %v", paths, tc.wantPaths)
				}
			})
		}
	})

	t.Run("trailing-slash root issuer preserves exact issuer and fetches root well-known", func(t *testing.T) {
		t.Parallel()
		const (
			rfcRoot  = "/.well-known/oauth-authorization-server"
			oidcRoot = "/.well-known/openid-configuration"
		)

		t.Run("RFC 8414 root well-known", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handleJSON(rfcRoot, oauthAuthServerMetadata("{{base}}/")))
			meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL+"/")
			if err != nil {
				t.Fatalf("DiscoverAuthServer: %v", err)
			}
			if meta.Issuer != server.URL+"/" {
				t.Fatalf("Issuer = %q, want exact trailing-slash issuer %q", meta.Issuer, server.URL+"/")
			}
			if paths := server.RequestPaths(); !slices.Equal(paths, []string{rfcRoot}) {
				t.Fatalf("request paths = %v, want %v", paths, []string{rfcRoot})
			}
		})

		t.Run("OIDC root well-known fallback", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handleJSON(oidcRoot, oauthAuthServerMetadata("{{base}}/")))
			meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL+"/")
			if err != nil {
				t.Fatalf("DiscoverAuthServer: %v", err)
			}
			if meta.Issuer != server.URL+"/" {
				t.Fatalf("Issuer = %q, want exact trailing-slash issuer %q", meta.Issuer, server.URL+"/")
			}
			wantPaths := []string{rfcRoot, oidcRoot}
			if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
				t.Fatalf("request paths = %v, want %v", paths, wantPaths)
			}
		})

		t.Run("metadata without trailing slash rejected for trailing-slash issuer", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handleJSON(rfcRoot, oauthAuthServerMetadata("{{base}}")))
			_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL+"/")
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		})
	})

	t.Run("non-root trailing slash stripped only from discovery URLs", func(t *testing.T) {
		t.Parallel()
		const (
			firstPath  = "/.well-known/oauth-authorization-server/tenant"
			secondPath = "/.well-known/openid-configuration/tenant"
			thirdPath  = "/tenant/.well-known/openid-configuration"
		)
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON(thirdPath, oauthAuthServerMetadata("{{base}}/tenant/")))
		meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL+"/tenant/")
		if err != nil {
			t.Fatalf("DiscoverAuthServer: %v", err)
		}
		if meta.Issuer != server.URL+"/tenant/" {
			t.Fatalf("Issuer = %q, want exact trailing-slash issuer %q", meta.Issuer, server.URL+"/tenant/")
		}
		wantPaths := []string{firstPath, secondPath, thirdPath}
		if paths := server.RequestPaths(); !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
	})

	t.Run("exact issuer match rejects mismatches", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name           string
			issuerPath     string
			metadataIssuer string
			omitIssuer     bool
		}{
			{name: "different host", metadataIssuer: "https://other.example.test"},
			{name: "different scheme", metadataIssuer: "http://as.example.test"},
			{name: "missing issuer", omitIssuer: true},
			{name: "different root path", metadataIssuer: "{{base}}/other"},
			{name: "root trailing slash mismatch", metadataIssuer: "{{base}}/"},
			{name: "root trailing slash missing in metadata", issuerPath: "/", metadataIssuer: "{{base}}"},
			{name: "non-root trailing slash", issuerPath: "/tenant", metadataIssuer: "{{base}}/tenant/"},
			{name: "non-root trailing slash missing in metadata", issuerPath: "/tenant/", metadataIssuer: "{{base}}/tenant"},
			{name: "different tenant path", issuerPath: "/tenant", metadataIssuer: "{{base}}/other"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				body := oauthAuthServerMetadata(tc.metadataIssuer)
				if tc.omitIssuer {
					delete(body, "issuer")
				}
				body["scopes_supported"] = []string{"secret-marker"}
				path := "/.well-known/oauth-authorization-server"
				if trimmed := strings.TrimRight(tc.issuerPath, "/"); trimmed != "" {
					path += trimmed
				}
				server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON(path, body))
				_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL+tc.issuerPath)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if strings.Contains(err.Error(), "secret-marker") {
					t.Fatalf("error leaked metadata: %v", err)
				}
			})
		}
	})

	t.Run("HTTPS required for all authorization server endpoints", func(t *testing.T) {
		t.Parallel()
		fields := []string{
			"authorization_endpoint",
			"token_endpoint",
			"registration_endpoint",
			"revocation_endpoint",
			"introspection_endpoint",
			"jwks_uri",
		}
		for _, field := range fields {
			t.Run(field, func(t *testing.T) {
				t.Parallel()
				body := oauthAuthServerMetadata("{{base}}")
				body[field] = "http://127.0.0.1:1234/endpoint"
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/.well-known/oauth-authorization-server", body))
				_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})

	t.Run("required endpoints and HTTPS issuer validated", func(t *testing.T) {
		t.Parallel()
		for _, field := range []string{"authorization_endpoint", "token_endpoint"} {
			t.Run("missing "+field, func(t *testing.T) {
				t.Parallel()
				body := oauthAuthServerMetadata("{{base}}")
				delete(body, field)
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/.well-known/oauth-authorization-server", body))
				_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
		invalidIssuers := []string{
			"http://127.0.0.1:1234",
			"https://as.example.test?tenant=1",
			"https://as.example.test#fragment",
			"https://user@as.example.test",
			"https://",
			"",
		}
		client := &http.Client{Timeout: 2 * time.Second}
		for _, issuer := range invalidIssuers {
			t.Run("invalid issuer "+issuer, func(t *testing.T) {
				t.Parallel()
				_, err := DiscoverAuthServer(context.Background(), client, issuer)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})

	t.Run("PKCE requires S256", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			omit    bool
			methods []string
			wantOK  bool
		}{
			{name: "S256 accepted", methods: []string{"S256"}, wantOK: true},
			{name: "S256 among methods accepted", methods: []string{"plain", "S256"}, wantOK: true},
			{name: "absent rejected", omit: true},
			{name: "empty list rejected", methods: []string{}},
			{name: "plain only rejected", methods: []string{"plain"}},
			{name: "lowercase s256 rejected", methods: []string{"s256"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				body := oauthAuthServerMetadata("{{base}}")
				if tc.omit {
					delete(body, "code_challenge_methods_supported")
				} else {
					body["code_challenge_methods_supported"] = tc.methods
				}
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/.well-known/oauth-authorization-server", body))
				meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
				if !tc.wantOK {
					requireAuthErrorKind(t, err, ErrKindConfiguration)
					return
				}
				if err != nil {
					t.Fatalf("DiscoverAuthServer: %v", err)
				}
				if !slices.Equal(meta.CodeChallengeMethodsSupported, tc.methods) {
					t.Fatalf("CodeChallengeMethodsSupported = %v, want %v", meta.CodeChallengeMethodsSupported, tc.methods)
				}
			})
		}
	})

	t.Run("parses supported metadata fields", func(t *testing.T) {
		t.Parallel()
		body := oauthAuthServerMetadata("{{base}}")
		body["registration_endpoint"] = "{{base}}/register"
		body["revocation_endpoint"] = "{{base}}/revoke"
		body["introspection_endpoint"] = "{{base}}/introspect"
		body["jwks_uri"] = "{{base}}/jwks"
		body["authorization_response_iss_parameter_supported"] = true
		body["token_endpoint_auth_methods_supported"] = []string{"none", "client_secret_post"}
		body["revocation_endpoint_auth_methods_supported"] = []string{"client_secret_basic", "client_secret_post"}
		body["client_id_metadata_document_supported"] = true
		body["scopes_supported"] = []string{"files:read", "files:write"}
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/.well-known/oauth-authorization-server", body))

		meta, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
		if err != nil {
			t.Fatalf("DiscoverAuthServer: %v", err)
		}
		want := AuthServerMeta{
			Issuer:                        server.URL,
			AuthorizationEndpoint:         server.URL + "/authorize",
			TokenEndpoint:                 server.URL + "/token",
			RegistrationEndpoint:          server.URL + "/register",
			RevocationEndpoint:            server.URL + "/revoke",
			CodeChallengeMethodsSupported: []string{"S256"},
			AuthorizationResponseISSParameterSupported: true,
			TokenEndpointAuthMethodsSupported:          []string{"none", "client_secret_post"},
			RevocationEndpointAuthMethodsSupported:     []string{"client_secret_basic", "client_secret_post"},
			ClientIDMetadataDocumentSupported:          true,
			ScopesSupported:                            []string{"files:read", "files:write"},
		}
		if !reflect.DeepEqual(meta, want) {
			t.Fatalf("AuthServerMeta = %+v, want %+v", meta, want)
		}
	})

	t.Run("failures are typed and sanitized", func(t *testing.T) {
		t.Parallel()
		const marker = "upstream-secret-marker"

		t.Run("authorization server metadata HTTP error is transient", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handle("/.well-known/oauth-authorization-server", oauthScriptResponse{Status: http.StatusInternalServerError, Body: marker}).
				handle("/.well-known/openid-configuration", oauthScriptResponse{Status: http.StatusNotFound, Body: marker}))
			_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
			authErr := requireAuthErrorKind(t, err, ErrKindTransient)
			if authErr.Issuer != server.URL {
				t.Fatalf("AuthError.Issuer = %q, want %q", authErr.Issuer, server.URL)
			}
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error leaked upstream body: %v", err)
			}
		})

		t.Run("authorization server malformed metadata is configuration error", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handle("/.well-known/oauth-authorization-server", oauthScriptResponse{Body: marker + "-not-json"}))
			_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error leaked upstream body: %v", err)
			}
		})

		t.Run("authorization server network failure is transient", func(t *testing.T) {
			t.Parallel()
			address := closedLoopbackAddress(t)
			client := &http.Client{Timeout: 2 * time.Second}
			_, err := DiscoverAuthServer(context.Background(), client, "https://"+address)
			requireAuthErrorKind(t, err, ErrKindTransient)
		})

		t.Run("protected resource HTTP error is transient", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handle("/prm", oauthScriptResponse{Status: http.StatusBadGateway, Body: marker}))
			challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": server.URL + "/prm",
			}}
			_, err := DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp", challenge)
			requireAuthErrorKind(t, err, ErrKindTransient)
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error leaked upstream body: %v", err)
			}
		})

		t.Run("protected resource malformed metadata is configuration error", func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().
				handle("/prm", oauthScriptResponse{Body: `{"resource":"` + marker}))
			challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": server.URL + "/prm",
			}}
			_, err := DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp", challenge)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if strings.Contains(err.Error(), marker) {
				t.Fatalf("error leaked upstream body: %v", err)
			}
		})

		t.Run("protected resource network failure is transient", func(t *testing.T) {
			t.Parallel()
			address := closedLoopbackAddress(t)
			client := &http.Client{Timeout: 2 * time.Second}
			challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://" + address + "/prm",
			}}
			_, err := DiscoverProtectedResource(context.Background(), client, "https://mcp.example.test/mcp", challenge)
			requireAuthErrorKind(t, err, ErrKindTransient)
		})
	})
}

func closedLoopbackAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return address
}

func TestAuthorizationRedirect_IssuerMixUp(t *testing.T) {
	t.Parallel()
	const (
		expectedRedirect = "http://127.0.0.1:18901/mcp-oauth/callback"
		expectedIssuer   = "https://as.example.test"
	)

	t.Run("parses authorization code redirect", func(t *testing.T) {
		t.Parallel()
		raw := expectedRedirect + "?code=" + url.QueryEscape("code-123") +
			"&state=state-456&iss=" + url.QueryEscape(expectedIssuer)
		got, err := ParseAuthorizationRedirect(raw, expectedRedirect)
		if err != nil {
			t.Fatalf("ParseAuthorizationRedirect: %v", err)
		}
		want := AuthorizationResponse{
			Code:   "code-123",
			State:  "state-456",
			Issuer: expectedIssuer,
		}
		if got != want {
			t.Fatalf("AuthorizationResponse = %+v, want %+v", got, want)
		}
	})

	t.Run("parses authorization error redirect", func(t *testing.T) {
		t.Parallel()
		raw := expectedRedirect + "?error=access_denied&error_description=" + url.QueryEscape("user denied") +
			"&state=state-456&iss=" + url.QueryEscape(expectedIssuer)
		got, err := ParseAuthorizationRedirect(raw, expectedRedirect)
		if err != nil {
			t.Fatalf("ParseAuthorizationRedirect: %v", err)
		}
		want := AuthorizationResponse{
			State:            "state-456",
			Issuer:           expectedIssuer,
			Error:            "access_denied",
			ErrorDescription: "user denied",
		}
		if got != want {
			t.Fatalf("AuthorizationResponse = %+v, want %+v", got, want)
		}
	})

	t.Run("rejects wrong redirect URI", func(t *testing.T) {
		t.Parallel()
		const codeMarker = "secret-code-marker"
		cases := []struct {
			name     string
			expected string
			raw      string
		}{
			{name: "wrong path", expected: expectedRedirect, raw: "http://127.0.0.1:18901/other?code=" + codeMarker},
			{name: "wrong port", expected: expectedRedirect, raw: "http://127.0.0.1:18902/mcp-oauth/callback?code=" + codeMarker},
			{name: "wrong host", expected: expectedRedirect, raw: "http://localhost:18901/mcp-oauth/callback?code=" + codeMarker},
			{name: "wrong scheme", expected: expectedRedirect, raw: "https://127.0.0.1:18901/mcp-oauth/callback?code=" + codeMarker},
			{name: "trailing slash", expected: expectedRedirect, raw: "http://127.0.0.1:18901/mcp-oauth/callback/?code=" + codeMarker},
			{name: "userinfo in raw URL", expected: expectedRedirect, raw: "http://user@127.0.0.1:18901/mcp-oauth/callback?code=" + codeMarker},
			{name: "fragment in raw URL", expected: expectedRedirect, raw: "http://127.0.0.1:18901/mcp-oauth/callback?code=" + codeMarker + "#frag"},
			{name: "invalid raw URL", expected: expectedRedirect, raw: "://%zz?code=" + codeMarker},
			{name: "invalid expected redirect", expected: "http://example.test/callback", raw: "http://example.test/callback?code=" + codeMarker},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := ParseAuthorizationRedirect(tc.raw, tc.expected)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if got != (AuthorizationResponse{}) {
					t.Fatalf("AuthorizationResponse = %+v on error, want zero value", got)
				}
				if strings.Contains(err.Error(), codeMarker) {
					t.Fatalf("error leaked authorization code: %v", err)
				}
			})
		}
	})

	t.Run("rejects duplicate and empty redirect parameters", func(t *testing.T) {
		t.Parallel()
		const marker = "secret-param-marker"
		cases := []struct {
			name string
			raw  string
		}{
			{
				name: "duplicate code",
				raw:  expectedRedirect + "?code=" + marker + "&code=other&state=s&iss=" + url.QueryEscape(expectedIssuer),
			},
			{
				name: "duplicate state",
				raw:  expectedRedirect + "?code=c&state=" + marker + "&state=other&iss=" + url.QueryEscape(expectedIssuer),
			},
			{
				name: "duplicate iss",
				raw: expectedRedirect + "?code=c&state=s&iss=" + url.QueryEscape(expectedIssuer) +
					"&iss=" + url.QueryEscape("https://evil.example.test/"+marker),
			},
			{
				name: "duplicate error",
				raw:  expectedRedirect + "?error=" + marker + "&error=other",
			},
			{
				name: "duplicate error_description",
				raw:  expectedRedirect + "?error=access_denied&error_description=" + marker + "&error_description=other",
			},
			{
				name: "empty iss",
				raw:  expectedRedirect + "?code=c&state=s&iss=",
			},
			{
				name: "empty iss before valid duplicate",
				raw:  expectedRedirect + "?code=c&state=s&iss=&iss=" + url.QueryEscape(expectedIssuer),
			},
			{
				name: "empty iss without value",
				raw:  expectedRedirect + "?code=c&state=s&iss",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := ParseAuthorizationRedirect(tc.raw, expectedRedirect)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if got != (AuthorizationResponse{}) {
					t.Fatalf("AuthorizationResponse = %+v on error, want zero value", got)
				}
				if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "evil.example.test") {
					t.Fatalf("error leaked redirect query values: %v", err)
				}
			})
		}
	})

	t.Run("ValidateAuthorizationResponseIssuer", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			resp     AuthorizationResponse
			expected string
			required bool
			wantErr  bool
		}{
			{
				name:     "matching issuer required",
				resp:     AuthorizationResponse{Issuer: expectedIssuer},
				expected: expectedIssuer,
				required: true,
			},
			{
				name:     "matching issuer optional",
				resp:     AuthorizationResponse{Issuer: expectedIssuer},
				expected: expectedIssuer,
				required: false,
			},
			{
				name:     "mismatched issuer required",
				resp:     AuthorizationResponse{Issuer: "https://evil.example.test/secret-marker"},
				expected: expectedIssuer,
				required: true,
				wantErr:  true,
			},
			{
				name:     "mismatched issuer optional",
				resp:     AuthorizationResponse{Issuer: "https://evil.example.test/secret-marker"},
				expected: expectedIssuer,
				required: false,
				wantErr:  true,
			},
			{
				name:     "missing issuer required",
				resp:     AuthorizationResponse{},
				expected: expectedIssuer,
				required: true,
				wantErr:  true,
			},
			{
				name:     "missing issuer optional",
				resp:     AuthorizationResponse{},
				expected: expectedIssuer,
				required: false,
			},
			{
				name:     "root slash is not normalized for issuer comparison",
				resp:     AuthorizationResponse{Issuer: expectedIssuer + "/"},
				expected: expectedIssuer,
				required: true,
				wantErr:  true,
			},
			{
				name:     "present issuer with empty expected",
				resp:     AuthorizationResponse{Issuer: expectedIssuer},
				expected: "",
				required: false,
				wantErr:  true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				err := ValidateAuthorizationResponseIssuer(tc.resp, tc.expected, tc.required)
				if !tc.wantErr {
					if err != nil {
						t.Fatalf("ValidateAuthorizationResponseIssuer: %v", err)
					}
					return
				}
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if strings.Contains(err.Error(), "secret-marker") {
					t.Fatalf("error leaked returned issuer: %v", err)
				}
			})
		}
	})
}

func startRedirectTestServer(t *testing.T, location string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDiscoverProtectedResource_MetadataFetchGuards(t *testing.T) {
	t.Parallel()

	t.Run("HTTPS PRM redirect to HTTP is refused", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/prm", oauthScriptResponse{
				Status:  http.StatusFound,
				Headers: map[string]string{"Location": "http://127.0.0.1:1234/redirected"},
			}))
		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/prm",
		}}
		_, err := DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp", challenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("loopback HTTP PRM redirect to another loopback port is refused", func(t *testing.T) {
		t.Parallel()
		server := startRedirectTestServer(t, "http://127.0.0.1:1/redirected")
		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/prm",
		}}
		_, err := DiscoverProtectedResource(context.Background(), server.Client(), server.URL+"/mcp", challenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("loopback HTTP PRM redirect to non-loopback HTTP is refused", func(t *testing.T) {
		t.Parallel()
		server := startRedirectTestServer(t, "http://metadata.example.test/redirected")
		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/prm",
		}}
		_, err := DiscoverProtectedResource(context.Background(), server.Client(), server.URL+"/mcp", challenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("oversized PRM metadata response is refused", func(t *testing.T) {
		t.Parallel()
		body := "secret-marker" + strings.Repeat("x", maxMetadataResponseBytes)
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/prm", oauthScriptResponse{Body: body}))
		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/prm",
		}}
		_, err := DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp", challenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), "secret-marker") {
			t.Fatalf("error leaked upstream body: %v", err)
		}
	})

	t.Run("too many PRM redirects are refused", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/loop", oauthScriptResponse{
				Status:  http.StatusFound,
				Headers: map[string]string{"Location": "/loop"},
			}))
		challenge := &Challenge{Scheme: "bearer", Params: map[string]string{
			"resource_metadata": server.URL + "/loop",
		}}
		_, err := DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp", challenge)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})
}

func TestDiscoverAuthServer_MetadataFetchGuards(t *testing.T) {
	t.Parallel()

	t.Run("AS metadata redirect to HTTP is refused", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/.well-known/oauth-authorization-server", oauthScriptResponse{
				Status:  http.StatusFound,
				Headers: map[string]string{"Location": "http://127.0.0.1:1234/redirected"},
			}))
		_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})

	t.Run("oversized AS metadata response is refused", func(t *testing.T) {
		t.Parallel()
		body := "secret-marker" + strings.Repeat("x", maxMetadataResponseBytes)
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/.well-known/oauth-authorization-server", oauthScriptResponse{Body: body}))
		_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), "secret-marker") {
			t.Fatalf("error leaked upstream body: %v", err)
		}
	})

	t.Run("too many AS metadata redirects are refused", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/.well-known/oauth-authorization-server", oauthScriptResponse{
				Status:  http.StatusFound,
				Headers: map[string]string{"Location": "/.well-known/oauth-authorization-server"},
			}))
		_, err := DiscoverAuthServer(context.Background(), server.Client, server.URL)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})
}

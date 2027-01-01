package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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
		for _, tc := range []struct {
			name      string
			isAS      bool
			network   bool
			script    func() *oauthScript
			wantKind  AuthErrorKind
			checkBody bool
		}{
			{
				name: "authorization server metadata HTTP error is transient", isAS: true, wantKind: ErrKindTransient, checkBody: true,
				script: func() *oauthScript {
					return newOAuthScript().
						handle("/.well-known/oauth-authorization-server", oauthScriptResponse{Status: http.StatusInternalServerError, Body: marker}).
						handle("/.well-known/openid-configuration", oauthScriptResponse{Status: http.StatusNotFound, Body: marker})
				},
			},
			{
				name: "authorization server malformed metadata is configuration error", isAS: true, wantKind: ErrKindConfiguration, checkBody: true,
				script: func() *oauthScript {
					return newOAuthScript().handle("/.well-known/oauth-authorization-server", oauthScriptResponse{Body: marker + "-not-json"})
				},
			},
			{name: "authorization server network failure is transient", isAS: true, network: true, wantKind: ErrKindTransient},
			{
				name: "protected resource HTTP error is transient", wantKind: ErrKindTransient, checkBody: true,
				script: func() *oauthScript {
					return newOAuthScript().handle("/prm", oauthScriptResponse{Status: http.StatusBadGateway, Body: marker})
				},
			},
			{
				name: "protected resource malformed metadata is configuration error", wantKind: ErrKindConfiguration, checkBody: true,
				script: func() *oauthScript {
					return newOAuthScript().handle("/prm", oauthScriptResponse{Body: `{"resource":"` + marker})
				},
			},
			{name: "protected resource network failure is transient", network: true, wantKind: ErrKindTransient},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var err error
				var wantIssuer string
				if tc.network {
					address := closedLoopbackAddress(t)
					client := &http.Client{Timeout: 2 * time.Second}
					if tc.isAS {
						_, err = DiscoverAuthServer(context.Background(), client, "https://"+address)
					} else {
						_, err = DiscoverProtectedResource(context.Background(), client, "https://mcp.example.test/mcp",
							&Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://" + address + "/prm"}})
					}
				} else {
					server := startTLSOAuthTestServer(t, tc.script())
					if tc.isAS {
						wantIssuer = server.URL
						_, err = DiscoverAuthServer(context.Background(), server.Client, server.URL)
					} else {
						_, err = DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp",
							&Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": server.URL + "/prm"}})
					}
				}
				authErr := requireAuthErrorKind(t, err, tc.wantKind)
				if wantIssuer != "" && authErr.Issuer != wantIssuer {
					t.Fatalf("AuthError.Issuer = %q, want %q", authErr.Issuer, wantIssuer)
				}
				if tc.checkBody && strings.Contains(err.Error(), marker) {
					t.Fatalf("error leaked upstream body: %v", err)
				}
			})
		}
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
	oversized := "secret-marker" + strings.Repeat("x", maxMetadataResponseBytes)
	for _, tc := range []struct {
		name         string
		isAS         bool
		httpRedirect string
		path         string
		resp         oauthScriptResponse
		checkLeak    bool
	}{
		{name: "HTTPS PRM redirect to HTTP is refused", path: "/prm", resp: oauthScriptResponse{Status: http.StatusFound, Headers: map[string]string{"Location": "http://127.0.0.1:1234/redirected"}}},
		{name: "loopback HTTP PRM redirect to another loopback port is refused", httpRedirect: "http://127.0.0.1:1/redirected"},
		{name: "loopback HTTP PRM redirect to non-loopback HTTP is refused", httpRedirect: "http://metadata.example.test/redirected"},
		{name: "oversized PRM metadata response is refused", path: "/prm", resp: oauthScriptResponse{Body: oversized}, checkLeak: true},
		{name: "too many PRM redirects are refused", path: "/loop", resp: oauthScriptResponse{Status: http.StatusFound, Headers: map[string]string{"Location": "/loop"}}},
		{name: "AS metadata redirect to HTTP is refused", isAS: true, path: "/.well-known/oauth-authorization-server", resp: oauthScriptResponse{Status: http.StatusFound, Headers: map[string]string{"Location": "http://127.0.0.1:1234/redirected"}}},
		{name: "oversized AS metadata response is refused", isAS: true, path: "/.well-known/oauth-authorization-server", resp: oauthScriptResponse{Body: oversized}, checkLeak: true},
		{name: "too many AS metadata redirects are refused", isAS: true, path: "/.well-known/oauth-authorization-server", resp: oauthScriptResponse{Status: http.StatusFound, Headers: map[string]string{"Location": "/.well-known/oauth-authorization-server"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var err error
			switch {
			case tc.httpRedirect != "":
				server := startRedirectTestServer(t, tc.httpRedirect)
				_, err = DiscoverProtectedResource(context.Background(), server.Client(), server.URL+"/mcp",
					&Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": server.URL + "/prm"}})
			case tc.isAS:
				server := startTLSOAuthTestServer(t, newOAuthScript().handle(tc.path, tc.resp))
				_, err = DiscoverAuthServer(context.Background(), server.Client, server.URL)
			default:
				server := startTLSOAuthTestServer(t, newOAuthScript().handle(tc.path, tc.resp))
				_, err = DiscoverProtectedResource(context.Background(), server.Client, "https://mcp.example.test/mcp",
					&Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": server.URL + tc.path}})
			}
			requireAuthErrorKind(t, err, ErrKindConfiguration)
			if tc.checkLeak && strings.Contains(err.Error(), "secret-marker") {
				t.Fatalf("error leaked upstream body: %v", err)
			}
		})
	}
}

func assertChallengesEqual(t *testing.T, got, want []Challenge) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("parsed %d challenges, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Scheme != want[i].Scheme {
			t.Fatalf("challenge %d scheme = %q, want %q", i, got[i].Scheme, want[i].Scheme)
		}
		if !maps.Equal(got[i].Params, want[i].Params) {
			t.Fatalf("challenge %d params = %v, want %v", i, got[i].Params, want[i].Params)
		}
	}
}

func TestParseWWWAuthenticate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		headers      []string
		want         []Challenge
		wantBearer   Challenge
		wantBearerOK bool
	}{
		{
			name:    "single bearer challenge lowercases scheme and parameter names",
			headers: []string{`BEARER Realm="mcp", SCOPE="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name: "multiple headers",
			headers: []string{
				`Basic realm="mcp"`,
				`Bearer resource_metadata="https://as.example.test/rm", scope="files:read"`,
			},
			want: []Challenge{
				{Scheme: "basic", Params: map[string]string{"realm": "mcp"}},
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/rm",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/rm",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "comma separated token68 challenge before bearer",
			headers: []string{`Negotiate YIIB7Q==, Bearer resource_metadata="https://as.example.test/.well-known/oauth-protected-resource", scope="files:read"`},
			want: []Challenge{
				{Scheme: "negotiate", Params: map[string]string{}},
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/.well-known/oauth-protected-resource",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/.well-known/oauth-protected-resource",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "empty quoted values survive",
			headers: []string{`Bearer realm="", scope=""`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": ""}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": ""}},
			wantBearerOK: true,
		},
		{
			name:    "escaped quote and backslash in quoted value",
			headers: []string{`Bearer error_description="say \"hello\" \\ ok", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"error_description": `say "hello" \ ok`,
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"error_description": `say "hello" \ ok`,
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "escaped backslash before closing quote",
			headers: []string{`Bearer error_description="ends with \\", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"error_description": `ends with \`,
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"error_description": `ends with \`,
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "malformed challenge followed by bearer",
			headers: []string{`Basic =broken, Bearer resource_metadata="https://as.example.test/rm", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/rm",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/rm",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by bearer",
			headers: []string{`Basic realm="unterminated, Bearer error=invalid_token`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"error": "invalid_token"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"error": "invalid_token"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer",
			headers: []string{`Basic realm="unterminated, Bearer resource_metadata="https://as.example.test/prm", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"resource_metadata": "https://as.example.test/prm",
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"resource_metadata": "https://as.example.test/prm",
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer with empty value",
			headers: []string{`Basic realm="unterminated, Bearer realm="", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge with extra segment before quoted bearer",
			headers: []string{`Basic realm="unterminated, foo, Bearer scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer and another challenge",
			headers: []string{`Basic realm="unterminated, Bearer scope="files:read", Digest realm="mcp"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
				{Scheme: "digest", Params: map[string]string{"realm": "mcp"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "unterminated quoted challenge followed by quoted bearer with escaped quote",
			headers: []string{`Basic realm="unterminated, Bearer error_description="say \"hi\"", scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{
					"error_description": `say "hi"`,
					"scope":             "files:read",
				}},
			},
			wantBearer: Challenge{Scheme: "bearer", Params: map[string]string{
				"error_description": `say "hi"`,
				"scope":             "files:read",
			}},
			wantBearerOK: true,
		},
		{
			name:    "closed quoted value ending with injected bearer cannot rewind",
			headers: []string{`Basic realm="a, Bearer scope=injected" garbage, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "malformed parameter cannot rewind into parsed quoted value",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo ", =broken, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "malformed parameter after quoted value cannot rewind into it",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo " =broken, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "trailing garbage after quoted value cannot rewind into it",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo " garbage, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "semicolon junk after quoted value cannot rewind into it",
			headers: []string{`Basic realm="a, Bearer scope=injected, foo "; broken, Bearer scope="real"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "real"}},
			wantBearerOK: true,
		},
		{
			name:    "empty comma elements between parameters",
			headers: []string{`Bearer realm="mcp", , scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "empty comma elements between challenges",
			headers: []string{`Bearer realm="mcp", , Basic realm="x"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
				{Scheme: "basic", Params: map[string]string{"realm": "x"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
			wantBearerOK: true,
		},
		{
			name:    "trailing empty comma elements",
			headers: []string{`Bearer realm="mcp", ,`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "mcp"}},
			wantBearerOK: true,
		},
		{
			name:    "only non bearer schemes",
			headers: []string{`Negotiate abc==, Basic realm="mcp"`},
			want: []Challenge{
				{Scheme: "negotiate", Params: map[string]string{}},
				{Scheme: "basic", Params: map[string]string{"realm": "mcp"}},
			},
			wantBearerOK: false,
		},
		{
			name:    "bearer followed by non bearer challenge in one header",
			headers: []string{`Bearer scope="files:read", Digest realm="mcp", qop="auth"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
				{Scheme: "digest", Params: map[string]string{"realm": "mcp", "qop": "auth"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name: "two Bearer headers prefers second carrying resource_metadata and scope",
			headers: []string{
				`Bearer realm="proxy"`,
				`Bearer resource_metadata="https://mcp.example.test/.well-known/oauth-protected-resource", scope="files:read"`,
			},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "proxy"}},
				{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/.well-known/oauth-protected-resource", "scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/.well-known/oauth-protected-resource", "scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "bare proxy Bearer before scope-only Bearer prefers challenge with scope",
			headers: []string{`Bearer`, `Bearer scope="files:read"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{}},
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			wantBearerOK: true,
		},
		{
			name:    "two Bearer headers without resource_metadata or scope falls back to first",
			headers: []string{`Bearer realm="proxy"`, `Bearer error="invalid_token"`},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"realm": "proxy"}},
				{Scheme: "bearer", Params: map[string]string{"error": "invalid_token"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"realm": "proxy"}},
			wantBearerOK: true,
		},
		{
			name: "first Bearer carrying resource_metadata wins over later Bearer carrying scope",
			headers: []string{
				`Bearer resource_metadata="https://mcp.example.test/prm"`,
				`Bearer scope="files:read"`,
			},
			want: []Challenge{
				{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/prm"}},
				{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
			},
			wantBearer:   Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/prm"}},
			wantBearerOK: true,
		},
		{
			name:         "no headers",
			want:         []Challenge{},
			wantBearerOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertChallengesEqual(t, ParseWWWAuthenticate(tc.headers), tc.want)

			bearer, ok := BearerChallenge(tc.headers)
			if ok != tc.wantBearerOK {
				t.Fatalf("BearerChallenge ok = %v, want %v (challenge %+v)", ok, tc.wantBearerOK, bearer)
			}
			if !ok {
				return
			}
			if bearer.Scheme != tc.wantBearer.Scheme {
				t.Fatalf("BearerChallenge scheme = %q, want %q", bearer.Scheme, tc.wantBearer.Scheme)
			}
			if !maps.Equal(bearer.Params, tc.wantBearer.Params) {
				t.Fatalf("BearerChallenge params = %v, want %v", bearer.Params, tc.wantBearer.Params)
			}
		})
	}
}

func TestInsufficientScopeScopes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		header     string
		wantScopes []string
		wantOK     bool
	}{
		{
			name:       "403 insufficient scope error",
			header:     `Bearer error="insufficient_scope", scope="a b"`,
			wantScopes: []string{"a", "b"},
			wantOK:     true,
		},
		{
			name:       "403 absent error",
			header:     `Bearer scope="a b"`,
			wantScopes: []string{"a", "b"},
			wantOK:     true,
		},
		{
			name:   "403 different error",
			header: `Bearer error="invalid_token", scope="a b"`,
		},
		{
			name:   "401 challenge",
			header: `Bearer error="invalid_request", scope="files:read"`,
		},
		{
			name:   "missing scope",
			header: `Bearer error="insufficient_scope"`,
		},
		{
			name:   "whitespace only scope",
			header: "Bearer error=\"insufficient_scope\", scope=\" \t \"",
		},
		{
			name:       "split only on whitespace",
			header:     `Bearer error="insufficient_scope", scope="a,b	c"`,
			wantScopes: []string{"a,b", "c"},
			wantOK:     true,
		},
		{
			name:   "only invalid RFC 6749 scope tokens rejected",
			header: `Bearer error="insufficient_scope", scope="bad\"quote bad\\slash"`,
		},
		{
			name:       "invalid and overlong tokens filtered and deduplicated",
			header:     `Bearer error="insufficient_scope", scope="files:read bad\"quote ` + strings.Repeat("x", 129) + ` files:read files:write"`,
			wantScopes: []string{"files:read", "files:write"},
			wantOK:     true,
		},
		{
			name: "scope count capped",
			header: `Bearer error="insufficient_scope", scope="` + func() string {
				var parts []string
				for i := range 40 {
					parts = append(parts, fmt.Sprintf("scope:%02d", i))
				}
				return strings.Join(parts, " ")
			}() + `"`,
			wantScopes: func() []string {
				parts := make([]string, 0, 32)
				for i := range 32 {
					parts = append(parts, fmt.Sprintf("scope:%02d", i))
				}
				return parts
			}(),
			wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ch, ok := BearerChallenge([]string{tc.header})
			if !ok {
				t.Fatal("BearerChallenge did not return a bearer challenge")
			}
			gotScopes, gotOK := InsufficientScopeScopes(ch)
			if gotOK != tc.wantOK {
				t.Fatalf("InsufficientScopeScopes ok = %v, want %v (scopes %v)", gotOK, tc.wantOK, gotScopes)
			}
			if !slices.Equal(gotScopes, tc.wantScopes) {
				t.Fatalf("InsufficientScopeScopes scopes = %v, want %v", gotScopes, tc.wantScopes)
			}
		})
	}
}

func TestCanonicalEndpoint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "lowercase scheme and host", raw: "HTTPS://Example.COM/mcp", want: "https://example.com/mcp"},
		{name: "preserve path case", raw: "https://example.com/MCP/Files", want: "https://example.com/MCP/Files"},
		{name: "strip default https port", raw: "https://example.com:443/mcp", want: "https://example.com/mcp"},
		{name: "strip default http port", raw: "http://example.com:80/mcp", want: "http://example.com/mcp"},
		{name: "keep nondefault port", raw: "https://example.com:8443/mcp", want: "https://example.com:8443/mcp"},
		{name: "strip userinfo", raw: "https://user:pass@example.com/mcp", want: "https://example.com/mcp"},
		{name: "strip fragment", raw: "https://example.com/mcp#section", want: "https://example.com/mcp"},
		{name: "strip empty fragment", raw: "https://example.com/mcp#", want: "https://example.com/mcp"},
		{name: "strip userinfo fragment and default port", raw: "HTTPS://user:pass@Example.COM:443/mcp/#frag", want: "https://example.com/mcp/"},
		{name: "empty path omits trailing slash", raw: "https://example.com", want: "https://example.com"},
		{name: "root path trailing slash removed", raw: "https://example.com/", want: "https://example.com"},
		{name: "root path with default port", raw: "https://example.com:443/", want: "https://example.com"},
		{name: "non-root trailing slash preserved", raw: "https://example.com/mcp/", want: "https://example.com/mcp/"},
		{name: "encoded trailing slash preserved", raw: "https://example.com/mcp%2F", want: "https://example.com/mcp%2F"},
		{name: "literal trailing slash preserved after encoded segment", raw: "https://example.com/mcp%2F/", want: "https://example.com/mcp%2F/"},
		{name: "query preserved with empty path", raw: "https://example.com?mode=1", want: "https://example.com?mode=1"},
		{name: "query preserved with root path slash removed", raw: "https://example.com/?mode=1", want: "https://example.com?mode=1"},
		{name: "query preserved with trailing slash", raw: "https://example.com/mcp/?mode=1", want: "https://example.com/mcp/?mode=1"},
		{name: "ipv6 loopback with default port", raw: "http://[::1]:80/mcp", want: "http://[::1]/mcp"},
		{name: "ipv6 loopback with explicit port", raw: "http://[::1]:8080/mcp", want: "http://[::1]:8080/mcp"},
		{name: "ipv6 host lowercased", raw: "HTTP://[2001:DB8::1]:80/MCP", want: "http://[2001:db8::1]/MCP"},
		{name: "localhost lowercased", raw: "http://LOCALHOST:18901/mcp-oauth/callback", want: "http://localhost:18901/mcp-oauth/callback"},
		{name: "invalid ftp scheme", raw: "ftp://example.com/mcp", wantErr: true},
		{name: "invalid ws scheme", raw: "ws://example.com/mcp", wantErr: true},
		{name: "missing scheme", raw: "example.com/mcp", wantErr: true},
		{name: "missing host", raw: "https:///mcp", wantErr: true},
		{name: "relative path", raw: "/mcp", wantErr: true},
		{name: "empty url", raw: "", wantErr: true},
		{name: "leading whitespace", raw: " https://example.com/mcp", wantErr: true},
		{name: "embedded whitespace", raw: "https://example.com/m c p", wantErr: true},
		{name: "invalid port", raw: "https://example.com:notaport/mcp", wantErr: true},
		{name: "invalid escape", raw: "https://example.com/%zz", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CanonicalEndpoint(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("CanonicalEndpoint error = %v, wantErr %v (result %q)", err, tc.wantErr, got)
			}
			if tc.wantErr {
				if got != "" {
					t.Fatalf("CanonicalEndpoint returned %q on error", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("CanonicalEndpoint = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDeriveIssuerRedirectURI(t *testing.T) {
	t.Parallel()
	const baseURI = "http://127.0.0.1:18901/mcp-oauth/callback"
	base, err := url.Parse(baseURI)
	if err != nil {
		t.Fatalf("parse base redirect URI: %v", err)
	}

	first, err := DeriveIssuerRedirectURI(baseURI, "https://as-one.example.test")
	if err != nil {
		t.Fatalf("DeriveIssuerRedirectURI first issuer: %v", err)
	}
	second, err := DeriveIssuerRedirectURI(baseURI, "https://as-two.example.test")
	if err != nil {
		t.Fatalf("DeriveIssuerRedirectURI second issuer: %v", err)
	}
	repeated, err := DeriveIssuerRedirectURI(baseURI, "https://as-one.example.test")
	if err != nil {
		t.Fatalf("DeriveIssuerRedirectURI repeated issuer: %v", err)
	}
	if first != repeated {
		t.Fatalf("DeriveIssuerRedirectURI not deterministic: %q != %q", first, repeated)
	}
	if first == second {
		t.Fatalf("different issuers derived the same redirect URI %q", first)
	}

	wantPrefix := strings.TrimRight(base.Path, "/") + "/"
	for _, derived := range []string{first, second} {
		parsed, err := url.Parse(derived)
		if err != nil {
			t.Fatalf("parse derived redirect URI %q: %v", derived, err)
		}
		if parsed.Scheme != base.Scheme || parsed.Host != base.Host {
			t.Fatalf("derived origin = %s://%s, want %s://%s", parsed.Scheme, parsed.Host, base.Scheme, base.Host)
		}
		if !strings.HasPrefix(parsed.Path, wantPrefix) {
			t.Fatalf("derived path = %q, want prefix %q", parsed.Path, wantPrefix)
		}
		segment := strings.TrimPrefix(parsed.Path, wantPrefix)
		if segment == "" || strings.Contains(segment, "/") {
			t.Fatalf("derived path = %q, want one issuer key segment after %q", parsed.Path, wantPrefix)
		}
	}

	acceptedBases := []string{
		baseURI,
		"http://localhost:18901/callback",
		"http://[::1]:18901/callback",
	}
	for _, accepted := range acceptedBases {
		acceptedBase, err := url.Parse(accepted)
		if err != nil {
			t.Fatalf("parse loopback base %q: %v", accepted, err)
		}
		derived, err := DeriveIssuerRedirectURI(accepted, "https://as.example.test")
		if err != nil {
			t.Fatalf("DeriveIssuerRedirectURI(%q) error: %v", accepted, err)
		}
		parsed, err := url.Parse(derived)
		if err != nil {
			t.Fatalf("parse derived redirect URI %q: %v", derived, err)
		}
		if parsed.Scheme != acceptedBase.Scheme || parsed.Host != acceptedBase.Host {
			t.Fatalf("derived origin = %s://%s, want %s://%s", parsed.Scheme, parsed.Host, acceptedBase.Scheme, acceptedBase.Host)
		}
	}

	rejectCases := []struct {
		name   string
		base   string
		issuer string
	}{
		{name: "https non loopback base", base: "https://client.example.test/callback", issuer: "https://as.example.test"},
		{name: "http non loopback base", base: "http://client.example.test/callback", issuer: "https://as.example.test"},
		{name: "loopback prefix host", base: "http://127.0.0.1.example.test/callback", issuer: "https://as.example.test"},
		{name: "non http scheme", base: "ftp://127.0.0.1/callback", issuer: "https://as.example.test"},
		{name: "fragment base", base: "http://127.0.0.1:18901/callback#frag", issuer: "https://as.example.test"},
		{name: "userinfo base", base: "http://user@127.0.0.1:18901/callback", issuer: "https://as.example.test"},
		{name: "missing host", base: "http:///callback", issuer: "https://as.example.test"},
		{name: "invalid url", base: "http://127.0.0.1:18901/%zz", issuer: "https://as.example.test"},
		{name: "empty issuer", base: baseURI, issuer: ""},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			derived, err := DeriveIssuerRedirectURI(tc.base, tc.issuer)
			if err == nil {
				t.Fatalf("DeriveIssuerRedirectURI(%q, %q) = %q, want error", tc.base, tc.issuer, derived)
			}
			if derived != "" {
				t.Fatalf("DeriveIssuerRedirectURI returned %q on error", derived)
			}
			if diag := SafeDiagnostic(err); diag == "" {
				t.Fatalf("SafeDiagnostic(DeriveIssuerRedirectURI(%q, %q) err=%v) = empty, want config validation diagnostic", tc.base, tc.issuer, err)
			}
		})
	}

	t.Run("dynamicRedirectURI non-loopback redirect preserves SafeDiagnostic", func(t *testing.T) {
		t.Parallel()
		_, err := dynamicRedirectURI(AuthServerMeta{
			Issuer: "https://as.example.test",
		}, "https://client.example.test/callback")
		authErr, ok := errors.AsType[*AuthError](err)
		if !ok || authErr.Kind != ErrKindConfiguration {
			t.Fatalf("dynamicRedirectURI err = %v, want *AuthError(configuration)", err)
		}
		if diag := SafeDiagnostic(authErr.Err); diag == "" {
			t.Fatalf("SafeDiagnostic(dynamicRedirectURI cause=%v) = empty, want non-empty config validation diagnostic", authErr.Err)
		}
	})
}

func TestAuthError(t *testing.T) {
	t.Parallel()
	cause := errors.New("wrapped cause with secret-token-marker")
	err := &AuthError{
		Kind:     ErrKindInsufficientScope,
		Issuer:   "https://as.example.test",
		Resource: "https://mcp.example.test/mcp",
		Scopes:   []string{"files:read", "files:write"},
		Message:  "additional scopes required",
		Err:      cause,
	}

	wrapped := fmt.Errorf("outer: %w", err)
	var got *AuthError
	if !errors.As(wrapped, &got) {
		t.Fatal("errors.As did not find *AuthError")
	}
	if got.Kind != ErrKindInsufficientScope {
		t.Fatalf("Kind = %q, want %q", got.Kind, ErrKindInsufficientScope)
	}
	if got.Issuer != err.Issuer || got.Resource != err.Resource || got.Message != err.Message {
		t.Fatalf("AuthError fields changed: %+v", got)
	}
	if !slices.Equal(got.Scopes, []string{"files:read", "files:write"}) {
		t.Fatalf("Scopes = %v", got.Scopes)
	}
	if !errors.Is(wrapped, cause) {
		t.Fatal("errors.Is did not reach wrapped Err")
	}
	if err.Error() == "" {
		t.Fatal("Error() returned empty string")
	}
	if strings.Contains(err.Error(), "secret-token-marker") {
		t.Fatalf("Error() leaked wrapped error text: %q", err.Error())
	}
	for _, scope := range []string{"files:read", "files:write"} {
		if !strings.Contains(err.Error(), scope) {
			t.Fatalf("Error() = %q, missing valid scope %q", err.Error(), scope)
		}
	}

	dirtyScopes := &AuthError{
		Kind:     ErrKindInsufficientScope,
		Issuer:   "https://as.example.test",
		Resource: "https://mcp.example.test/mcp",
		Scopes:   []string{"files:read", "bad\nscope", "bad scope", `"quoted"`, "files:read", "files:admin"},
		Message:  "additional scopes required",
	}
	if got := sanitizedErrorScopes(dirtyScopes.Scopes); !slices.Equal(got, []string{"files:read", "files:admin"}) {
		t.Fatalf("sanitizedErrorScopes = %v, want [files:read files:admin]", got)
	}
	gotDirty := dirtyScopes.Error()
	for _, scope := range []string{"files:read", "files:admin"} {
		if !strings.Contains(gotDirty, scope) {
			t.Fatalf("dirtyScopes.Error() = %q, missing valid scope %q", gotDirty, scope)
		}
	}
	if strings.Count(gotDirty, "files:read") != 1 {
		t.Fatalf("dirtyScopes.Error() = %q, expected duplicate valid scope deduplicated", gotDirty)
	}
	for _, forbidden := range []string{"bad\nscope", "bad scope", `"quoted"`} {
		if strings.Contains(gotDirty, forbidden) {
			t.Fatalf("dirtyScopes.Error() = %q leaked invalid scope %q", gotDirty, forbidden)
		}
	}

	urlSecrets := &AuthError{
		Kind:     ErrKindNeedsAuth,
		Issuer:   "https://iss-user:iss-pass@as.example.test/auth?iss_key=iss-secret#iss-frag",
		Resource: "https://res-user:res-pass@mcp.example.test/mcp?api_key=res-secret#res-frag",
		Message:  "authentication required",
	}
	if urlSecrets.Issuer != "https://iss-user:iss-pass@as.example.test/auth?iss_key=iss-secret#iss-frag" ||
		urlSecrets.Resource != "https://res-user:res-pass@mcp.example.test/mcp?api_key=res-secret#res-frag" {
		t.Fatalf("AuthError mutated exact URL fields: %+v", urlSecrets)
	}
	rendered := urlSecrets.Error()
	for _, want := range []string{"https://as.example.test/auth", "https://mcp.example.test/mcp"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Error() = %q, want sanitized URL %q", rendered, want)
		}
	}
	for _, forbidden := range []string{
		"iss-user", "iss-pass", "iss_key", "iss-secret", "iss-frag",
		"res-user", "res-pass", "api_key", "res-secret", "res-frag",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("Error() = %q leaked URL credential part %q", rendered, forbidden)
		}
	}

	unparseable := &AuthError{
		Kind:     ErrKindNeedsAuth,
		Resource: "https://u:p@ss@mcp.example.test:badport/mcp?token=fallback-secret#frag",
		Message:  "authentication required",
	}
	renderedFallback := unparseable.Error()
	for _, forbidden := range []string{"u:", "p@ss", "token", "fallback-secret", "#frag"} {
		if strings.Contains(renderedFallback, forbidden) {
			t.Fatalf("fallback Error() = %q leaked URL part %q", renderedFallback, forbidden)
		}
	}
	if !strings.Contains(renderedFallback, "https://mcp.example.test:badport/mcp") {
		t.Fatalf("fallback Error() = %q, want scrubbed host/path", renderedFallback)
	}

	plain := &AuthError{Kind: ErrKindNeedsAuth}
	if plain.Unwrap() != nil {
		t.Fatalf("Unwrap = %v, want nil", plain.Unwrap())
	}
}

func TestOAuthWarningsSanitizeURLCredentials(t *testing.T) {
	// Not parallel: swaps slog.Default() for structured warning capture.
	var logBuf bytes.Buffer
	previousLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLog) })

	secretEndpoint := "https://ep-user:ep-pass@mcp.example.test/mcp?api_key=ep-query-secret#ep-frag"
	secretIssuer := "https://iss-user:iss-pass@as.example.test/issuer?client_key=iss-query-secret#iss-frag"

	warnChallengeCleanup(secretEndpoint, &AuthError{Kind: ErrKindTransient, Message: "lock busy"})
	warnChallengeCleanup(secretEndpoint, errors.New("raw error"))
	warnRecordDurability(TokenRecord{Issuer: secretIssuer, Endpoint: secretEndpoint})
	warnClientDurability(secretIssuer)
	warnChallengeDurability(secretEndpoint)

	canonicalSecretEndpoint := "https://mcp.example.test/mcp?api_key=ep-query-secret"
	store, _ := newStoreTestRoot(t)
	record := TokenRecord{
		Version:          recordVersion,
		Issuer:           "https://as.example.test/issuer",
		Endpoint:         canonicalSecretEndpoint,
		Resource:         canonicalSecretEndpoint,
		TokenEndpoint:    "https://as.example.test/token",
		ClientID:         "client-1",
		AccessToken:      "tok-1",
		SignInID:         "signin-secret-test",
		SignInGeneration: 1,
		State:            TokenStateOK,
	}
	saveStoreTestToken(t, store, record)
	snap, err := store.endpointSnapshotWithOptions(canonicalSecretEndpoint, EndpointKey(canonicalSecretEndpoint), false)
	if err != nil {
		t.Fatalf("endpointSnapshotWithOptions: %v", err)
	}
	auth := NewAuthenticator(store, nil)
	transport := &authenticatingTransport{
		auth:     auth,
		endpoint: canonicalSecretEndpoint,
	}
	cred := credentialFromRecord(record)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := transport.recordBoundChallengeBestEffort(
		canceledCtx,
		cred,
		snap.otherTokensFP(record.Issuer),
		Challenge{Scheme: "bearer", Params: map[string]string{"scope": "files:read"}},
		true,
		403,
		challengeClearGen{},
		true,
		false,
	); err != nil {
		t.Fatalf("recordBoundChallengeBestEffort returned unexpected error: %v", err)
	}

	logText := logBuf.String()
	lines := strings.Split(strings.TrimSpace(logText), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d warning log lines, want 6 (all URL-bearing warning sites):\n%s", len(lines), logText)
	}
	for _, want := range []string{"https://mcp.example.test/mcp", "https://as.example.test/issuer"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("warning logs missing sanitized URL %q:\n%s", want, logText)
		}
	}
	for _, forbidden := range []string{
		"ep-user", "ep-pass", "api_key", "ep-query-secret", "ep-frag",
		"iss-user", "iss-pass", "client_key", "iss-query-secret", "iss-frag",
	} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("warning logs leaked URL credential part %q:\n%s", forbidden, logText)
		}
	}
}

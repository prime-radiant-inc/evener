package appwire

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestMCPOAuthProtocolCatalog pins the MCP overview and OAuth wire contract:
// the exact method and notification names, JSON field names, and the rule that
// no response, notification, or overview row carries token or secret material
// beyond the write-only clientSecret login input. The catalog entries are
// TestMethodCatalogContracts' and TestNotificationCatalogWellFormed's rows.
func TestMCPOAuthProtocolCatalog(t *testing.T) {
	t.Parallel()

	t.Run("wire names", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			got  string
			want string
		}{
			{MethodEvenerMCPOverview, "evener/mcp/overview"},
			{MethodMCPServerOAuthLogin, "mcpServer/oauth/login"},
			{MethodMCPServerOAuthComplete, "mcpServer/oauth/complete"},
			{MethodMCPServerOAuthLogout, "mcpServer/oauth/logout"},
			{NotifyMCPServerOAuthLoginCompleted, "mcpServer/oauthLogin/completed"},
		} {
			if tc.got != tc.want {
				t.Errorf("wire name = %q, want %q", tc.got, tc.want)
			}
		}
	})

	t.Run("json fields round-trip", func(t *testing.T) {
		t.Parallel()
		roundTripMCPOAuthJSON(t, MCPOverviewParams{CWD: "/work"}, "cwd")
		roundTripMCPOAuthJSON(t, MCPOverviewParams{})

		roundTripMCPOAuthJSON(t,
			MCPServerOAuthLoginParams{
				Name:                        "mcp",
				CWD:                         "/work",
				ClientID:                    "client-id",
				ClientSecret:                "client-secret",
				Scopes:                      []string{"files:read", "files:write"},
				ExpectedEndpointFingerprint: "fingerprint",
				Issuer:                      "https://auth.example",
				Continuation:                "continuation",
			},
			"name", "cwd", "clientId", "clientSecret", "scopes",
			"expectedEndpointFingerprint", "issuer", "continuation",
		)

		roundTripMCPOAuthJSON(t,
			MCPServerOAuthLoginResponse{
				Name:           "mcp",
				AuthURL:        "https://auth.example/authorize?state=state",
				FlowID:         "flow-id",
				RedirectURI:    "http://127.0.0.1:18901/mcp-oauth/callback",
				Continuation:   "continuation",
				Issuer:         "https://auth.example",
				Resource:       "https://mcp.example/mcp",
				Scopes:         []string{"files:read"},
				ClientRequired: true,
			},
			"name", "authUrl", "flowId", "redirectUri", "continuation",
			"issuer", "resource", "scopes", "clientRequired",
		)
		roundTripMCPOAuthJSON(t, MCPServerOAuthLoginResponse{Name: "mcp"}, "name")

		roundTripMCPOAuthJSON(t,
			MCPServerOAuthCompleteParams{
				Name:        "mcp",
				FlowID:      "flow-id",
				RedirectURL: "http://127.0.0.1:18901/mcp-oauth/callback?code=code&state=state",
			},
			"name", "flowId", "redirectUrl",
		)

		roundTripMCPOAuthJSON(t,
			MCPServerOAuthCompleteResponse{
				Name:           "mcp",
				Restart:        true,
				ClientRequired: true,
				Continuation:   "continuation",
			},
			"name", "restart", "clientRequired", "continuation",
		)
		roundTripMCPOAuthJSON(t, MCPServerOAuthCompleteResponse{Name: "mcp"}, "name")

		roundTripMCPOAuthJSON(t,
			MCPServerOAuthLogoutParams{
				Name:                        "mcp",
				CWD:                         "/work",
				ExpectedEndpointFingerprint: "fingerprint",
			},
			"name", "cwd", "expectedEndpointFingerprint",
		)

		roundTripMCPOAuthJSON(t,
			MCPServerOAuthLogoutResponse{Removed: true, Warning: "sanitized warning"},
			"removed", "warning",
		)
		roundTripMCPOAuthJSON(t, MCPServerOAuthLogoutResponse{Removed: true}, "removed")

		roundTripMCPOAuthJSON(t,
			NotifyMCPServerOAuthLoginCompletedParams{Name: "mcp", Success: true, Error: "sanitized error"},
			"name", "success", "error",
		)
		roundTripMCPOAuthJSON(t, NotifyMCPServerOAuthLoginCompletedParams{Name: "mcp"}, "name", "success")

		roundTripMCPOAuthJSON(t,
			SettingsMCPServerEntry{
				Name:                      "mcp",
				Transport:                 "http",
				Status:                    "needs_auth",
				Error:                     "sign in required",
				OAuthEligible:             true,
				OAuthState:                "needs_auth",
				OAuthNeedsReset:           true,
				Issuer:                    "https://auth.example",
				GrantedScopes:             []string{"files:read"},
				RequiredScopes:            []string{"files:write"},
				DeniedScopeSets:           [][]string{{"files:admin"}},
				EndpointFingerprint:       "fingerprint",
				LogoutEndpointFingerprint: "logout-fingerprint",
			},
			"name", "transport", "status", "error", "oauthEligible", "oauthState", "oauthNeedsReset",
			"issuer", "grantedScopes", "requiredScopes", "deniedScopeSets", "endpointFingerprint",
			"logoutEndpointFingerprint",
		)
	})

	t.Run("no token or secret fields outside clientSecret request input", func(t *testing.T) {
		t.Parallel()
		type secretFieldKey struct {
			typ reflect.Type
			tag string
		}
		allowed := map[secretFieldKey]bool{
			{typ: reflect.TypeFor[MCPServerOAuthLoginParams](), tag: "clientSecret"}: true,
		}
		seen := map[reflect.Type]bool{}
		var walk func(reflect.Type)
		walk = func(typ reflect.Type) {
			for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
				typ = typ.Elem()
			}
			if typ.Kind() != reflect.Struct || seen[typ] {
				return
			}
			seen[typ] = true
			for field := range typ.Fields() {
				if !field.IsExported() {
					continue
				}
				name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
				if name == "-" {
					continue
				}
				if name == "" {
					name = field.Name
				}
				if mcpOAuthSecretishFieldName(name) && !allowed[secretFieldKey{typ: typ, tag: name}] {
					t.Errorf("%s field %s (json %q) looks like token or secret material; it must not cross the MCP OAuth wire", typ, field.Name, name)
				}
				walk(field.Type)
			}
		}
		for _, typ := range []reflect.Type{
			reflect.TypeFor[MCPOverviewParams](),
			reflect.TypeFor[MCPServerOAuthLoginParams](),
			reflect.TypeFor[MCPServerOAuthLoginResponse](),
			reflect.TypeFor[MCPServerOAuthCompleteParams](),
			reflect.TypeFor[MCPServerOAuthCompleteResponse](),
			reflect.TypeFor[MCPServerOAuthLogoutParams](),
			reflect.TypeFor[MCPServerOAuthLogoutResponse](),
			reflect.TypeFor[NotifyMCPServerOAuthLoginCompletedParams](),
			reflect.TypeFor[SettingsMCPOverview](),
		} {
			walk(typ)
		}
		field, ok := reflect.TypeFor[MCPServerOAuthLoginParams]().FieldByName("ClientSecret")
		if !ok {
			t.Fatal("MCPServerOAuthLoginParams has no ClientSecret field")
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != "clientSecret" {
			t.Errorf("MCPServerOAuthLoginParams.ClientSecret json name = %q, want clientSecret", name)
		}
	})
}

func roundTripMCPOAuthJSON[T any](t *testing.T, value T, keys ...string) {
	t.Helper()
	assertJSONKeys(t, value, keys...)
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	var decoded T
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal %T from %s: %v", value, raw, err)
	}
	if !reflect.DeepEqual(decoded, value) {
		t.Fatalf("%T round-trip = %+v, want %+v", value, decoded, value)
	}
}

func mcpOAuthSecretishFieldName(name string) bool {
	lower := strings.ToLower(name)
	for _, banned := range []string{"token", "secret", "authorization", "verifier", "code", "password"} {
		if strings.Contains(lower, banned) {
			return true
		}
	}
	return false
}

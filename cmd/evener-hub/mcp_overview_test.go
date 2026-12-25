package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
)

func TestHubMCPOAuth_Overview(t *testing.T) {
	if _, err := exec.LookPath("true"); err != nil {
		t.Skipf("`true` not found on PATH: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	openServer := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	signedServer := startHubOAuthTestServer(t, hubOAuthServerOptions{
		allowToken: "stored-access-secret",
		prmScopes:  []string{"read"},
	})
	gatedServer := startHubOAuthTestServer(t, hubOAuthServerOptions{
		allowToken:     "not-issued-token",
		challengeScope: "files:write",
		prmScopes:      []string{"read"},
	})
	httpClient := trustHubOAuthServers(t, openServer.srv, signedServer.srv, gatedServer.srv)

	storeRoot := startHubOAuthStoreRoot(t)
	deadURL := "http://127.0.0.1:1/mcp"
	deadEndpoint := hubCanonicalEndpoint(t, deadURL)
	deadFingerprint := mcpauth.EndpointFingerprint(deadEndpoint, &mcpauth.Config{})

	signedEndpoint := hubCanonicalEndpoint(t, signedServer.Endpoint)
	signedFingerprint := mcpauth.EndpointFingerprint(signedEndpoint, &mcpauth.Config{ClientID: "config-client"})
	openEndpoint := hubCanonicalEndpoint(t, openServer.Endpoint)
	openFingerprint := mcpauth.EndpointFingerprint(openEndpoint, &mcpauth.Config{})
	gatedEndpoint := hubCanonicalEndpoint(t, gatedServer.Endpoint)
	gatedFingerprint := mcpauth.EndpointFingerprint(gatedEndpoint, &mcpauth.Config{})
	expiry := time.Now().Add(time.Hour)

	seedHubOAuthToken(t, storeRoot, mcpauth.TokenRecord{
		Version:                 1,
		Issuer:                  signedServer.URL,
		Endpoint:                signedEndpoint,
		Resource:                signedEndpoint,
		TokenEndpoint:           signedServer.URL + "/token",
		TokenEndpointAuthMethod: "none",
		ClientID:                "config-client",
		ClientSource:            mcpauth.ClientSourceConfig,
		RedirectURI:             mcpauth.DefaultRedirectURI,
		RequestedScopes:         []string{"read"},
		GrantedScopes:           []string{"read"},
		SignInGeneration:        1,
		AccessToken:             "stored-access-secret",
		TokenType:               "Bearer",
		Expiry:                  &expiry,
		State:                   mcpauth.TokenStateOK,
	})
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:           1,
		Endpoint:          deadEndpoint,
		ConfigFingerprint: deadFingerprint,
		Scopes:            []string{"files:write"},
		ObservedAt:        time.Now(),
	}); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"open-http":   {"type": "http", "url": openServer.Endpoint},
		"signed-http": {"type": "http", "url": signedServer.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		"gated-http":  {"type": "http", "url": gatedServer.Endpoint},
		"dead-http":   {"type": "http", "url": deadURL},
		"static-http": {"type": "http", "url": openServer.Endpoint, "headers": map[string]string{"Authorization": "Bearer static-header-secret"}},
		"local-stdio": {"command": "true"},
	})

	mgr := plugins.NewManager(t.TempDir())
	installHubTestPlugin(t, mgr, "fixture", true, map[string]map[string]any{
		"remote": {"type": "http", "url": openServer.Endpoint},
	})
	installHubTestPlugin(t, mgr, "disabledfixture", false, map[string]map[string]any{
		"hidden": {"type": "http", "url": openServer.Endpoint},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
		PluginRoot:         mgr.Root,
		PluginManager:      mgr,
	})

	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	if overview.Error != "" {
		t.Fatalf("overview.Error = %q, want empty diagnostic", overview.Error)
	}
	if len(overview.Servers) != 7 {
		t.Fatalf("overview servers = %+v, want 7 rows", overview.Servers)
	}
	rows := make(map[string]appwire.SettingsMCPServerEntry, len(overview.Servers))
	for _, row := range overview.Servers {
		rows[row.Name] = row
	}

	openRow := rows["open-http"]
	if openRow.Transport != "http" || openRow.Status != "available" || !openRow.OAuthEligible || openRow.OAuthState != string(mcpauth.AuthStateUnsigned) {
		t.Fatalf("open-http row = %+v, want available unsigned OAuth-eligible http", openRow)
	}
	if openRow.EndpointFingerprint != openFingerprint {
		t.Fatalf("open-http fingerprint = %q, want %q", openRow.EndpointFingerprint, openFingerprint)
	}
	if openRow.Issuer != "" || len(openRow.GrantedScopes) != 0 || len(openRow.RequiredScopes) != 0 {
		t.Fatalf("open-http OAuth fields = %+v, want no issuer or scopes", openRow)
	}

	signedRow := rows["signed-http"]
	if signedRow.Status != "available" || !signedRow.OAuthEligible || signedRow.OAuthState != string(mcpauth.AuthStateSignedIn) {
		t.Fatalf("signed-http row = %+v, want available signed_in", signedRow)
	}
	if signedRow.EndpointFingerprint != signedFingerprint || signedRow.Issuer != signedServer.URL || !slices.Equal(signedRow.GrantedScopes, []string{"read"}) {
		t.Fatalf("signed-http OAuth fields = %+v, want fingerprint %q issuer %q granted [read]", signedRow, signedFingerprint, signedServer.URL)
	}

	gatedRow := rows["gated-http"]
	if gatedRow.Status != "needs_auth" || !gatedRow.OAuthEligible || gatedRow.OAuthState != string(mcpauth.AuthStateNeedsAuth) {
		t.Fatalf("gated-http row = %+v, want probe needs_auth and OAuthState needs_auth", gatedRow)
	}
	if gatedRow.EndpointFingerprint != gatedFingerprint || !slices.Contains(gatedRow.RequiredScopes, "files:write") {
		t.Fatalf("gated-http OAuth fields = %+v, want fingerprint %q and required scope files:write", gatedRow, gatedFingerprint)
	}

	deadRow := rows["dead-http"]
	if deadRow.OAuthState != string(mcpauth.AuthStateNeedsAuth) || !slices.Contains(deadRow.RequiredScopes, "files:write") {
		t.Fatalf("dead-http row = %+v, want challenge record to produce needs_auth with files:write", deadRow)
	}
	if deadRow.OAuthEligible != true || deadRow.EndpointFingerprint != deadFingerprint {
		t.Fatalf("dead-http OAuth fields = %+v, want eligible with fingerprint %q", deadRow, deadFingerprint)
	}

	staticRow := rows["static-http"]
	if staticRow.Transport != "http" || staticRow.OAuthEligible || staticRow.OAuthState != "" || staticRow.EndpointFingerprint != "" {
		t.Fatalf("static-http row = %+v, want ineligible row without OAuth state or fingerprint", staticRow)
	}
	stdioRow := rows["local-stdio"]
	if stdioRow.Transport != "stdio" || stdioRow.OAuthEligible || stdioRow.OAuthState != "" || stdioRow.EndpointFingerprint != "" {
		t.Fatalf("local-stdio row = %+v, want ineligible stdio row", stdioRow)
	}

	pluginRow, ok := rows["plugin_fixture_remote"]
	if !ok {
		t.Fatalf("overview rows = %+v, want plugin-only server resolved through PluginManager", overview.Servers)
	}
	if pluginRow.Transport != "http" || pluginRow.Status != "available" || !pluginRow.OAuthEligible || pluginRow.OAuthState != string(mcpauth.AuthStateUnsigned) {
		t.Fatalf("plugin_fixture_remote row = %+v, want available eligible unsigned", pluginRow)
	}
	if pluginRow.EndpointFingerprint != openFingerprint {
		t.Fatalf("plugin_fixture_remote fingerprint = %q, want %q", pluginRow.EndpointFingerprint, openFingerprint)
	}
	if _, ok := rows["plugin_disabledfixture_hidden"]; ok {
		t.Fatalf("overview resolved a disabled plugin server: %+v", overview.Servers)
	}

	var settingsResp appwire.SettingsOverviewResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerSettingsOverview, appwire.EmptyParams{}, &settingsResp); err != nil {
		t.Fatalf("evener/settings/overview: %v", err)
	}
	if settingsResp.McpDiscovered == nil {
		t.Fatal("settings overview mcpDiscovered = nil, want populated")
	}
	if !reflect.DeepEqual(*settingsResp.McpDiscovered, overview) {
		t.Fatalf("settings overview mcpDiscovered differs from evener/mcp/overview:\nsettings=%+v\noverview=%+v", *settingsResp.McpDiscovered, overview)
	}

	payload, err := json.Marshal([]any{overview, settingsResp})
	if err != nil {
		t.Fatalf("marshal overview responses: %v", err)
	}
	for _, secret := range []string{"stored-access-secret", "static-header-secret", "not-issued-token", "issued-access-token-value"} {
		if strings.Contains(string(payload), secret) {
			t.Fatalf("overview response leaked secret %q: %s", secret, payload)
		}
	}
}

func TestHubMCPOAuth_CorruptAndLooseRecordRecoveryViaLogout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(t *testing.T, storeRoot, issuer, endpoint string)
	}{
		{
			name: "corrupt token record",
			corrupt: func(t *testing.T, storeRoot, issuer, endpoint string) {
				t.Helper()
				dir := filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(endpoint))
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatalf("MkdirAll token dir: %v", err)
				}
				path := filepath.Join(dir, mcpauth.CredentialKey(issuer, endpoint)+".json")
				if err := os.WriteFile(path, []byte(`{"version":1,"broken":`), 0o600); err != nil {
					t.Fatalf("WriteFile corrupt token: %v", err)
				}
			},
		},
		{
			name: "loose-permission token record",
			corrupt: func(t *testing.T, storeRoot, issuer, endpoint string) {
				t.Helper()
				expiry := time.Now().Add(time.Hour)
				seedHubOAuthToken(t, storeRoot, mcpauth.TokenRecord{
					Version:                 1,
					Issuer:                  issuer,
					Endpoint:                endpoint,
					Resource:                endpoint,
					TokenEndpoint:           issuer + "/token",
					TokenEndpointAuthMethod: "none",
					ClientID:                "config-client",
					ClientSource:            mcpauth.ClientSourceConfig,
					RedirectURI:             mcpauth.DefaultRedirectURI,
					RequestedScopes:         []string{"read"},
					GrantedScopes:           []string{"read"},
					SignInGeneration:        1,
					AccessToken:             "loose-token",
					TokenType:               "Bearer",
					Expiry:                  &expiry,
					State:                   mcpauth.TokenStateOK,
				})
				path := filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(endpoint), mcpauth.CredentialKey(issuer, endpoint)+".json")
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatalf("Chmod loose token: %v", err)
				}
			},
		},
		{
			name: "corrupt challenge record while unsigned",
			corrupt: func(t *testing.T, storeRoot, _, endpoint string) {
				t.Helper()
				dir := filepath.Join(storeRoot, "challenges")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatalf("MkdirAll challenges: %v", err)
				}
				path := filepath.Join(dir, mcpauth.EndpointKey(endpoint)+".json")
				if err := os.WriteFile(path, []byte(`{"version":1,"broken":`), 0o600); err != nil {
					t.Fatalf("WriteFile corrupt challenge: %v", err)
				}
			},
		},
		{
			name: "loose-permission challenge record while unsigned",
			corrupt: func(t *testing.T, storeRoot, _, endpoint string) {
				t.Helper()
				dir := filepath.Join(storeRoot, "challenges")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatalf("MkdirAll challenges: %v", err)
				}
				path := filepath.Join(dir, mcpauth.EndpointKey(endpoint)+".json")
				if err := os.WriteFile(path, []byte(`{"version":1,"endpoint":"`+endpoint+`"}`), 0o644); err != nil {
					t.Fatalf("WriteFile loose challenge: %v", err)
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatalf("Chmod loose challenge: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("EVENER_NO_USER_SKILLS", "")

			server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
			httpClient := trustHubOAuthServers(t, server.srv)
			storeRoot := startHubOAuthStoreRoot(t)
			endpoint := hubCanonicalEndpoint(t, server.Endpoint)
			tc.corrupt(t, storeRoot, server.URL, endpoint)

			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeHubMCPConfig(t, configPath, map[string]map[string]any{
				"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
			})
			client := startHubOAuthRPC(t, hubcore.WebConfig{
				MCPOAuthStoreRoot:  storeRoot,
				MCPOAuthHTTPClient: httpClient,
				MCPConfigPath:      configPath,
				MCPDiscoveryDir:    t.TempDir(),
				LaunchConfigRoot:   t.TempDir(),
			})

			var overview appwire.SettingsMCPOverview
			if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
				t.Fatalf("evener/mcp/overview: %v", err)
			}
			row, ok := findHubMCPOverviewRow(overview, "alpha")
			if !ok {
				t.Fatalf("alpha row missing from overview: %+v", overview.Servers)
			}
			if !row.OAuthEligible || row.EndpointFingerprint == "" || row.LogoutEndpointFingerprint == "" || !row.OAuthNeedsReset || row.OAuthState == "" {
				t.Fatalf("alpha row before reset = %+v, want OAuthEligible=true, non-empty fingerprints, OAuthNeedsReset=true, non-empty OAuthState", row)
			}

			// Login must fail while the unreadable file is present.
			var blockedLogin appwire.MCPServerOAuthLoginResponse
			if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
				Name:                        "alpha",
				ExpectedEndpointFingerprint: row.EndpointFingerprint,
			}, &blockedLogin); err == nil {
				t.Fatalf("login unexpectedly succeeded despite unreadable store file: %+v", blockedLogin)
			}

			// Logout clears the unreadable record, clearing OAuthNeedsReset and unblocking login.
			var logoutResp appwire.MCPServerOAuthLogoutResponse
			if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
				Name:                        "alpha",
				ExpectedEndpointFingerprint: row.LogoutEndpointFingerprint,
			}, &logoutResp); err != nil {
				t.Fatalf("mcpServer/oauth/logout: %v", err)
			}
			if !logoutResp.Removed {
				t.Fatalf("logout Removed = false, want true")
			}

			var after appwire.SettingsMCPOverview
			if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &after); err != nil {
				t.Fatalf("evener/mcp/overview after logout: %v", err)
			}
			cleanRow, ok := findHubMCPOverviewRow(after, "alpha")
			if !ok || cleanRow.OAuthNeedsReset {
				t.Fatalf("alpha row after logout = (%+v, ok=%v), want OAuthNeedsReset=false", cleanRow, ok)
			}

			var loginResp appwire.MCPServerOAuthLoginResponse
			if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
				Name:                        "alpha",
				ExpectedEndpointFingerprint: cleanRow.EndpointFingerprint,
			}, &loginResp); err != nil {
				t.Fatalf("login after logout failed: %v", err)
			}
			if loginResp.AuthURL == "" || loginResp.FlowID == "" {
				t.Fatalf("login after logout = %+v, want non-empty AuthURL and FlowID", loginResp)
			}
		})
	}
}

func newHubOAuthTestConfig(t *testing.T, storeRoot, configPath string, httpClient *http.Client) hubcore.WebConfig {
	t.Helper()
	return hubcore.WebConfig{MCPOAuthStoreRoot: storeRoot, MCPOAuthHTTPClient: httpClient, MCPConfigPath: configPath, MCPDiscoveryDir: t.TempDir(), LaunchConfigRoot: t.TempDir()}
}

func hubStoredTokenRecord(serverURL, endpoint, clientID, accessToken string) mcpauth.TokenRecord {
	return mcpauth.TokenRecord{
		Version: 1, Issuer: serverURL, Endpoint: endpoint, Resource: endpoint, TokenEndpoint: serverURL + "/token",
		TokenEndpointAuthMethod: "none", ClientID: clientID, ClientSource: mcpauth.ClientSourceConfig,
		RedirectURI: mcpauth.DefaultRedirectURI, RequestedScopes: []string{"read"}, GrantedScopes: []string{"read"},
		SignInGeneration: 1, AccessToken: accessToken, TokenType: "Bearer", State: mcpauth.TokenStateOK,
	}
}

func hubTokenCount(t *testing.T, storeRoot, endpoint string) int {
	t.Helper()
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	records, err := store.ListTokens(endpoint)
	if err != nil {
		t.Fatalf("ListTokens: %v", err)
	}
	return len(records)
}

func assertHubWireCode(t *testing.T, err error, want int) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != want {
		t.Fatalf("error = %T %v, want appwire.WireError code %d", err, err, want)
	}
}

func assertHubRequestCode(t *testing.T, client *appwire.Client, method string, params, result any, want int) {
	t.Helper()
	assertHubWireCode(t, client.Request(context.Background(), method, params, result), want)
}

func hubLogout(t *testing.T, client *appwire.Client, params appwire.MCPServerOAuthLogoutParams) (appwire.MCPServerOAuthLogoutResponse, error) {
	t.Helper()
	var resp appwire.MCPServerOAuthLogoutResponse
	err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, params, &resp)
	return resp, err
}

func TestHubMCPOAuth_LogoutTolerantDiscovery(t *testing.T) {
	t.Run("tolerant logout scenarios", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		const missingSecret = "EVENER_HUB_TEST_UNSET_LOGOUT_SECRET"
		const missingRedirect = "EVENER_HUB_TEST_UNSET_LOGOUT_REDIRECT"
		for _, name := range []string{missingSecret, missingRedirect} {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatalf("Unsetenv(%s): %v", name, err)
			}
		}
		server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, server.srv)
		endpoint := hubCanonicalEndpoint(t, server.Endpoint)
		marker := filepath.Join(t.TempDir(), "unrelated-command-ran")
		for _, tc := range []struct {
			name    string
			target  string
			servers map[string]map[string]any
		}{
			{
				name:   "unresolved sign-in-only fields",
				target: "alpha",
				servers: map[string]map[string]any{"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{
					"clientId": "config-client", "clientSecret": "${" + missingSecret + "}",
					"redirectUri": "${" + missingRedirect + "}", "scopes": []string{"bad scope"},
				}}},
			},
			{
				name:   "unrelated command expression",
				target: "alpha",
				servers: map[string]map[string]any{
					"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
					"beta":  {"type": "http", "url": "$(touch " + marker + "; printf %s https://unrelated.example.test/mcp)"},
				},
			},
			{
				name:   "ineligible static authorization header",
				target: "static",
				servers: map[string]map[string]any{
					"static": {"type": "http", "url": server.Endpoint, "headers": map[string]string{"Authorization": "Bearer static-header-secret"}},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				storeRoot := startHubOAuthStoreRoot(t)
				seedHubOAuthToken(t, storeRoot, hubStoredTokenRecord(server.URL, endpoint, "config-client", "stored-access"))
				configPath := filepath.Join(t.TempDir(), "mcp.json")
				writeHubMCPConfig(t, configPath, tc.servers)
				client := startHubOAuthRPC(t, newHubOAuthTestConfig(t, storeRoot, configPath, httpClient))
				resp, err := hubLogout(t, client, appwire.MCPServerOAuthLogoutParams{Name: tc.target})
				if err != nil {
					t.Fatalf("logout error = %v", err)
				}
				if !resp.Removed || hubTokenCount(t, storeRoot, endpoint) != 0 {
					t.Fatalf("logout = %+v, want removed and no tokens", resp)
				}
				if tc.target == "static" {
					var login appwire.MCPServerOAuthLoginResponse
					assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "static"}, &login, appwire.CodeInvalidParams)
				}
			})
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unrelated command marker stat err = %v, want not exist", err)
		}
	})

	t.Run("preserves exact server name with trailing space", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, server.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		endpoint := hubCanonicalEndpoint(t, server.Endpoint)
		seedHubOAuthToken(t, storeRoot, hubStoredTokenRecord(server.URL, endpoint, "config-client", "stored-access"))
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha ": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		})
		client := startHubOAuthRPC(t, newHubOAuthTestConfig(t, storeRoot, configPath, httpClient))
		var refused appwire.MCPServerOAuthLogoutResponse
		assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{Name: "alpha"}, &refused, appwire.CodeInvalidParams)
		if got := hubTokenCount(t, storeRoot, endpoint); got != 1 {
			t.Fatalf("tokens after trimmed-name logout = %d, want 1", got)
		}
		resp, err := hubLogout(t, client, appwire.MCPServerOAuthLogoutParams{Name: "alpha "})
		if err != nil || !resp.Removed || hubTokenCount(t, storeRoot, endpoint) != 0 {
			t.Fatalf("logout exact name = (%+v, %v), want removed and no tokens", resp, err)
		}
		var refusedLogin appwire.MCPServerOAuthLoginResponse
		assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &refusedLogin, appwire.CodeInvalidParams)
		var login appwire.MCPServerOAuthLoginResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha "}, &login); err != nil {
			t.Fatalf("login exact name error = %v", err)
		}
		if login.Name != "alpha " || login.AuthURL == "" {
			t.Fatalf("login exact name = %+v, want Name %q and auth URL", login, "alpha ")
		}
	})

	t.Run("project layer uncertainty preserves global credentials", func(t *testing.T) {
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		const missingEndpoint = "EVENER_HUB_TEST_UNSET_SHADOW_ENDPOINT"
		t.Setenv(missingEndpoint, "")
		if err := os.Unsetenv(missingEndpoint); err != nil {
			t.Fatalf("Unsetenv(%s): %v", missingEndpoint, err)
		}
		server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, server.srv)
		endpoint := hubCanonicalEndpoint(t, server.Endpoint)
		configHome := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", configHome)
		writeHubMCPConfig(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
			"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		})
		newProject := func(t *testing.T) string {
			t.Helper()
			projectDir := t.TempDir()
			gittest.Run(t, projectDir, "init", "-q")
			if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
				t.Fatalf("MkdirAll project config dir: %v", err)
			}
			return projectDir
		}
		launchRoot := t.TempDir()
		for _, tc := range []struct {
			name    string
			prepare func(t *testing.T) string
		}{
			{name: "malformed project layer", prepare: func(t *testing.T) string {
				dir := newProject(t)
				if err := os.WriteFile(filepath.Join(dir, ".evener", "mcp.json"), []byte(`{invalid`), 0o600); err != nil {
					t.Fatalf("writing malformed project config: %v", err)
				}
				return dir
			}},
			{name: "unreadable project layer", prepare: func(t *testing.T) string {
				if os.Geteuid() == 0 {
					t.Skip("root reads a mode-000 file")
				}
				dir := newProject(t)
				path := filepath.Join(dir, ".evener", "mcp.json")
				writeHubMCPConfig(t, path, map[string]map[string]any{"alpha": {"type": "http", "url": "https://project.example.test/mcp"}})
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatalf("Chmod project config: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				if _, err := os.ReadFile(path); err == nil {
					t.Skip("project config remained readable under mode 000")
				}
				return dir
			}},
			{name: "unresolved project endpoint", prepare: func(t *testing.T) string {
				dir := newProject(t)
				body := []byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://${` + missingEndpoint + `}.example.test/mcp"}}}`)
				if err := os.WriteFile(filepath.Join(dir, ".evener", "mcp.json"), body, 0o600); err != nil {
					t.Fatalf("writing unresolved project config: %v", err)
				}
				approveProjectMCP(t, launchRoot, dir)
				return dir
			}},
			{name: "inconclusive project root", prepare: func(t *testing.T) string {
				if os.Geteuid() == 0 {
					t.Skip("root ignores directory permission bits")
				}
				dir := newProject(t)
				writeHubMCPConfig(t, filepath.Join(dir, ".evener", "mcp.json"), map[string]map[string]any{
					"alpha": {"type": "http", "url": "https://inconclusive.example.test/mcp"},
				})
				if err := os.Chmod(dir, 0); err != nil {
					t.Fatalf("Chmod checkout: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
				if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil || errors.Is(err, os.ErrNotExist) {
					t.Skipf("checkout remained inspectable under mode 000: %v", err)
				}
				return dir
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				projectDir := tc.prepare(t)
				storeRoot := startHubOAuthStoreRoot(t)
				seedHubOAuthToken(t, storeRoot, hubStoredTokenRecord(server.URL, endpoint, "config-client", "global-access"))
				client := startHubOAuthRPC(t, hubcore.WebConfig{
					MCPOAuthStoreRoot:  storeRoot,
					MCPOAuthHTTPClient: httpClient,
					MCPDiscoveryDir:    t.TempDir(),
					LaunchConfigRoot:   launchRoot,
				})
				var resp appwire.MCPServerOAuthLogoutResponse
				assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{Name: "alpha", CWD: projectDir}, &resp, appwire.CodeInvalidParams)
				if got := hubTokenCount(t, storeRoot, endpoint); got != 1 {
					t.Fatalf("global tokens after refused logout = %d, want 1", got)
				}
			})
		}
	})
}

func TestHubMCPOAuth_LogoutFingerprintMatchesConfiguredServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	httpClient := trustHubOAuthServers(t, server.srv)
	storeRoot := startHubOAuthStoreRoot(t)
	endpoint := hubCanonicalEndpoint(t, server.Endpoint)
	metadataURL := server.URL + "/client-metadata.json"
	redirectURI := "http://127.0.0.1:18901/mcp-oauth/callback-custom"
	scopes := []string{"read", "files:write"}
	record := hubStoredTokenRecord(server.URL, endpoint, metadataURL, "configured-access")
	record.ClientSource = mcpauth.ClientSourceDCR
	seedHubOAuthToken(t, storeRoot, record)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{
			"clientMetadataUrl": metadataURL,
			"redirectUri":       redirectURI,
			"scopes":            scopes,
		}},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})

	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	row, ok := findHubMCPOverviewRow(overview, "alpha")
	if !ok {
		t.Fatalf("overview missing alpha: %+v", overview.Servers)
	}
	fullFingerprint := mcpauth.EndpointFingerprint(endpoint, &mcpauth.Config{
		ClientMetadataURL: metadataURL,
		RedirectURI:       redirectURI,
		Scopes:            scopes,
	})
	logoutFingerprint := mcpauth.EndpointFingerprint(endpoint, nil)
	if row.EndpointFingerprint != fullFingerprint {
		t.Fatalf("EndpointFingerprint = %q, want %q", row.EndpointFingerprint, fullFingerprint)
	}
	if row.LogoutEndpointFingerprint != logoutFingerprint {
		t.Fatalf("LogoutEndpointFingerprint = %q, want %q", row.LogoutEndpointFingerprint, logoutFingerprint)
	}
	if row.EndpointFingerprint == row.LogoutEndpointFingerprint {
		t.Fatalf("configured and logout fingerprints unexpectedly match: %q", row.EndpointFingerprint)
	}

	var refused appwire.MCPServerOAuthLogoutResponse
	err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
		Name:                        "alpha",
		ExpectedEndpointFingerprint: row.EndpointFingerprint,
	}, &refused)
	if _, ok := errors.AsType[appwire.WireError](err); !ok {
		t.Fatalf("different-fingerprint logout error = %T %v, want appwire.WireError", err, err)
	}
	if got := hubTokenCount(t, storeRoot, endpoint); got != 1 {
		t.Fatalf("tokens after refused logout = %d, want 1", got)
	}

	var logout appwire.MCPServerOAuthLogoutResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
		Name:                        "alpha",
		ExpectedEndpointFingerprint: row.LogoutEndpointFingerprint,
	}, &logout); err != nil {
		t.Fatalf("mcpServer/oauth/logout: %v", err)
	}
	if !logout.Removed || hubTokenCount(t, storeRoot, endpoint) != 0 {
		t.Fatalf("logout = %+v, tokens=%d, want removed and no tokens", logout, hubTokenCount(t, storeRoot, endpoint))
	}
}

func TestHubMCPOAuth_OverviewSurvivesStoreOpenFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	server := startHubOAuthTestServer(t, hubOAuthServerOptions{})
	httpClient := trustHubOAuthServers(t, server.srv)
	stdioPath := filepath.Join(t.TempDir(), "stdio-server")
	if err := os.WriteFile(stdioPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing stdio fixture: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"local-stdio":    {"command": stdioPath},
		"static-http":    {"type": "http", "url": server.Endpoint, "headers": map[string]string{"Authorization": "Bearer static-header-secret"}},
		"anonymous-http": {"type": "http", "url": server.Endpoint},
		"eligible-http":  {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
	})
	storeFile := filepath.Join(t.TempDir(), "store-root-is-file")
	if err := os.WriteFile(storeFile, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("writing store-root file: %v", err)
	}
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeFile,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
		Log:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	if overview.Error == "" {
		t.Fatal("overview.Error = empty, want store-open diagnostic")
	}
	stdioRow, ok := findHubMCPOverviewRow(overview, "local-stdio")
	if !ok || stdioRow.Status != "available" || stdioRow.OAuthEligible || stdioRow.OAuthState != "" {
		t.Fatalf("local-stdio row = (%+v, ok=%v), want available non-OAuth row", stdioRow, ok)
	}
	staticRow, ok := findHubMCPOverviewRow(overview, "static-http")
	if !ok || staticRow.Status != "available" || staticRow.OAuthEligible {
		t.Fatalf("static-http row = (%+v, ok=%v), want available non-OAuth row", staticRow, ok)
	}
	anonymousRow, ok := findHubMCPOverviewRow(overview, "anonymous-http")
	if !ok || anonymousRow.Status != "available" || !anonymousRow.OAuthEligible || anonymousRow.OAuthNeedsReset || anonymousRow.OAuthState == "" || anonymousRow.Error == "" {
		t.Fatalf("anonymous-http row = (%+v, ok=%v), want available eligible row with non-empty OAuthState, no reset, and store diagnostic", anonymousRow, ok)
	}
	eligibleRow, ok := findHubMCPOverviewRow(overview, "eligible-http")
	if !ok || !eligibleRow.OAuthEligible || eligibleRow.OAuthState == "" || eligibleRow.OAuthNeedsReset || eligibleRow.Error == "" {
		t.Fatalf("eligible-http row = (%+v, ok=%v), want eligible row with non-empty OAuthState, no reset, and store diagnostic", eligibleRow, ok)
	}
	var login appwire.MCPServerOAuthLoginResponse
	assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "eligible-http"}, &login, appwire.CodeUnavailable)
	var complete appwire.MCPServerOAuthCompleteResponse
	assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{Name: "eligible-http", FlowID: "flow"}, &complete, appwire.CodeUnavailable)
	var logout appwire.MCPServerOAuthLogoutResponse
	assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{Name: "eligible-http"}, &logout, appwire.CodeUnavailable)
}

func TestHubMCPOAuth_StaleExplicitCWDRefused(t *testing.T) {
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	httpClient := trustHubOAuthServers(t, server.srv)
	configPath := filepath.Join(t.TempDir(), "global.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
	})
	launchRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte("mcp_configs = [\""+configPath+"\"]\n"), 0o644); err != nil {
		t.Fatalf("writing launch.toml: %v", err)
	}
	endpoint := hubCanonicalEndpoint(t, server.Endpoint)
	staleFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(staleFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("writing stale file: %v", err)
	}
	for _, tc := range []struct{ name, path string }{
		{"missing directory", filepath.Join(t.TempDir(), "gone")},
		{"file instead of directory", staleFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storeRoot := startHubOAuthStoreRoot(t)
			seedHubOAuthToken(t, storeRoot, hubStoredTokenRecord(server.URL, endpoint, "config-client", "global-access"))
			client := startHubOAuthRPC(t, hubcore.WebConfig{MCPOAuthStoreRoot: storeRoot, MCPOAuthHTTPClient: httpClient, MCPDiscoveryDir: t.TempDir(), LaunchConfigRoot: launchRoot})
			stale := tc.path
			var overview appwire.SettingsMCPOverview
			if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{CWD: stale}, &overview); err != nil {
				t.Fatalf("evener/mcp/overview: %v", err)
			}
			if overview.Error == "" || len(overview.Servers) != 0 {
				t.Fatalf("stale CWD overview = %+v, want error and no global rows", overview)
			}
			var login appwire.MCPServerOAuthLoginResponse
			assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha", CWD: stale}, &login, appwire.CodeInvalidParams)
			var logout appwire.MCPServerOAuthLogoutResponse
			assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{Name: "alpha", CWD: stale}, &logout, appwire.CodeInvalidParams)
			if got := hubTokenCount(t, storeRoot, endpoint); got != 1 {
				t.Fatalf("global tokens after stale CWD = %d, want 1", got)
			}
		})
	}
}

func TestHubMCPOAuth_OverviewStdioProbeUsesSelectedCWDAndLaunchPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, "bin"), 0o755); err != nil {
		t.Fatalf("MkdirAll project bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "bin", "project-probe"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing project-relative command: %v", err)
	}
	pathDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pathDir, "evener-hub-launch-path-probe"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing launch PATH command: %v", err)
	}
	launchRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte("[env]\nPATH = \""+pathDir+"\"\n"), 0o644); err != nil {
		t.Fatalf("writing launch.toml: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"project-relative": {"command": "./bin/project-probe"},
		"launch-path":      {"command": "evener-hub-launch-path-probe"},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{MCPOAuthStoreRoot: startHubOAuthStoreRoot(t), MCPConfigPath: configPath, MCPDiscoveryDir: t.TempDir(), LaunchConfigRoot: launchRoot})
	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{CWD: projectDir}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	for _, name := range []string{"project-relative", "launch-path"} {
		row, ok := findHubMCPOverviewRow(overview, name)
		if !ok || row.Status != "available" {
			t.Fatalf("row %q = (%+v, ok=%v), want available from selected CWD/launch PATH", name, row, ok)
		}
	}
}

func TestHubMCPOAuth_OverviewEmptyAndInvalidURLNotOAuthEligible(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	storeRoot := startHubOAuthStoreRoot(t)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"empty-url":   {"type": "http", "url": ""},
		"invalid-url": {"type": "http", "url": "ftp://invalid.example.test/mcp"},
		"bad-sse":     {"type": "sse", "url": "not a url"},
	})
	mgr := plugins.NewManager(t.TempDir())
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot: storeRoot,
		MCPConfigPath:     configPath,
		MCPDiscoveryDir:   t.TempDir(),
		LaunchConfigRoot:  t.TempDir(),
		PluginRoot:        mgr.Root,
		PluginManager:     mgr,
	})

	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	rows := make(map[string]appwire.SettingsMCPServerEntry, len(overview.Servers))
	for _, row := range overview.Servers {
		rows[row.Name] = row
	}
	for _, name := range []string{"empty-url", "invalid-url", "bad-sse"} {
		row, ok := rows[name]
		if !ok {
			t.Fatalf("missing row %q in %+v", name, overview.Servers)
		}
		if row.OAuthEligible || row.OAuthState != "" || row.EndpointFingerprint != "" {
			t.Fatalf("row %q = %+v, want OAuthEligible=false and empty OAuthState/EndpointFingerprint", name, row)
		}
	}
}

func TestHubMCPOAuth_OverviewStoredTokenProbeNeedsAuth(t *testing.T) {
	storedRecord := func(t *testing.T, server *hubOAuthTestServer, clientID, accessToken string, granted []string) mcpauth.TokenRecord {
		t.Helper()
		expiry := time.Now().Add(time.Hour)
		return mcpauth.TokenRecord{
			Version:                 1,
			Issuer:                  server.URL,
			Endpoint:                server.Endpoint,
			Resource:                server.Endpoint,
			TokenEndpoint:           server.URL + "/token",
			TokenEndpointAuthMethod: "none",
			ClientID:                clientID,
			ClientSource:            mcpauth.ClientSourceConfig,
			RedirectURI:             mcpauth.DefaultRedirectURI,
			RequestedScopes:         slices.Clone(granted),
			GrantedScopes:           slices.Clone(granted),
			SignInGeneration:        1,
			AccessToken:             accessToken,
			TokenType:               "Bearer",
			Expiry:                  &expiry,
			State:                   mcpauth.TokenStateOK,
		}
	}
	t.Run("client mismatch reports needs_auth", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		server := startHubOAuthTestServer(t, hubOAuthServerOptions{
			allowToken: "stored-access-secret",
			prmScopes:  []string{"read"},
		})
		httpClient := trustHubOAuthServers(t, server.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		seedHubOAuthToken(t, storeRoot, storedRecord(t, server, "config-client", "stored-access-secret", []string{"read"}))
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   server.Endpoint,
				"oauth": map[string]any{"clientId": "different-client"},
			},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		var overview appwire.SettingsMCPOverview
		if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
			t.Fatalf("evener/mcp/overview: %v", err)
		}
		row, ok := findHubMCPOverviewRow(overview, "alpha")
		if !ok {
			t.Fatalf("overview rows = %+v, want alpha", overview.Servers)
		}
		if row.Status != "needs_auth" {
			t.Fatalf("alpha probe status = %q, want needs_auth", row.Status)
		}
		if row.OAuthState == string(mcpauth.AuthStateSignedIn) || row.OAuthState != string(mcpauth.AuthStateNeedsAuth) {
			t.Fatalf("alpha OAuthState = %q, want needs_auth for a stored token that no longer matches the configured client", row.OAuthState)
		}
		if len(row.RequiredScopes) != 0 {
			t.Fatalf("alpha RequiredScopes = %v, want none for a client mismatch", row.RequiredScopes)
		}
	})

	t.Run("plain forbidden passes through as unreachable without needs_auth lockout", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		server := startHubOAuthTestServer(t, hubOAuthServerOptions{
			rejectStatus: http.StatusForbidden,
			prmScopes:    []string{"read"},
		})
		httpClient := trustHubOAuthServers(t, server.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		seedHubOAuthToken(t, storeRoot, storedRecord(t, server, "config-client", "stored-access-secret", []string{"read"}))
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   server.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		var overview appwire.SettingsMCPOverview
		if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
			t.Fatalf("evener/mcp/overview: %v", err)
		}
		row, ok := findHubMCPOverviewRow(overview, "alpha")
		if !ok {
			t.Fatalf("overview rows = %+v, want alpha", overview.Servers)
		}
		if row.Status != "unreachable" {
			t.Fatalf("alpha probe status = %q, want unreachable for plain non-step-up 403", row.Status)
		}
		if row.OAuthState != string(mcpauth.AuthStateSignedIn) {
			t.Fatalf("alpha OAuthState = %q, want signed_in (plain 403 must not lock out token)", row.OAuthState)
		}
		if len(row.RequiredScopes) != 0 {
			t.Fatalf("alpha RequiredScopes = %v, want none for a plain forbidden response", row.RequiredScopes)
		}
		for _, path := range server.RequestPaths() {
			if strings.HasPrefix(path, "/.well-known/") {
				t.Fatalf("plain 403 triggered metadata discovery request %q", path)
			}
		}
	})

	t.Run("insufficient scope pending scopes preserve signed_in grant", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		server := startHubOAuthTestServer(t, hubOAuthServerOptions{
			rejectStatus:      http.StatusForbidden,
			insufficientScope: true,
			challengeScope:    "files:write",
			prmScopes:         []string{"read"},
		})
		httpClient := trustHubOAuthServers(t, server.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		seedHubOAuthToken(t, storeRoot, storedRecord(t, server, "config-client", "stored-access-secret", []string{"read"}))
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   server.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		var overview appwire.SettingsMCPOverview
		if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
			t.Fatalf("evener/mcp/overview: %v", err)
		}
		row, ok := findHubMCPOverviewRow(overview, "alpha")
		if !ok {
			t.Fatalf("overview rows = %+v, want alpha", overview.Servers)
		}
		if row.Status != "needs_auth" {
			t.Fatalf("alpha probe status = %q, want needs_auth", row.Status)
		}
		if row.OAuthState != string(mcpauth.AuthStateSignedIn) {
			t.Fatalf("alpha OAuthState = %q, want signed_in while pending scopes preserve the granted token", row.OAuthState)
		}
		if !slices.Contains(row.RequiredScopes, "files:write") || !slices.Contains(row.GrantedScopes, "read") {
			t.Fatalf("alpha scopes = granted %v required %v, want read granted and files:write required", row.GrantedScopes, row.RequiredScopes)
		}
	})

	t.Run("denied scope sets surface distinctly from grantable pending scopes and StatusForConfig filters mismatch", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		deniedOnly := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read", "files:write"}})
		mixed := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read", "files:write", "notes:write"}})
		mismatch := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, deniedOnly.srv, mixed.srv, mismatch.srv)

		storeRoot := startHubOAuthStoreRoot(t)

		deniedRec := storedRecord(t, deniedOnly, "config-client", "denied-access", []string{"read"})
		deniedRec.RequestedScopes = []string{"read", "files:write"}
		deniedRec.PendingRequiredScopes = []string{"files:write"}
		deniedRec.DeniedScopeSets = [][]string{{"files:write"}}
		seedHubOAuthToken(t, storeRoot, deniedRec)

		mixedRec := storedRecord(t, mixed, "config-client", "mixed-access", []string{"read"})
		mixedRec.RequestedScopes = []string{"read", "files:write"}
		mixedRec.PendingRequiredScopes = []string{"files:write", "notes:write"}
		mixedRec.DeniedScopeSets = [][]string{{"files:write"}}
		seedHubOAuthToken(t, storeRoot, mixedRec)

		mismatchRec := storedRecord(t, mismatch, "other-client", "mismatch-access", []string{"read"})
		seedHubOAuthToken(t, storeRoot, mismatchRec)

		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"denied-only": {"type": "http", "url": deniedOnly.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
			"mixed":       {"type": "http", "url": mixed.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
			"mismatch":    {"type": "http", "url": mismatch.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})

		var overview appwire.SettingsMCPOverview
		if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
			t.Fatalf("evener/mcp/overview: %v", err)
		}
		deniedRow, ok := findHubMCPOverviewRow(overview, "denied-only")
		if !ok {
			t.Fatalf("overview missing denied-only: %+v", overview.Servers)
		}
		if deniedRow.OAuthState != string(mcpauth.AuthStateSignedIn) {
			t.Fatalf("denied-only OAuthState = %q, want signed_in", deniedRow.OAuthState)
		}
		if len(deniedRow.RequiredScopes) != 0 {
			t.Fatalf("denied-only RequiredScopes = %v, want empty (denied scopes must not appear as grantable)", deniedRow.RequiredScopes)
		}
		if !reflect.DeepEqual(deniedRow.DeniedScopeSets, [][]string{{"files:write"}}) {
			t.Fatalf("denied-only DeniedScopeSets = %v, want [[files:write]]", deniedRow.DeniedScopeSets)
		}

		mixedRow, ok := findHubMCPOverviewRow(overview, "mixed")
		if !ok {
			t.Fatalf("overview missing mixed: %+v", overview.Servers)
		}
		if !slices.Equal(mixedRow.RequiredScopes, []string{"notes:write"}) {
			t.Fatalf("mixed RequiredScopes = %v, want [notes:write]", mixedRow.RequiredScopes)
		}
		if !reflect.DeepEqual(mixedRow.DeniedScopeSets, [][]string{{"files:write"}}) {
			t.Fatalf("mixed DeniedScopeSets = %v, want [[files:write]]", mixedRow.DeniedScopeSets)
		}

		mismatchRow, ok := findHubMCPOverviewRow(overview, "mismatch")
		if !ok {
			t.Fatalf("overview missing mismatch: %+v", overview.Servers)
		}
		if mismatchRow.OAuthState != string(mcpauth.AuthStateUnsigned) || mismatchRow.Issuer != "" || len(mismatchRow.GrantedScopes) != 0 {
			t.Fatalf("mismatch row = %+v, want unsigned with empty issuer and granted scopes", mismatchRow)
		}
	})
}

func TestHubMCPOAuth_ResolverScope(t *testing.T) {
	if _, err := exec.LookPath("true"); err != nil {
		t.Skipf("`true` not found on PATH: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	const ambientSecret = "AMBIENT-PLUGIN-URL-SECRET"
	t.Setenv("EVENER_PLUGIN_URL", ambientSecret)

	oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	httpClient := trustHubOAuthServers(t, oauth.srv)

	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(`{"name":"launchfixture","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	pluginMCP := `{"mcpServers":{"remote":{"type":"http","url":"${EVENER_PLUGIN_URL}","oauth":{"clientId":"config-client"}}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(pluginMCP), 0o644); err != nil {
		t.Fatalf("writing plugin MCP config: %v", err)
	}
	launchMCPFile := filepath.Join(t.TempDir(), "launch-mcp.json")
	writeHubMCPConfig(t, launchMCPFile, map[string]map[string]any{
		"file-server": {"type": "http", "url": oauth.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		"stdio-file":  {"command": "true"},
	})
	launchRoot := t.TempDir()
	launchTOML := "plugin_dirs = [\"" + pluginDir + "\"]\n" +
		"mcp_configs = [\"" + launchMCPFile + "\"]\n" +
		"[[mcps]]\nname = \"inline-server\"\ncommand = \"true\"\n" +
		"[env]\nEVENER_PLUGIN_URL = \"" + oauth.Endpoint + "\"\n"
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o644); err != nil {
		t.Fatalf("writing launch.toml: %v", err)
	}

	cliOnlyConfig := filepath.Join(t.TempDir(), "cli-only.json")
	writeHubMCPConfig(t, cliOnlyConfig, map[string]map[string]any{
		"cli-only": {"type": "http", "url": oauth.Endpoint},
	})

	pluginRoot := t.TempDir()
	mgr := plugins.NewManager(pluginRoot)
	var bundledDestinations []string
	for _, name := range []string{"evener-feedback", "coordinator-workflow"} {
		preview, err := mgr.PreviewForLaunch(context.Background(), nil, &[]string{name})
		if err != nil {
			t.Fatalf("PreviewForLaunch(%s): %v", name, err)
		}
		if len(preview.Candidates) != 1 || preview.Candidates[0].Path == "" {
			t.Fatalf("preview candidates for %s = %+v, want the bundled destination", name, preview.Candidates)
		}
		bundledDestinations = append(bundledDestinations, preview.Candidates[0].Path)
	}
	for _, dest := range bundledDestinations {
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			t.Fatalf("bundled destination %s exists before resolution (err=%v)", dest, err)
		}
	}
	installHubTestPlugin(t, mgr, "defaultfixture", true, map[string]map[string]any{
		"installed": {"type": "http", "url": oauth.Endpoint},
	})
	installHubTestPlugin(t, mgr, "disabledfixture", false, map[string]map[string]any{
		"hidden": {"type": "http", "url": oauth.Endpoint},
	})

	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  startHubOAuthStoreRoot(t),
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      filepath.Join(t.TempDir(), "missing-mcp.json"),
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   launchRoot,
		PluginRoot:         pluginRoot,
		PluginManager:      mgr,
	})

	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	if overview.Error != "" {
		t.Fatalf("overview.Error = %q, want empty", overview.Error)
	}
	rows := make(map[string]appwire.SettingsMCPServerEntry, len(overview.Servers))
	for _, row := range overview.Servers {
		rows[row.Name] = row
	}
	for _, name := range []string{"file-server", "stdio-file", "inline-server", "plugin_launchfixture_remote", "plugin_defaultfixture_installed"} {
		if _, ok := rows[name]; !ok {
			t.Fatalf("overview rows = %+v, want %q", overview.Servers, name)
		}
	}
	if _, ok := rows["cli-only"]; ok {
		t.Fatalf("overview resolved a server only present in an unreferenced CLI-only file: %+v", overview.Servers)
	}
	if _, ok := rows["plugin_disabledfixture_hidden"]; ok {
		t.Fatalf("overview resolved an installed default-off plugin: %+v", overview.Servers)
	}
	pluginRow := rows["plugin_launchfixture_remote"]
	if pluginRow.Status != "available" || !pluginRow.OAuthEligible || pluginRow.EndpointFingerprint == "" {
		t.Fatalf("plugin row = %+v, want available eligible row resolved from launch env URL", pluginRow)
	}
	if pluginRow.EndpointFingerprint != mcpauth.EndpointFingerprint(oauth.Endpoint, &mcpauth.Config{ClientID: "config-client"}) {
		t.Fatalf("plugin row fingerprint = %q, want the launch-env endpoint fingerprint", pluginRow.EndpointFingerprint)
	}
	fileRow := rows["file-server"]
	if fileRow.Status != "available" || fileRow.OAuthState != string(mcpauth.AuthStateUnsigned) {
		t.Fatalf("file-server row = %+v, want available unsigned", fileRow)
	}

	// Login resolves the same launch-config and plugin servers and refuses
	// ineligible or unknown names.
	var pluginLogin appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
		Name:                        "plugin_launchfixture_remote",
		ExpectedEndpointFingerprint: pluginRow.EndpointFingerprint,
	}, &pluginLogin); err != nil {
		t.Fatalf("plugin login: %v", err)
	}
	if pluginLogin.AuthURL == "" || pluginLogin.Issuer != oauth.URL || pluginLogin.Resource != oauth.Endpoint {
		t.Fatalf("plugin login = %+v, want auth URL for launch-env endpoint", pluginLogin)
	}
	if query := hubAuthorizeQuery(t, pluginLogin.AuthURL); query.Get("client_id") != "config-client" {
		t.Fatalf("plugin login authorize client_id = %q, want config-client", query.Get("client_id"))
	}
	var fileLogin appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
		Name:                        "file-server",
		ExpectedEndpointFingerprint: fileRow.EndpointFingerprint,
	}, &fileLogin); err != nil {
		t.Fatalf("file-server login: %v", err)
	}
	if fileLogin.AuthURL == "" {
		t.Fatalf("file-server login = %+v, want auth URL", fileLogin)
	}
	for _, name := range []string{"inline-server", "stdio-file", "cli-only", "plugin_disabledfixture_hidden"} {
		var refused appwire.MCPServerOAuthLoginResponse
		err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: name}, &refused)
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("login %q error = %v, want InvalidParams refusal", name, err)
		}
	}
	rawOverview, _ := json.Marshal(overview)
	if strings.Contains(string(rawOverview), ambientSecret) {
		t.Fatalf("overview response leaked hub ambient secret: %s", rawOverview)
	}
	for _, dest := range bundledDestinations {
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			t.Fatalf("read-only preview materialized bundled plugin destination %s (err=%v)", dest, err)
		}
		if _, err := os.Stat(dest + ".conflict"); !os.IsNotExist(err) {
			t.Fatalf("read-only preview moved a destination to %s.conflict (err=%v)", dest, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(pluginRoot, "bundled")); err == nil {
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".stage-") {
				t.Fatalf("read-only preview left a materialized bundled entry %q in %s", entry.Name(), pluginRoot)
			}
		}
	}
}

func TestHubMCPOAuth_OverviewRelativeCWDResolvesProjectServers(t *testing.T) {
	// Not parallel: t.Chdir mutates process-wide working directory.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll project config dir: %v", err)
	}
	writeHubMCPConfig(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
		"project-relative": {"type": "stdio", "command": "true"},
	})
	subdir := filepath.Join(projectDir, "sub")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatalf("MkdirAll project subdir: %v", err)
	}
	t.Chdir(subdir)

	launchRoot := t.TempDir()
	approveProjectMCP(t, launchRoot, projectDir)
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot: startHubOAuthStoreRoot(t),
		MCPDiscoveryDir:   t.TempDir(),
		LaunchConfigRoot:  launchRoot,
	})
	var relative, absolute appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{CWD: "."}, &relative); err != nil {
		t.Fatalf("overview relative CWD: %v", err)
	}
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{CWD: projectDir}, &absolute); err != nil {
		t.Fatalf("overview absolute CWD: %v", err)
	}
	for label, overview := range map[string]appwire.SettingsMCPOverview{"relative": relative, "absolute": absolute} {
		row, ok := findHubMCPOverviewRow(overview, "project-relative")
		if !ok || row.Status != "available" {
			t.Fatalf("%s CWD overview row = (%+v, ok=%v), want available project-relative", label, row, ok)
		}
	}
}

func TestHubMCPOAuth_LogoutRefusesMalformedLaunchConfig(t *testing.T) {
	for name, malformed := range map[string]func(launchconfig.Paths) string{
		"global":                         func(p launchconfig.Paths) string { return p.Global },
		"project settings in user state": func(p launchconfig.Paths) string { return p.LegacyProject },
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("EVENER_NO_USER_SKILLS", "")
			server := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
			endpoint := hubCanonicalEndpoint(t, server.Endpoint)
			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeHubMCPConfig(t, configPath, map[string]map[string]any{
				"alpha": {"type": "http", "url": endpoint, "oauth": map[string]any{"clientId": "config-client"}},
			})
			launchRoot, projectDir := t.TempDir(), t.TempDir()
			paths, err := launchconfig.PathsFor(launchRoot, projectDir)
			if err != nil {
				t.Fatal(err)
			}
			writeMCPConfigLayer(t, malformed(paths), "broken = [")
			storeRoot := startHubOAuthStoreRoot(t)
			seedHubOAuthToken(t, storeRoot, hubStoredTokenRecord(server.URL, endpoint, "config-client", "global-access"))
			client := startHubOAuthRPC(t, hubcore.WebConfig{
				MCPOAuthStoreRoot:  storeRoot,
				MCPOAuthHTTPClient: trustHubOAuthServers(t, server.srv),
				MCPConfigPath:      configPath,
				MCPDiscoveryDir:    projectDir,
				LaunchConfigRoot:   launchRoot,
			})

			var resp appwire.MCPServerOAuthLogoutResponse
			assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{Name: "alpha"}, &resp, appwire.CodeInvalidParams)
			if got := hubTokenCount(t, storeRoot, endpoint); got != 1 {
				t.Fatalf("tokens after refused malformed-launch logout = %d, want 1", got)
			}
			var overview appwire.SettingsMCPOverview
			if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
				t.Fatalf("overview with malformed launch config: %v", err)
			}
			if row, ok := findHubMCPOverviewRow(overview, "alpha"); !ok || row.Name != "alpha" {
				t.Fatalf("overview with malformed launch config = %+v, want partial alpha row", overview)
			}
			if overview.Error == "" {
				t.Fatal("overview with malformed launch config returned no diagnostic")
			}
		})
	}
}

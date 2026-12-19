package hub

import (
	"context"
	"encoding/json"
	"errors"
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
	trustHubOAuthServers(t, openServer.srv, signedServer.srv, gatedServer.srv)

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
			trustHubOAuthServers(t, server.srv)
			storeRoot := startHubOAuthStoreRoot(t)
			endpoint := hubCanonicalEndpoint(t, server.Endpoint)
			tc.corrupt(t, storeRoot, server.URL, endpoint)

			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeHubMCPConfig(t, configPath, map[string]map[string]any{
				"alpha": {"type": "http", "url": server.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
			})
			client := startHubOAuthRPC(t, hubcore.WebConfig{
				MCPOAuthStoreRoot: storeRoot,
				MCPConfigPath:     configPath,
				MCPDiscoveryDir:   t.TempDir(),
				LaunchConfigRoot:  t.TempDir(),
			})

			var overview appwire.SettingsMCPOverview
			if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
				t.Fatalf("evener/mcp/overview: %v", err)
			}
			row, ok := findHubMCPOverviewRow(overview, "alpha")
			if !ok {
				t.Fatalf("alpha row missing from overview: %+v", overview.Servers)
			}
			if !row.OAuthEligible || row.EndpointFingerprint == "" || !row.OAuthNeedsReset {
				t.Fatalf("alpha row before reset = %+v, want OAuthEligible=true, EndpointFingerprint!=empty, OAuthNeedsReset=true", row)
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
				ExpectedEndpointFingerprint: row.EndpointFingerprint,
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
		trustHubOAuthServers(t, server.srv)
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
			MCPOAuthStoreRoot: storeRoot,
			MCPConfigPath:     configPath,
			MCPDiscoveryDir:   t.TempDir(),
			LaunchConfigRoot:  t.TempDir(),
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
		trustHubOAuthServers(t, server.srv)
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
			MCPOAuthStoreRoot: storeRoot,
			MCPConfigPath:     configPath,
			MCPDiscoveryDir:   t.TempDir(),
			LaunchConfigRoot:  t.TempDir(),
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
		trustHubOAuthServers(t, server.srv)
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
			MCPOAuthStoreRoot: storeRoot,
			MCPConfigPath:     configPath,
			MCPDiscoveryDir:   t.TempDir(),
			LaunchConfigRoot:  t.TempDir(),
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
		trustHubOAuthServers(t, deniedOnly.srv, mixed.srv, mismatch.srv)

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
			MCPOAuthStoreRoot: storeRoot,
			MCPConfigPath:     configPath,
			MCPDiscoveryDir:   t.TempDir(),
			LaunchConfigRoot:  t.TempDir(),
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
	trustHubOAuthServers(t, oauth.srv)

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
	skipPluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(skipPluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating skipped plugin dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skipPluginDir, ".claude-plugin", "plugin.json"), []byte(`{"name":"skipfixture","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatalf("writing skipped plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skipPluginDir, ".mcp.json"), []byte(`{"mcpServers":{"hidden":{"type":"http","url":"`+oauth.Endpoint+`"}}}`), 0o644); err != nil {
		t.Fatalf("writing skipped plugin MCP config: %v", err)
	}

	launchMCPFile := filepath.Join(t.TempDir(), "launch-mcp.json")
	writeHubMCPConfig(t, launchMCPFile, map[string]map[string]any{
		"file-server": {"type": "http", "url": oauth.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		"stdio-file":  {"command": "true"},
	})
	launchRoot := t.TempDir()
	launchTOML := "plugin_dirs = [\"" + pluginDir + "\", \"" + skipPluginDir + "\"]\n" +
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
	selected := []string{"launchfixture", "evener-feedback", "coordinator-workflow"}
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
	previousOverrides := mcpOverviewLaunchOverrides
	mcpOverviewLaunchOverrides = func() launchconfig.Layer {
		return launchconfig.Layer{EnabledPlugins: &selected}
	}
	t.Cleanup(func() { mcpOverviewLaunchOverrides = previousOverrides })

	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot: startHubOAuthStoreRoot(t),
		MCPConfigPath:     filepath.Join(t.TempDir(), "missing-mcp.json"),
		MCPDiscoveryDir:   t.TempDir(),
		LaunchConfigRoot:  launchRoot,
		PluginRoot:        pluginRoot,
		PluginManager:     mgr,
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
	for _, name := range []string{"file-server", "stdio-file", "inline-server", "plugin_launchfixture_remote"} {
		if _, ok := rows[name]; !ok {
			t.Fatalf("overview rows = %+v, want %q", overview.Servers, name)
		}
	}
	if _, ok := rows["cli-only"]; ok {
		t.Fatalf("overview resolved a server only present in an unreferenced CLI-only file: %+v", overview.Servers)
	}
	if _, ok := rows["plugin_skipfixture_hidden"]; ok {
		t.Fatalf("overview resolved an explicit-dir plugin excluded by enabled_plugins selection: %+v", overview.Servers)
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
	for _, name := range []string{"inline-server", "stdio-file", "cli-only", "plugin_skipfixture_hidden"} {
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

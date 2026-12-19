package mcpconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestExplicitDiscoveryTolerantOAuthOmitsUnavailableFields(t *testing.T) {
	const missingPort = "EVENER_TEST_TOLERANT_OAUTH_PORT"
	t.Setenv(missingPort, "")

	writeConfig := func(t *testing.T, servers map[string]map[string]any) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "mcp.json")
		data, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			t.Fatalf("marshaling config: %v", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("writing config: %v", err)
		}
		return path
	}

	endpointURL := "https://tolerant-oauth.example.test/mcp"
	servers := map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  endpointURL,
			"oauth": map[string]any{
				"clientId":     "config-client",
				"clientSecret": "config-secret",
				"redirectUri":  "http://127.0.0.1:${" + missingPort + "}/callback",
			},
		},
	}
	path := writeConfig(t, servers)

	if _, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, StrictDiscovery); err == nil {
		t.Fatal("strict discovery accepted an unavailable OAuth redirect variable")
	}

	configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, TolerantOAuthDiscovery)
	if err != nil {
		t.Fatalf("tolerant discovery: %v", err)
	}
	if len(configs) != 1 {
		t.Fatalf("configs = %+v, want one server", configs)
	}
	oauth := configs[0].OAuth
	if oauth == nil {
		t.Fatal("OAuth config is nil, want configured client credentials retained")
	}
	if oauth.ClientID != "config-client" || oauth.ClientSecret != "config-secret" {
		t.Fatalf("OAuth client credentials = %+v, want literal values retained", oauth)
	}
	if oauth.RedirectURI != "" {
		t.Fatalf("OAuth.RedirectURI = %q, want omitted", oauth.RedirectURI)
	}

	t.Run("endpoint URL remains strict", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  "https://${" + missingPort + "}.example.test/mcp",
			},
		})
		if _, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, TolerantOAuthDiscovery); err == nil {
			t.Fatal("tolerant discovery accepted an unavailable endpoint variable")
		}
	})

	t.Run("client secret omitted with unavailable client id", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  endpointURL,
				"oauth": map[string]any{
					"clientId":     "${" + missingPort + "}",
					"clientSecret": "config-secret",
				},
			},
		})
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, TolerantOAuthDiscovery)
		if err != nil {
			t.Fatalf("tolerant discovery: %v", err)
		}
		if len(configs) != 1 || configs[0].OAuth == nil || configs[0].OAuth.ClientID != "" || configs[0].OAuth.ClientSecret != "" {
			t.Fatalf("OAuth = %+v, want unavailable client id and dependent secret omitted", configs)
		}
	})

}

func TestLogoutDiscoveryRetainsUnresolvedEndpointsAndSkipsUnrelatedFields(t *testing.T) {
	const (
		missingPort = "EVENER_TEST_LOGOUT_DISCOVERY_PORT"
		missingURL  = "EVENER_TEST_LOGOUT_DISCOVERY_URL"
	)
	t.Setenv(missingPort, "")
	t.Setenv(missingURL, "")
	if err := os.Unsetenv(missingPort); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingPort, err)
	}
	if err := os.Unsetenv(missingURL); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingURL, err)
	}

	writeConfig := func(t *testing.T, servers map[string]map[string]any) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "mcp.json")
		data, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			t.Fatalf("marshaling config: %v", err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatalf("writing config: %v", err)
		}
		return path
	}

	t.Run("omits unavailable sign-in fields and skips command fields", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  "https://logout-discovery.example.test/mcp",
				"oauth": map[string]any{
					"clientId":     "config-client",
					"clientSecret": "config-secret",
					"redirectUri":  "http://127.0.0.1:${" + missingPort + "}/callback",
				},
			},
			"unrelated": {
				"type":    "stdio",
				"command": "$(echo leaked-command)",
				"args":    []string{"$(echo leaked-arg)"},
				"env":     map[string]string{"TOKEN": "$(echo leaked-env)"},
			},
		})
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
		}
		byName := map[string]ServerConfig{}
		for _, cfg := range configs {
			byName[cfg.Name] = cfg
		}
		alpha, ok := byName["alpha"]
		if !ok {
			t.Fatalf("configs = %+v, want alpha", configs)
		}
		if alpha.EndpointUnresolved || alpha.URL != "https://logout-discovery.example.test/mcp" {
			t.Fatalf("alpha URL = %+v, want resolved literal endpoint", alpha)
		}
		if alpha.OAuth == nil || alpha.OAuth.ClientID != "config-client" || alpha.OAuth.ClientSecret != "config-secret" || alpha.OAuth.RedirectURI != "" {
			t.Fatalf("alpha OAuth = %+v, want literal credentials and omitted unavailable redirect", alpha.OAuth)
		}
		unrelated, ok := byName["unrelated"]
		if !ok {
			t.Fatalf("configs = %+v, want unrelated retained without evaluating commands", configs)
		}
		if unrelated.Command != "" || len(unrelated.Args) != 0 || len(unrelated.Env) != 0 {
			t.Fatalf("unrelated = %+v, want command fields left unevaluated", unrelated)
		}
	})

	t.Run("retains an unresolved endpoint declaration", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  "https://${" + missingURL + "}.example.test/mcp",
				"oauth": map[string]any{
					"clientId": "$(echo leaked-client)",
				},
			},
		})
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
		}
		if len(configs) != 1 || configs[0].Name != "alpha" || !configs[0].EndpointUnresolved || configs[0].OAuthEligible() {
			t.Fatalf("configs = %+v, want alpha retained as unresolved endpoint", configs)
		}
		if configs[0].OAuth == nil || configs[0].OAuth.ClientID != "" {
			t.Fatalf("OAuth = %+v, want command-expression client ID omitted", configs[0].OAuth)
		}
	})
}

func TestParseServerMapUntrustedWithLaunchEnvModeKeepsEndpointStrict(t *testing.T) {
	const missing = "EVENER_TEST_PLUGIN_LOGOUT_ENDPOINT"
	t.Setenv(missing, "")
	if err := os.Unsetenv(missing); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missing, err)
	}
	servers := map[string]json.RawMessage{
		"alpha": json.RawMessage(`{"type":"http","url":"https://${` + missing + `}.example.test/mcp","oauth":{"clientId":"client","redirectUri":"http://127.0.0.1:${` + missing + `}/callback"}}`),
	}
	if _, err := ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, LogoutDiscovery); err == nil {
		t.Fatal("plugin logout discovery accepted an unavailable endpoint variable")
	}
	servers["alpha"] = json.RawMessage(`{"type":"http","url":"https://plugin-logout.example.test/mcp","oauth":{"clientId":"client","redirectUri":"http://127.0.0.1:${` + missing + `}/callback"}}`)
	configs, err := ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("plugin logout discovery: %v", err)
	}
	if len(configs) != 1 || configs[0].OAuth == nil || configs[0].OAuth.ClientID != "client" || configs[0].OAuth.RedirectURI != "" {
		t.Fatalf("configs = %+v, want unavailable callback omitted and literal endpoint retained", configs)
	}
}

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

	t.Run("placeholder value omitted from OAuth field", func(t *testing.T) {
		path := writeConfig(t, servers)
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, map[string]string{
			missingPort: UnavailableEnvPlaceholder,
		}, TolerantOAuthDiscovery)
		if err != nil {
			t.Fatalf("tolerant discovery: %v", err)
		}
		if len(configs) != 1 || configs[0].OAuth == nil || configs[0].OAuth.RedirectURI != "" {
			t.Fatalf("OAuth = %+v, want placeholder-bearing redirect URI omitted", configs)
		}
	})
}

package mcpconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLogoutDiscoveryIgnoresInvalidSignInFields(t *testing.T) {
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
				"clientId":          "config-client",
				"clientSecret":      "config-secret",
				"redirectUri":       "not a valid redirect uri",
				"clientMetadataUrl": "not a valid metadata url",
				"scopes":            []string{"bad scope"},
			},
		},
	}
	path := writeConfig(t, servers)

	if _, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, StrictDiscovery); err == nil {
		t.Fatal("strict discovery accepted invalid OAuth sign-in fields")
	}

	configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("logout discovery: %v", err)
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
	if oauth.ClientMetadataURL != "" || len(oauth.Scopes) != 0 {
		t.Fatalf("OAuth = %+v, want ignored metadata URL and scopes", oauth)
	}

	t.Run("endpoint URL stays unresolved only in logout discovery", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  "https://${" + missingPort + "}.example.test/mcp",
			},
		})
		if _, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, StrictDiscovery); err == nil {
			t.Fatal("strict discovery accepted an unavailable endpoint variable")
		}
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
		}
		if len(configs) != 1 || !configs[0].EndpointUnresolved || configs[0].URL != "" {
			t.Fatalf("configs = %+v, want one unresolved endpoint declaration", configs)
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
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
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

	t.Run("retains a malformed endpoint declaration", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  "https://${EVENER_TEST_UNTERMINATED_ENDPOINT.example.test/mcp",
			},
		})
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
		}
		if len(configs) != 1 || configs[0].Name != "alpha" || !configs[0].EndpointUnresolved || configs[0].URL != "" {
			t.Fatalf("configs = %+v, want alpha retained as unresolved endpoint", configs)
		}
	})

	t.Run("retains declaration with incompatible OAuth shape", func(t *testing.T) {
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type":    "http",
				"url":     "https://logout-discovery-incompatible.example.test/mcp",
				"headers": map[string]any{"Authorization": "Bearer static"},
				"oauth":   map[string]any{"clientId": "client"},
			},
		})
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
		}
		if len(configs) != 1 || configs[0].Name != "alpha" || !configs[0].EndpointUnresolved {
			t.Fatalf("configs = %+v, want incompatible declaration retained as unresolved", configs)
		}
	})

	t.Run("valid endpoint stays eligible with malformed optional credential", func(t *testing.T) {
		const endpointURL = "https://logout-discovery-valid.example.test/mcp"
		path := writeConfig(t, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  endpointURL,
				"oauth": map[string]any{
					"clientId": "prefix-${EVENER_TEST_UNTERMINATED_CREDENTIAL",
				},
			},
		})
		configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
		if err != nil {
			t.Fatalf("logout discovery: %v", err)
		}
		if len(configs) != 1 || configs[0].Name != "alpha" || configs[0].EndpointUnresolved || configs[0].URL != endpointURL {
			t.Fatalf("configs = %+v, want alpha retained with resolved endpoint", configs)
		}
		if configs[0].OAuth == nil || configs[0].OAuth.ClientID != "" {
			t.Fatalf("OAuth = %+v, want malformed optional credential omitted", configs[0].OAuth)
		}
	})
}

func TestPluginLogoutDiscoveryRetainsUnresolvedEndpoint(t *testing.T) {
	const missing = "EVENER_TEST_PLUGIN_LOGOUT_ENDPOINT"
	t.Setenv(missing, "")
	if err := os.Unsetenv(missing); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missing, err)
	}
	servers := map[string]json.RawMessage{
		"alpha": json.RawMessage(`{"type":"http","url":"https://${` + missing + `}.example.test/mcp","oauth":{"clientId":"client","redirectUri":"http://127.0.0.1:${` + missing + `}/callback"}}`),
	}
	if _, err := ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, StrictDiscovery); err == nil {
		t.Fatal("strict plugin discovery accepted an unavailable endpoint variable")
	}
	configs, err := ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("plugin logout discovery: %v", err)
	}
	if len(configs) != 1 || configs[0].Name != "alpha" || !configs[0].EndpointUnresolved || configs[0].URL != "" {
		t.Fatalf("configs = %+v, want unresolved plugin endpoint retained", configs)
	}
	if configs[0].OAuth == nil || configs[0].OAuth.ClientID != "client" || configs[0].OAuth.RedirectURI != "" {
		t.Fatalf("OAuth = %+v, want literal client ID and ignored redirect", configs[0].OAuth)
	}
	servers["alpha"] = json.RawMessage(`{"type":"http","url":"https://plugin-logout.example.test/mcp","oauth":{"clientId":"client","redirectUri":"http://127.0.0.1:${` + missing + `}/callback"}}`)
	configs, err = ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("plugin logout discovery: %v", err)
	}
	if len(configs) != 1 || configs[0].OAuth == nil || configs[0].OAuth.ClientID != "client" || configs[0].OAuth.RedirectURI != "" {
		t.Fatalf("configs = %+v, want unavailable callback omitted and literal endpoint retained", configs)
	}
}

func TestLogoutDiscoveryRetainsUndecodableEntryAndValidSibling(t *testing.T) {
	servers := map[string]json.RawMessage{
		"alpha": json.RawMessage(`{"type":"http","url":123}`),
		"beta":  json.RawMessage(`{"type":"http","url":"https://logout-sibling.example.test/mcp"}`),
	}
	if _, err := ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, StrictDiscovery); err == nil {
		t.Fatal("strict discovery accepted an entry with a non-string URL")
	}
	configs, err := ParseServerMapUntrustedWithLaunchEnvMode(servers, ".mcp.json", nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("logout discovery: %v", err)
	}
	if len(configs) != 2 {
		t.Fatalf("configs = %+v, want undecodable alpha and valid beta", configs)
	}
	byName := map[string]ServerConfig{}
	for _, cfg := range configs {
		byName[cfg.Name] = cfg
	}
	if alpha, ok := byName["alpha"]; !ok || !alpha.EndpointUnresolved {
		t.Fatalf("alpha = %+v, ok=%v; want unresolved declaration retained", alpha, ok)
	}
	if beta, ok := byName["beta"]; !ok || beta.EndpointUnresolved || beta.URL != "https://logout-sibling.example.test/mcp" {
		t.Fatalf("beta = %+v, ok=%v; want valid sibling retained", beta, ok)
	}

	authorizedConfigs, authorized, warnings := parseServerMapAuthorized(servers, "global", func(string, json.RawMessage) (func(string) (string, error), bool) {
		return expandEnvVars, true
	}, LogoutDiscovery, true)
	if len(authorizedConfigs) != 2 || len(warnings) == 0 {
		t.Fatalf("authorized configs = %+v, warnings = %v; want both entries and a decode warning", authorizedConfigs, warnings)
	}
	byName = map[string]ServerConfig{}
	for _, cfg := range authorizedConfigs {
		byName[cfg.Name] = cfg
	}
	if alpha, ok := byName["alpha"]; !ok || !alpha.EndpointUnresolved || authorized["alpha"] {
		t.Fatalf("alpha = %+v, ok=%v, authorized=%v; want unresolved and not authorized", alpha, ok, authorized["alpha"])
	}
	if beta, ok := byName["beta"]; !ok || beta.EndpointUnresolved || beta.URL != "https://logout-sibling.example.test/mcp" || !authorized["beta"] {
		t.Fatalf("beta = %+v, ok=%v, authorized=%v; want valid authorized sibling", beta, ok, authorized["beta"])
	}
}

func TestLogoutDiscoveryDefersTrustedURLCommandUntilWinnerResolution(t *testing.T) {
	const endpointURL = "https://logout-deferred-command.example.test/mcp"
	marker := filepath.Join(t.TempDir(), "trusted-url-command-ran")
	data, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"alpha": map[string]any{
				"type": "http",
				"url":  "$(touch " + marker + "; printf %s " + endpointURL + ")",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshaling config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	configs, err := DiscoverExplicitWithLaunchEnvMode([]string{path}, nil, nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("logout discovery: %v", err)
	}
	if len(configs) != 1 || !configs[0].EndpointUnresolved || configs[0].URL != "" || configs[0].LogoutURLRaw == "" || !configs[0].LogoutURLTrusted {
		t.Fatalf("configs = %+v, want deferred trusted endpoint", configs)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("logout discovery executed a URL command before winner resolution: marker stat err = %v", err)
	}

	ResolveDeferredLogoutURL(&configs[0], nil)
	if configs[0].EndpointUnresolved || configs[0].URL != endpointURL {
		t.Fatalf("resolved config = %+v, want endpoint %q", configs[0], endpointURL)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("winner URL command did not run: %v", err)
	}

	untrustedMarker := filepath.Join(t.TempDir(), "untrusted-url-command-ran")
	untrusted := json.RawMessage(`{"type":"http","url":"$(touch ` + untrustedMarker + `; printf %s ` + endpointURL + `)"}`)
	configs, err = ParseServerMapUntrustedWithLaunchEnvMode(map[string]json.RawMessage{"alpha": untrusted}, ".mcp.json", nil, LogoutDiscovery)
	if err != nil {
		t.Fatalf("untrusted logout discovery: %v", err)
	}
	if len(configs) != 1 || !configs[0].EndpointUnresolved || configs[0].LogoutURLTrusted {
		t.Fatalf("configs = %+v, want deferred untrusted endpoint", configs)
	}
	ResolveDeferredLogoutURL(&configs[0], nil)
	if !configs[0].EndpointUnresolved || configs[0].URL != "" {
		t.Fatalf("untrusted config = %+v, want endpoint left unresolved", configs[0])
	}
	if _, err := os.Stat(untrustedMarker); !os.IsNotExist(err) {
		t.Fatalf("untrusted URL command executed: marker stat err = %v", err)
	}
}

package plugin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/mcpconfig"
)

func TestDiscoverPluginMCPConfigsLogoutInlineDecodeFailureShadowsFile(t *testing.T) {
	pluginDir := t.TempDir()
	pluginDir, err := filepath.EvalSymlinks(pluginDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"),
		[]byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://plugin-file.example.test/mcp"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	inline := json.RawMessage(`{"alpha":{"type":"http","url":123}}`)

	strictConfigs, _, err := discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, inline, "plug", nil, mcpconfig.StrictDiscovery)
	if err != nil {
		t.Fatalf("strict discovery: %v", err)
	}
	if len(strictConfigs) != 1 || strictConfigs[0].Name != "plugin_plug_alpha" ||
		strictConfigs[0].URL != "https://plugin-file.example.test/mcp" || strictConfigs[0].EndpointUnresolved {
		t.Fatalf("strict configs = %+v, want lower .mcp.json entry after skipped inline layer", strictConfigs)
	}

	logoutConfigs, _, err := discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, inline, "plug", nil, mcpconfig.LogoutDiscovery)
	if err != nil {
		t.Fatalf("logout discovery: %v", err)
	}
	if len(logoutConfigs) != 1 || logoutConfigs[0].Name != "plugin_plug_alpha" || !logoutConfigs[0].EndpointUnresolved {
		t.Fatalf("logout configs = %+v, want undecodable inline override retained unresolved", logoutConfigs)
	}
}

func TestDiscoverPluginMCPConfigsLogoutFileDecodeFailureErrors(t *testing.T) {
	t.Run("malformed .mcp.json", func(t *testing.T) {
		pluginDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
			t.Fatal(err)
		}
		strictConfigs, warnings, err := discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, nil, "plug", nil, mcpconfig.StrictDiscovery)
		if err != nil || len(strictConfigs) != 0 || len(warnings) != 1 {
			t.Fatalf("strict = (%+v, %v, %v), want skipped layer with one warning", strictConfigs, warnings, err)
		}
		if _, _, err := discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, nil, "plug", nil, mcpconfig.LogoutDiscovery); !errors.Is(err, ErrLogoutMCPConfig) {
			t.Fatalf("logout error = %v, want ErrLogoutMCPConfig", err)
		}
	})

	t.Run("malformed inline manifest", func(t *testing.T) {
		pluginDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"),
			[]byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://plugin-file.example.test/mcp"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		inline := json.RawMessage(`"not-an-object"`)
		strictConfigs, warnings, err := discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, inline, "plug", nil, mcpconfig.StrictDiscovery)
		if err != nil || len(strictConfigs) != 1 || len(warnings) != 1 {
			t.Fatalf("strict = (%+v, %v, %v), want lower file layer with one warning", strictConfigs, warnings, err)
		}
		if _, _, err := discoverPluginMCPConfigsWithLaunchEnvMode(pluginDir, inline, "plug", nil, mcpconfig.LogoutDiscovery); !errors.Is(err, ErrLogoutMCPConfig) {
			t.Fatalf("logout error = %v, want ErrLogoutMCPConfig", err)
		}
	})
}

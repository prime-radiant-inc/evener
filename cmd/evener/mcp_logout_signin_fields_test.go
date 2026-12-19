package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
)

func TestMCPLogoutNamedServerWithUnsetPartialRedirectURIPort(t *testing.T) {
	const missingPort = "EVENER_TEST_UNSET_MCP_CALLBACK_PORT"
	t.Setenv(missingPort, "")
	if err := os.Unsetenv(missingPort); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingPort, err)
	}

	endpointURL := "https://logout-partial-redirect.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	issuer := "https://issuer.example.test"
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

	for _, source := range []string{"explicit mcp-config", "global config"} {
		t.Run(source, func(t *testing.T) {
			configHome := t.TempDir()
			args := []string{"logout", "--dir", t.TempDir()}
			switch source {
			case "explicit mcp-config":
				configPath := filepath.Join(t.TempDir(), "mcp.json")
				writeMCPConfigFile(t, configPath, servers)
				args = append(args, "--mcp-config", configPath)
			case "global config":
				t.Setenv("XDG_CONFIG_HOME", configHome)
				t.Setenv("EVENER_NO_USER_SKILLS", "")
				writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), servers)
			}
			stateDir := filepath.Join(t.TempDir(), "state")
			storeRoot := filepath.Join(stateDir, "mcp-oauth")
			seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)
			args = append(args, "--state-dir", stateDir, "alpha")

			var stdout, stderr bytes.Buffer
			if err := runMCP(args, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
			}
			if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
				t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
			}
			store, err := mcpauth.OpenStore(storeRoot)
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
				t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
			}
			if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
				t.Fatalf("challenge after logout found=%t, err=%v; want none", found, err)
			}
		})
	}
}

func TestMCPLogoutPluginServerWithUnsetCallbackPort(t *testing.T) {
	const missingPort = "EVENER_TEST_UNSET_PLUGIN_CALLBACK_PORT"
	t.Setenv(missingPort, "")
	if err := os.Unsetenv(missingPort); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingPort, err)
	}
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())

	endpointURL := "https://logout-plugin-redirect.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	issuer := "https://issuer.example.test"
	pluginDir := writeMCPExplicitPlugin(t, "plug", map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  endpointURL,
			"oauth": map[string]any{
				"clientId":     "plugin-client",
				"clientSecret": "plugin-secret",
				"redirectUri":  "http://127.0.0.1:${" + missingPort + "}/callback",
			},
		},
	})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--plugin-root", t.TempDir(), "--plugin-dir", pluginDir,
		"--enabled-plugins=plug", "plugin_plug_alpha",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
	}
	if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
		t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
		t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
	}
	if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
		t.Fatalf("challenge after logout found=%t, err=%v; want none", found, err)
	}
}

func TestMCPLogoutDoesNotExecuteConfigCommandExpressions(t *testing.T) {
	endpointURL := "https://logout-command-expr.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	issuer := "https://issuer.example.test"
	marker := filepath.Join(t.TempDir(), "command-ran")
	commandExpr := "$(touch " + marker + ")"
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  endpointURL,
			"oauth": map[string]any{
				"clientId":     "config-client",
				"clientSecret": commandExpr,
			},
		},
		"unrelated": {
			"type":    "stdio",
			"command": commandExpr,
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--mcp-config", configPath, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
	}
	if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
		t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("logout executed a config command expression: marker stat err = %v", err)
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
		t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
	}
}

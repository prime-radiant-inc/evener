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

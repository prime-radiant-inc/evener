package main

import (
	"bytes"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
)

func TestMCPLoginAndLogoutSelectExactServerNameWithTrailingSpace(t *testing.T) {
	// Not parallel: injects the test TLS CA into http.DefaultTransport and sets env vars.
	const (
		exactName   = "Google Drive "
		siblingName = "Google Drive"
	)
	exactServer := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	siblingServer := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	trustMCPTestServers(t, exactServer, siblingServer)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		exactName: {
			"type":  "http",
			"url":   exactServer.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
		siblingName: {
			"type":  "http",
			"url":   siblingServer.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})
	workDir := t.TempDir()

	for _, tc := range []struct {
		name     string
		selected *mcpOAuthTestServer
		sibling  *mcpOAuthTestServer
	}{
		{name: exactName, selected: exactServer, sibling: siblingServer},
		{name: siblingName, selected: siblingServer, sibling: exactServer},
	} {
		t.Run("login "+strconv.Quote(tc.name), func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "state")
			var stdout, stderr bytes.Buffer
			err := runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser", tc.name,
			}, strings.NewReader(""), &stdout, &stderr)
			if err == nil {
				t.Fatal("login with EOF stdin succeeded, want clean failure after authorize fields")
			}
			fields := parseMCPFields(t, stdout.String())
			authURL, parseErr := url.Parse(fields["authorize_url"])
			if parseErr != nil {
				t.Fatalf("parse authorize_url %q: %v (stdout=%q stderr=%q)", fields["authorize_url"], parseErr, stdout.String(), stderr.String())
			}
			if got, want := authURL.Query().Get("resource"), mcpCanonicalEndpoint(t, tc.selected.Endpoint); got != want {
				t.Fatalf("login selected resource %q for %q, want exact server %q", got, tc.name, want)
			}
		})

		t.Run("logout "+strconv.Quote(tc.name), func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), "state")
			storeRoot := filepath.Join(stateDir, "mcp-oauth")
			const issuer = "https://issuer.example.test"
			selectedEndpoint := mcpCanonicalEndpoint(t, tc.selected.Endpoint)
			siblingEndpoint := mcpCanonicalEndpoint(t, tc.sibling.Endpoint)
			seedMCPTokenChallengeClient(t, storeRoot, issuer, selectedEndpoint)
			seedMCPTokenChallengeClient(t, storeRoot, issuer, siblingEndpoint)

			var stdout, stderr bytes.Buffer
			if err := runMCP([]string{
				"logout", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, tc.name,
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
			if tokens, err := store.ListTokens(selectedEndpoint); err != nil || len(tokens) != 0 {
				t.Fatalf("selected tokens after logout = %+v, err = %v; want none", tokens, err)
			}
			if _, found, err := store.LoadChallenge(selectedEndpoint); err != nil || found {
				t.Fatalf("selected challenge after logout found=%t, err=%v; want none", found, err)
			}
			if tokens, err := store.ListTokens(siblingEndpoint); err != nil || len(tokens) != 1 {
				t.Fatalf("sibling tokens after logout = %+v, err = %v; want preserved", tokens, err)
			}
			if _, found, err := store.LoadChallenge(siblingEndpoint); err != nil || !found {
				t.Fatalf("sibling challenge after logout found=%t, err=%v; want preserved", found, err)
			}
		})
	}
}

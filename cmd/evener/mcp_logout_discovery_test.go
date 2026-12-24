package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
)

func TestMCPLogoutIgnoresInvalidSignInFieldsAndUsesConfiguredClientSecret(t *testing.T) {
	// Not parallel: injects the test TLS CA into http.DefaultTransport.
	const (
		clientID     = "config-client"
		clientSecret = "config-client-secret-for-revocation"
		refreshToken = "stored-revocation-refresh-secret"
	)
	oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{})
	trustMCPTestServers(t, oauth)
	endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  oauth.Endpoint,
			"oauth": map[string]any{
				"clientId":          clientID,
				"clientSecret":      clientSecret,
				"redirectUri":       "http://not-loopback.example.test/callback",
				"clientMetadataUrl": "http://insecure.example.test/metadata.json",
				"scopes":            []string{"bad scope"},
			},
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	record := mcpTestTokenRecord(oauth.URL, endpoint)
	record.ClientID = clientID
	record.ClientSource = mcpauth.ClientSourceConfig
	record.RefreshToken = refreshToken
	record.RevocationEndpoint = oauth.URL + "/revoke"
	record.RevocationAuthMethod = "client_secret_basic"
	seedMCPTokenRecord(t, storeRoot, record)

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
	if strings.TrimSpace(stderr.String()) != "" {
		t.Fatalf("logout stderr = %q, want no revocation warning", stderr.String())
	}
	requests := oauth.RequestsFor("/revoke")
	if len(requests) != 1 {
		t.Fatalf("revocation requests = %d, want 1", len(requests))
	}
	req := &http.Request{Header: requests[0].Header}
	gotID, gotSecret, ok := req.BasicAuth()
	if !ok || gotID != clientID || gotSecret != clientSecret {
		t.Fatalf("revocation BasicAuth = (%q, %q, ok=%v), want (%q, %q, true)", gotID, gotSecret, ok, clientID, clientSecret)
	}
	if got := requests[0].Form.Get("token"); got != refreshToken {
		t.Fatalf("revocation token = %q, want stored refresh token", got)
	}
	output := stdout.String() + stderr.String()
	for _, secret := range []string{clientSecret, refreshToken} {
		if strings.Contains(output, secret) {
			t.Fatalf("logout output leaked secret %q:\n%s", secret, output)
		}
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
		t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
	}
}

func TestMCPLogoutRefusesPluginManifestUnresolvedEndpointShadowingLowerLayer(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	const missingEnv = "EVENER_TEST_UNSET_PLUGIN_MANIFEST_ENDPOINT"
	t.Setenv(missingEnv, "")
	if err := os.Unsetenv(missingEnv); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingEnv, err)
	}
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())

	lowerEndpointURL := "https://logout-shadowed-plugin.example.test/mcp"
	lowerEndpoint := mcpCanonicalEndpoint(t, lowerEndpointURL)
	issuer := "https://issuer.example.test"
	pluginDir := filepath.Join(t.TempDir(), "plug")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin manifest directory: %v", err)
	}
	manifest, err := json.Marshal(map[string]any{
		"name":    "plug",
		"version": "1.0.0",
		"mcpServers": map[string]any{
			"alpha": map[string]any{
				"type": "http",
				"url":  "https://${" + missingEnv + "}.example.test/mcp",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshaling plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	writeMCPConfigFile(t, filepath.Join(pluginDir, ".mcp.json"), map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   lowerEndpointURL,
			"oauth": map[string]any{"clientId": "plugin-client", "clientSecret": "plugin-secret"},
		},
	})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, lowerEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--plugin-root", t.TempDir(), "--plugin-dir", pluginDir,
		"--enabled-plugins=plug", "plugin_plug_alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted plugin manifest server with unresolved endpoint shadowing .mcp.json: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(lowerEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("lower-layer tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(lowerEndpoint); err != nil || !found {
		t.Fatalf("lower-layer challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutProjectServerWrongJSONTypeShadowingGlobal(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	globalEndpointURL := "https://logout-wrong-type-global.example.test/mcp"
	globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)
	writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   globalEndpointURL,
			"oauth": map[string]any{"clientId": "global-client", "clientSecret": "global-secret"},
		},
	})

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll project config dir: %v", err)
	}
	projectBody := []byte(`{"mcpServers":{
		"alpha":{"type":"http","url":123},
		"beta":{"type":"http","url":"https://logout-project-sibling.example.test/mcp"}
	}}`)
	if err := os.WriteFile(filepath.Join(projectDir, ".evener", "mcp.json"), projectBody, 0o600); err != nil {
		t.Fatalf("writing project mcp.json: %v", err)
	}
	approveProjectMCP(t, projectDir)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", projectDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted shadowing project server with wrong JSON type: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("global tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(globalEndpoint); err != nil || !found {
		t.Fatalf("global challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutMalformedProjectConfigFails(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	globalEndpointURL := "https://logout-malformed-project-global.example.test/mcp"
	globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)
	writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   globalEndpointURL,
			"oauth": map[string]any{"clientId": "global-client", "clientSecret": "global-secret"},
		},
	})

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll project config dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".evener", "mcp.json"), []byte(`{invalid`), 0o600); err != nil {
		t.Fatalf("writing project mcp.json: %v", err)
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", projectDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted malformed project config: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("global tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(globalEndpoint); err != nil || !found {
		t.Fatalf("global challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutPluginInlineDecodeFailurePreservesPrecedence(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	lowerEndpointURL := "https://logout-shadowed-plugin-wrong-type.example.test/mcp"
	lowerEndpoint := mcpCanonicalEndpoint(t, lowerEndpointURL)
	issuer := "https://issuer.example.test"
	pluginDir := filepath.Join(t.TempDir(), "plug")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin manifest directory: %v", err)
	}
	manifest, err := json.Marshal(map[string]any{
		"name":    "plug",
		"version": "1.0.0",
		"mcpServers": map[string]any{
			"alpha": map[string]any{"type": "http", "url": 123},
		},
	})
	if err != nil {
		t.Fatalf("marshaling plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	writeMCPConfigFile(t, filepath.Join(pluginDir, ".mcp.json"), map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   lowerEndpointURL,
			"oauth": map[string]any{"clientId": "plugin-client", "clientSecret": "plugin-secret"},
		},
	})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, lowerEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--plugin-root", t.TempDir(), "--plugin-dir", pluginDir,
		"--enabled-plugins=plug", "plugin_plug_alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted plugin inline override with wrong JSON type: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(lowerEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("lower-layer tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(lowerEndpoint); err != nil || !found {
		t.Fatalf("lower-layer challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

// The unreadable file could hold the declaration that overrides the global server,
// so a named logout must not delete the global server's credentials. Bulk logout
// names no server and removes everything regardless.
func TestMCPLogoutUnusableProjectSettingsRefusesOnlyNamedLogout(t *testing.T) {
	launchRoot, configHome, projectDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	const endpointURL = "https://logout-unusable-settings.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
		"alpha": {"type": "http", "url": endpointURL},
	})
	paths, err := launchconfig.PathsFor(launchRoot, projectDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.LegacyProject), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.LegacyProject, []byte("broken = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)
	logout := func(target string) error {
		var stdout, stderr bytes.Buffer
		return runMCP([]string{"logout", "--dir", projectDir, "--state-dir", stateDir, target}, strings.NewReader(""), &stdout, &stderr)
	}
	tokenCount := func() int {
		t.Helper()
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatal(err)
		}
		tokens, err := store.ListTokens(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		return len(tokens)
	}

	if err := logout("alpha"); err == nil || tokenCount() != 1 {
		t.Fatalf("named logout error = %v, tokens = %d, want it refused and the token kept", err, tokenCount())
	}
	if err := logout("--all"); err != nil || tokenCount() != 0 {
		t.Fatalf("bulk logout error = %v, tokens = %d, want every token removed", err, tokenCount())
	}
}

func TestMCPLogoutPluginInlineMalformedManifestFails(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	lowerEndpointURL := "https://logout-malformed-inline-plugin.example.test/mcp"
	lowerEndpoint := mcpCanonicalEndpoint(t, lowerEndpointURL)
	issuer := "https://issuer.example.test"
	pluginDir := filepath.Join(t.TempDir(), "plug")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin manifest directory: %v", err)
	}
	manifest := []byte(`{"name":"plug","version":"1.0.0","mcpServers":"not-an-object"}`)
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	writeMCPConfigFile(t, filepath.Join(pluginDir, ".mcp.json"), map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   lowerEndpointURL,
			"oauth": map[string]any{"clientId": "plugin-client", "clientSecret": "plugin-secret"},
		},
	})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, lowerEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--plugin-root", t.TempDir(), "--plugin-dir", pluginDir,
		"--enabled-plugins=plug", "plugin_plug_alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted malformed plugin inline manifest: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(lowerEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("lower-layer tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(lowerEndpoint); err != nil || !found {
		t.Fatalf("lower-layer challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutPluginManifestServerSkipsMalformedLowerConfig(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())
	const endpointURL = "https://logout-plugin-manifest-server.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	issuer := "https://issuer.example.test"
	pluginDir := filepath.Join(t.TempDir(), "plug")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin manifest directory: %v", err)
	}
	manifest, err := json.Marshal(map[string]any{
		"name":    "plug",
		"version": "1.0.0",
		"mcpServers": map[string]any{
			"alpha": map[string]any{
				"type":  "http",
				"url":   endpointURL,
				"oauth": map[string]any{"clientId": "plugin-client", "clientSecret": "plugin-secret"},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshaling plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
		t.Fatalf("writing malformed plugin .mcp.json: %v", err)
	}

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

func TestMCPLogoutPluginMalformedLowerConfigRefusesTargetMissingFromManifest(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())
	const lowerEndpointURL = "https://logout-malformed-lower-plugin.example.test/mcp"
	lowerEndpoint := mcpCanonicalEndpoint(t, lowerEndpointURL)
	issuer := "https://issuer.example.test"
	pluginDir := filepath.Join(t.TempDir(), "plug")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin manifest directory: %v", err)
	}
	manifest, err := json.Marshal(map[string]any{
		"name":    "plug",
		"version": "1.0.0",
		"mcpServers": map[string]any{
			"beta": map[string]any{"type": "http", "url": "https://logout-plugin-manifest-sibling.example.test/mcp"},
		},
	})
	if err != nil {
		t.Fatalf("marshaling plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
		t.Fatalf("writing malformed plugin .mcp.json: %v", err)
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, lowerEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--plugin-root", t.TempDir(), "--plugin-dir", pluginDir,
		"--enabled-plugins=plug", "plugin_plug_alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted malformed lower plugin config that could define target: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(lowerEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(lowerEndpoint); err != nil || !found {
		t.Fatalf("challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutNamedServerProjectRootStates(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	writeGlobal := func(t *testing.T, endpointURL string) string {
		t.Helper()
		configHome := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", configHome)
		writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
			"alpha": {"type": "http", "url": endpointURL},
		})
		return configHome
	}

	t.Run("inconclusive project root refuses and preserves global credentials", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permission bits")
		}
		const globalEndpointURL = "https://logout-inconclusive-global.example.test/mcp"
		writeGlobal(t, globalEndpointURL)
		globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)

		checkout := t.TempDir()
		gittest.Run(t, checkout, "init", "-q")
		writeMCPConfigFile(t, filepath.Join(checkout, ".evener", "mcp.json"), map[string]map[string]any{
			"alpha": {"type": "http", "url": "https://logout-inconclusive-project.example.test/mcp"},
		})
		if err := os.Chmod(checkout, 0); err != nil {
			t.Fatalf("Chmod checkout: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(checkout, 0o700) })
		if _, err := os.Stat(filepath.Join(checkout, ".git")); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Skipf("checkout remained inspectable under mode 000: %v", err)
		}

		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

		var stdout, stderr bytes.Buffer
		err := runMCP([]string{
			"logout", "--dir", checkout, "--state-dir", stateDir, "alpha",
		}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatalf("logout accepted inconclusive project root: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("logout error = %T %v, want configuration *mcpauth.AuthError", err, err)
		}
		if strings.Contains(stdout.String(), "deleted=true") {
			t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("global tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
		}
	})

	t.Run("confirmed non-repository allows logout", func(t *testing.T) {
		const globalEndpointURL = "https://logout-nonrepo-global.example.test/mcp"
		writeGlobal(t, globalEndpointURL)
		globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir, "alpha",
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
		if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("global tokens after logout = %+v, err = %v; want none", tokens, err)
		}
	})
}

func TestMCPLogoutPluginDecodeFailuresAreScopedToRequestedServer(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	t.Run("disabled malformed plugin does not block global server logout", func(t *testing.T) {
		const globalEndpointURL = "https://logout-disabled-plugin-global.example.test/mcp"
		configHome := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", configHome)
		writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
			"alpha": {"type": "http", "url": globalEndpointURL},
		})
		globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)

		pluginRoot := t.TempDir()
		mgr := plugins.NewManager(pluginRoot)
		pluginDir := installMCPTestPlugin(t, mgr, "broken", false, map[string]map[string]any{
			"alpha": {"type": "http", "url": "https://logout-disabled-plugin-shadow.example.test/mcp"},
		})
		if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
			t.Fatalf("writing malformed plugin MCP config: %v", err)
		}

		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "alpha",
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
		if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("global tokens after logout = %+v, err = %v; want none", tokens, err)
		}
	})

	t.Run("plugin server requiring malformed decode refuses", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		pluginRoot := t.TempDir()
		mgr := plugins.NewManager(pluginRoot)
		const pluginEndpointURL = "https://logout-malformed-plugin-server.example.test/mcp"
		pluginDir := installMCPTestPlugin(t, mgr, "plug", true, map[string]map[string]any{
			"alpha": {"type": "http", "url": pluginEndpointURL},
		})
		if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
			t.Fatalf("writing malformed plugin MCP config: %v", err)
		}
		endpoint := mcpCanonicalEndpoint(t, pluginEndpointURL)
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "plugin_plug_alpha",
		}, strings.NewReader(""), &stdout, &stderr); err == nil {
			t.Fatalf("logout accepted plugin server requiring malformed decode: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "deleted=true") {
			t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
		}
	})
}

func TestMCPLogoutResolvesTrustedConfigURLCommandOnlyForTarget(t *testing.T) {
	const (
		issuer   = "https://issuer.example.test"
		betaURL  = "https://logout-unrelated-command-url.example.test/mcp"
		alphaURL = "https://logout-command-url.example.test/mcp"
	)
	endpoint := mcpCanonicalEndpoint(t, alphaURL)
	for _, source := range []string{"explicit mcp-config", "global config"} {
		t.Run(source, func(t *testing.T) {
			t.Setenv("EVENER_NO_USER_SKILLS", "")
			t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
			configHome := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", configHome)

			targetMarker := filepath.Join(t.TempDir(), "target-command-ran")
			unrelatedMarker := filepath.Join(t.TempDir(), "unrelated-command-ran")
			servers := map[string]map[string]any{
				"alpha": {
					"type": "http",
					"url":  "$(touch " + targetMarker + "; printf %s " + alphaURL + ")",
				},
				"beta": {
					"type": "http",
					"url":  "$(touch " + unrelatedMarker + "; printf %s " + betaURL + ")",
				},
			}
			args := []string{"logout", "--dir", t.TempDir()}
			switch source {
			case "explicit mcp-config":
				configPath := filepath.Join(t.TempDir(), "mcp.json")
				writeMCPConfigFile(t, configPath, servers)
				args = append(args, "--mcp-config", configPath)
			case "global config":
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
			if _, err := os.Stat(targetMarker); err != nil {
				t.Fatalf("trusted target URL command did not run: %v", err)
			}
			if _, err := os.Stat(unrelatedMarker); !os.IsNotExist(err) {
				t.Fatalf("logout executed an unrelated server URL command: marker stat err = %v", err)
			}
			store, err := mcpauth.OpenStore(storeRoot)
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
				t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
			}
		})
	}
}

func TestMCPLogoutRefusesUntrustedCommandURL(t *testing.T) {
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const (
		issuer      = "https://issuer.example.test"
		endpointURL = "https://logout-project-command-url.example.test/mcp"
	)
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	marker := filepath.Join(t.TempDir(), "project-command-ran")
	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	writeMCPConfigFile(t, filepath.Join(projectDir, ".evener", "mcp.json"), map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  "$(touch " + marker + "; printf %s " + endpointURL + ")",
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", projectDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted untrusted project command URL: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("logout executed an untrusted project URL command: marker stat err = %v", err)
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(endpoint); err != nil || !found {
		t.Fatalf("challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutRefusesUnresolvableTrustedCommandURL(t *testing.T) {
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const (
		issuer      = "https://issuer.example.test"
		endpointURL = "https://logout-unresolvable-command-url.example.test/mcp"
	)
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  "$(exit 1)",
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--mcp-config", configPath, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted unresolvable trusted URL command: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(endpoint); err != nil || !found {
		t.Fatalf("challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutMalformedProjectConfigHonorsExplicitOverride(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)

	newMalformedProject := func(t *testing.T) string {
		t.Helper()
		projectDir := t.TempDir()
		gittest.Run(t, projectDir, "init", "-q")
		if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
			t.Fatalf("MkdirAll project config dir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(projectDir, ".evener", "mcp.json"), []byte(`{invalid`), 0o600); err != nil {
			t.Fatalf("writing malformed project mcp.json: %v", err)
		}
		return projectDir
	}

	t.Run("explicit mcp-config target succeeds", func(t *testing.T) {
		const endpointURL = "https://logout-malformed-project-explicit.example.test/mcp"
		endpoint := mcpCanonicalEndpoint(t, endpointURL)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   endpointURL,
				"oauth": map[string]any{"clientId": "explicit-client", "clientSecret": "explicit-secret"},
			},
		})
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", newMalformedProject(t), "--state-dir", stateDir,
			"--mcp-config", configPath, "alpha",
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
	})

	t.Run("global target still refuses", func(t *testing.T) {
		const endpointURL = "https://logout-malformed-project-global-refuse.example.test/mcp"
		endpoint := mcpCanonicalEndpoint(t, endpointURL)
		writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   endpointURL,
				"oauth": map[string]any{"clientId": "global-client", "clientSecret": "global-secret"},
			},
		})
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", newMalformedProject(t), "--state-dir", stateDir, "alpha",
		}, strings.NewReader(""), &stdout, &stderr); err == nil {
			t.Fatalf("logout accepted malformed project config shadowing global: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "deleted=true") {
			t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("global tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
		}
		if _, found, err := store.LoadChallenge(endpoint); err != nil || !found {
			t.Fatalf("global challenge after failed logout found=%t, err=%v; want preserved", found, err)
		}
	})
}

func TestMCPLogoutPluginSelectionScopesDecodeFailures(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	t.Run("disabled malformed duplicate does not veto selected copy", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		const endpointURL = "https://logout-duplicate-selected.example.test/mcp"
		endpoint := mcpCanonicalEndpoint(t, endpointURL)

		pluginRoot := t.TempDir()
		mgr := plugins.NewManager(pluginRoot)
		duplicateDir := installMCPTestPlugin(t, mgr, "plug", false, map[string]map[string]any{
			"alpha": {"type": "http", "url": "https://logout-duplicate-shadowed.example.test/mcp"},
		})
		if err := os.WriteFile(filepath.Join(duplicateDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
			t.Fatalf("writing malformed duplicate plugin MCP config: %v", err)
		}
		selectedDir := filepath.Join(t.TempDir(), "plug")
		if err := os.MkdirAll(filepath.Join(selectedDir, ".claude-plugin"), 0o755); err != nil {
			t.Fatalf("creating selected plugin manifest dir: %v", err)
		}
		manifest, err := json.Marshal(map[string]any{"name": "plug", "version": "1.0.0"})
		if err != nil {
			t.Fatalf("marshaling selected plugin manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(selectedDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
			t.Fatalf("writing selected plugin manifest: %v", err)
		}
		writeMCPConfigFile(t, filepath.Join(selectedDir, ".mcp.json"), map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   endpointURL,
				"oauth": map[string]any{"clientId": "plugin-client", "clientSecret": "plugin-secret"},
			},
		})

		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "--plugin-dir", selectedDir,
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
	})

	t.Run("unrelated enabled malformed plugin does not veto global server", func(t *testing.T) {
		configHome := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", configHome)
		const endpointURL = "https://logout-unrelated-plugin-global.example.test/mcp"
		endpoint := mcpCanonicalEndpoint(t, endpointURL)
		writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   endpointURL,
				"oauth": map[string]any{"clientId": "global-client", "clientSecret": "global-secret"},
			},
		})

		pluginRoot := t.TempDir()
		mgr := plugins.NewManager(pluginRoot)
		otherDir := installMCPTestPlugin(t, mgr, "other", true, map[string]map[string]any{
			"alpha": {"type": "http", "url": "https://logout-unrelated-shadow.example.test/mcp"},
		})
		if err := os.WriteFile(filepath.Join(otherDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
			t.Fatalf("writing malformed unrelated plugin MCP config: %v", err)
		}

		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "--enabled-plugins=other", "alpha",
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
	})

	t.Run("malformed selected plugin owning target still refuses", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		const endpointURL = "https://logout-malformed-selected-plugin.example.test/mcp"
		endpoint := mcpCanonicalEndpoint(t, endpointURL)
		pluginRoot := t.TempDir()
		mgr := plugins.NewManager(pluginRoot)
		pluginDir := installMCPTestPlugin(t, mgr, "plug", true, map[string]map[string]any{
			"alpha": {"type": "http", "url": endpointURL},
		})
		if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(`{invalid`), 0o644); err != nil {
			t.Fatalf("writing malformed selected plugin MCP config: %v", err)
		}
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "plugin_plug_alpha",
		}, strings.NewReader(""), &stdout, &stderr); err == nil {
			t.Fatalf("logout accepted malformed selected plugin owning target: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "deleted=true") {
			t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
		}
		if _, found, err := store.LoadChallenge(endpoint); err != nil || !found {
			t.Fatalf("challenge after failed logout found=%t, err=%v; want preserved", found, err)
		}
	})
}

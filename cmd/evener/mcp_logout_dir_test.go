package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
)

func TestMCPLoginRejectsStaleExplicitDirBeforeOpeningStore(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	globalConfig := filepath.Join(t.TempDir(), "global-mcp.json")
	writeMCPConfigFile(t, globalConfig, map[string]map[string]any{
		"alpha": {"type": "http", "url": oauth.Endpoint, "oauth": map[string]any{"clientId": "config-client", "scopes": []string{"read"}}},
	})
	launchRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"),
		[]byte(fmt.Sprintf("mcp_configs = [%q]\n", globalConfig)), 0o644); err != nil {
		t.Fatalf("writing launch config: %v", err)
	}
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

	stateDir := filepath.Join(t.TempDir(), "state")
	staleDir := filepath.Join(t.TempDir(), "does-not-exist")
	var stdout, stderr bytes.Buffer
	err := runMCP([]string{
		"login", "--dir", staleDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatalf("login with stale --dir succeeded (stdout=%q stderr=%q)", stdout.String(), stderr.String())
	}
	authErr, ok := errors.AsType[*mcpauth.AuthError](err)
	if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
		t.Fatalf("login error = %T %v, want configuration *mcpauth.AuthError", err, err)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "mcp-oauth")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("login created credential store for stale --dir: stat err=%v", statErr)
	}
}

func TestMCPLogoutNamedServerRejectsStaleExplicitDir(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	globalConfig := filepath.Join(t.TempDir(), "global-mcp.json")
	writeMCPConfigFile(t, globalConfig, map[string]map[string]any{
		"alpha": {"type": "http", "url": oauth.Endpoint},
	})
	launchRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"),
		[]byte(fmt.Sprintf("mcp_configs = [%q]\n", globalConfig)), 0o644); err != nil {
		t.Fatalf("writing launch config: %v", err)
	}
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)
	record := mcpTestTokenRecord(oauth.URL, endpoint)
	record.AccessToken = "global-access-secret"
	seedMCPTokenRecord(t, storeRoot, record)

	staleDir := filepath.Join(t.TempDir(), "does-not-exist")
	var stdout, stderr bytes.Buffer
	err := runMCP([]string{
		"logout", "--dir", staleDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatalf("named logout with stale --dir succeeded (stdout=%q stderr=%q)", stdout.String(), stderr.String())
	}
	authErr, ok := errors.AsType[*mcpauth.AuthError](err)
	if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
		t.Fatalf("logout error = %T %v, want configuration *mcpauth.AuthError", err, err)
	}

	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	records, err := store.ListTokens(endpoint)
	if err != nil || len(records) != 1 || records[0].AccessToken != "global-access-secret" {
		t.Fatalf("stored records after stale --dir logout = %+v, err = %v; want preserved global credentials", records, err)
	}
}

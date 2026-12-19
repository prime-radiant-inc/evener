package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPStatusReportsReachabilityWhenOAuthStoreUnavailable(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	anonymous := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	static := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	static.acceptToken("static-header-secret")
	trustMCPTestServers(t, anonymous, static)

	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(stateDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("creating unopenable store state path: %v", err)
	}

	t.Run("all OAuth servers", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"anonymous": {"type": "http", "url": anonymous.Endpoint},
		})
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		rows, _ := parseMCPStatusOutput(t, stdout.String())
		row := rows["anonymous"]
		if row["transport"] != "http" || row["status"] != "available" || row["oauth"] != "error" || row["error"] != "status_unreadable" {
			t.Fatalf("anonymous row = %v, want reachable http with unreadable OAuth status\nstdout=%s", row, stdout.String())
		}
		if !strings.Contains(stderr.String(), "warning=anonymous:") {
			t.Fatalf("stderr = %q, want warning reporting unreadable OAuth state", stderr.String())
		}
	})

	t.Run("mixed OAuth and static servers", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"anonymous": {"type": "http", "url": anonymous.Endpoint},
			"static": {
				"type":    "http",
				"url":     static.Endpoint,
				"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
			},
		})
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		rows, _ := parseMCPStatusOutput(t, stdout.String())
		oauthRow := rows["anonymous"]
		if oauthRow["status"] != "available" || oauthRow["oauth"] != "error" || oauthRow["error"] != "status_unreadable" {
			t.Fatalf("anonymous row = %v, want available with unreadable OAuth status\nstdout=%s", oauthRow, stdout.String())
		}
		staticRow := rows["static"]
		if staticRow["status"] != "available" || staticRow["oauth"] != "none" {
			t.Fatalf("static row = %v, want available with oauth=none\nstdout=%s", staticRow, stdout.String())
		}
	})
}

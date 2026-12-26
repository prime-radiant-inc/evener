package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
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

func TestMCPStatusReadOnlyInitializedStore(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	anonymous := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	authRequired := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	trustMCPTestServers(t, anonymous, authRequired)

	if os.Geteuid() == 0 {
		t.Skip("root writes into a mode-0500 directory")
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	if _, err := mcpauth.OpenStore(storeRoot); err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	locksDir := filepath.Join(storeRoot, "locks")
	if err := os.Chmod(locksDir, 0o500); err != nil {
		t.Fatalf("Chmod locksDir 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locksDir, 0o700) })
	probe := filepath.Join(locksDir, "write-probe")
	if f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_ = f.Close()
		_ = os.Remove(probe)
		t.Skip("host permits writes into a mode-0500 directory")
	}
	if _, err := mcpauth.OpenStore(storeRoot); err != nil {
		t.Fatalf("OpenStore on initialized read-only layout: %v", err)
	}

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"anonymous":     {"type": "http", "url": anonymous.Endpoint},
		"auth_required": {"type": "http", "url": authRequired.Endpoint},
	})
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if rows["anonymous"]["status"] != "available" {
		t.Fatalf("anonymous row = %v, want available despite read-only challenge state\nstdout=%s\nstderr=%s", rows["anonymous"], stdout.String(), stderr.String())
	}
	if rows["auth_required"]["status"] != "unreachable" {
		t.Fatalf("auth_required row = %v, want unreachable with surfaced store error\nstdout=%s\nstderr=%s", rows["auth_required"], stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "challenge generation could not be read") {
		t.Fatalf("stderr = %q, want the challenge-state store error surfaced for the OAuth challenge", stderr.String())
	}
	if strings.Contains(stderr.String(), storeRoot) {
		t.Fatalf("stderr leaked the credential store path: %q", stderr.String())
	}
}

func TestMCPStatusStoreFailureCases(t *testing.T) {
	// Not parallel: rows inject TLS CA into http.DefaultTransport.
	tests := []struct {
		name  string
		setup func(t *testing.T) (stateDir string, servers map[string]map[string]any, want map[string]map[string]string, wantStderr []string)
	}{
		{
			name: "all OAuth servers",
			setup: func(t *testing.T) (string, map[string]map[string]any, map[string]map[string]string, []string) {
				anonymous := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
				trustMCPTestServers(t, anonymous)

				stateDir := filepath.Join(t.TempDir(), "state")
				if err := os.WriteFile(stateDir, []byte("not a directory"), 0o600); err != nil {
					t.Fatalf("creating unopenable store state path: %v", err)
				}
				return stateDir, map[string]map[string]any{
						"anonymous": {"type": "http", "url": anonymous.Endpoint},
					}, map[string]map[string]string{
						"anonymous": {"transport": "http", "status": "available", "oauth": "error", "error": "status_unreadable"},
					}, []string{"warning=anonymous:"}
			},
		},
		{
			name: "mixed OAuth and static servers",
			setup: func(t *testing.T) (string, map[string]map[string]any, map[string]map[string]string, []string) {
				anonymous := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
				static := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
				static.acceptToken("static-header-secret")
				trustMCPTestServers(t, anonymous, static)

				stateDir := filepath.Join(t.TempDir(), "state")
				if err := os.WriteFile(stateDir, []byte("not a directory"), 0o600); err != nil {
					t.Fatalf("creating unopenable store state path: %v", err)
				}
				return stateDir, map[string]map[string]any{
						"anonymous": {"type": "http", "url": anonymous.Endpoint},
						"static": {
							"type":    "http",
							"url":     static.Endpoint,
							"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
						},
					}, map[string]map[string]string{
						"anonymous": {"status": "available", "oauth": "error", "error": "status_unreadable"},
						"static":    {"status": "available", "oauth": "none"},
					}, nil
			},
		},
		{
			name: "read-only store with mixed OAuth and static servers",
			setup: func(t *testing.T) (string, map[string]map[string]any, map[string]map[string]string, []string) {
				static := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
				static.acceptToken("static-header-secret")
				trustMCPTestServers(t, static)
				stateDir := makeReadOnlyStoreStateDir(t)
				closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				oauthURL := closed.URL + "/mcp"
				closed.Close()

				return stateDir, map[string]map[string]any{
						"static": {
							"type":    "http",
							"url":     static.Endpoint,
							"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
						},
						"oauth": {"type": "http", "url": oauthURL},
					}, map[string]map[string]string{
						"static": {"status": "available", "oauth": "none"},
						"oauth":  {"transport": "http", "oauth": "error", "error": "status_unreadable"},
					}, []string{"warning=oauth:"}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, servers, want, wantStderr := tc.setup(t)
			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeMCPConfigFile(t, configPath, servers)
			var stdout, stderr bytes.Buffer
			if err := runMCP([]string{
				"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
			}, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
			}
			rows, _ := parseMCPStatusOutput(t, stdout.String())
			for name, wantFields := range want {
				row, ok := rows[name]
				if !ok {
					t.Errorf("missing server %q in status output\nstdout=%s", name, stdout.String())
					continue
				}
				for field, wantValue := range wantFields {
					if row[field] != wantValue {
						t.Errorf("%s %s = %q, want %q\nrow=%v\nstdout=%s", name, field, row[field], wantValue, row, stdout.String())
					}
				}
			}
			for _, wantToken := range wantStderr {
				if !strings.Contains(stderr.String(), wantToken) {
					t.Errorf("stderr = %q, want %q", stderr.String(), wantToken)
				}
			}
		})
	}
}

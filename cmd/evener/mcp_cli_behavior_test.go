package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/internal/mcpresolve"
)

func TestMCPCLIConfigOverridesLaunchInlineServer(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	const (
		procOnlyVar = "EVENER_TEST_CLI_OVERRIDE_PROC"
		launchVar   = "EVENER_TEST_CLI_OVERRIDE_LAUNCH"
	)
	t.Setenv(procOnlyVar, "proc-segment")
	t.Setenv(launchVar, "wrong-process-segment")
	launchRoot := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)
	launchTOML := "[env]\n" +
		launchVar + ` = "launch-segment"` + "\n" +
		"[[mcps]]\nname = \"shared\"\ncommand = \"/bin/launch-stdio\"\nargs = [\"--from-launch\"]\n"
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
		t.Fatalf("WriteFile launch.toml: %v", err)
	}
	cliConfig := filepath.Join(t.TempDir(), "cli.json")
	writeMCPConfigFile(t, cliConfig, map[string]map[string]any{
		"shared": {"type": "http", "url": "https://cli.example.invalid/${" + procOnlyVar + "}/${" + launchVar + "}/mcp"},
	})

	var opts mcpCommonOptions
	opts.dir = t.TempDir()
	opts.pluginRoot = t.TempDir()
	opts.mcpConfigs.Set(cliConfig)
	result, err := opts.resolveConfigs(context.Background(), opts.dir)
	if err != nil {
		t.Fatalf("resolveConfigs: %v", err)
	}
	cfg, ok := mcpresolve.Find(result.Configs, "shared")
	if !ok {
		t.Fatalf("resolved configs missing shared server: %+v", result.Configs)
	}
	if cfg.Type != "http" || cfg.URL != "https://cli.example.invalid/proc-segment/launch-segment/mcp" {
		t.Fatalf("shared server = %+v, want the CLI --mcp-config HTTP definition", cfg)
	}
}

func newCLIMultiIssuerReauthServer(t *testing.T, advertiseBoth bool) (srv *httptest.Server, endpoint, issuerA, issuerB string) {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep := server.URL + "/mcp"
		issA := server.URL + "/issuer-a"
		issB := server.URL + "/issuer-b"
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/prm", scope="files:read"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			issuers := []string{issA}
			if advertiseBoth {
				issuers = []string{issA, issB}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              ep,
				"authorization_servers": issuers,
				"scopes_supported":      []string{"files:read"},
			})
		case "/.well-known/oauth-authorization-server/issuer-a":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issA,
				"authorization_endpoint":           issA + "/authorize",
				"token_endpoint":                   issA + "/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		case "/.well-known/oauth-authorization-server/issuer-b":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issB,
				"authorization_endpoint":           issB + "/authorize",
				"token_endpoint":                   issB + "/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, server.URL + "/mcp", server.URL + "/issuer-a", server.URL + "/issuer-b"
}

func TestMCPErrorSanitizationPreservesSafeStoreAndConfigDiagnostics(t *testing.T) {
	// Not parallel: subtests run runMCP which reads process env / XDG_CONFIG_HOME.
	t.Run("loose lock file during OpenStore preserves mode and entry name without store root", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		if _, err := mcpauth.OpenStore(storeRoot); err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		looseLock := filepath.Join(storeRoot, "locks", "loose.lock")
		if err := os.WriteFile(looseLock, nil, 0o600); err != nil {
			t.Fatalf("WriteFile loose.lock: %v", err)
		}
		if err := os.Chmod(looseLock, 0o644); err != nil {
			t.Fatalf("Chmod loose.lock: %v", err)
		}
		closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		endpointURL := closed.URL + "/mcp"
		closed.Close()
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"oauth": {"type": "http", "url": endpointURL},
		})

		var stdout, stderr bytes.Buffer
		err := runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		rows, _ := parseMCPStatusOutput(t, stdout.String())
		if rows["oauth"]["oauth"] != "error" || rows["oauth"]["error"] != "status_unreadable" {
			t.Fatalf("oauth row = %v, want oauth=error error=status_unreadable\nstdout=%s", rows["oauth"], stdout.String())
		}
		got := stderr.String()
		if !strings.Contains(got, "0644") || !strings.Contains(got, "loose.lock") {
			t.Fatalf("sanitized OpenStore error dropped actionable mode/entry diagnostic: %q", got)
		}
		if strings.Contains(got+stdout.String(), storeRoot) {
			t.Fatalf("sanitized OpenStore error leaked store root %q: stderr=%q stdout=%q", storeRoot, got, stdout.String())
		}
	})

	t.Run("invalid oauth config in --mcp-config preserves validation fields without configured secret", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

		const secretSentinel = "SECRET-CLIENT-VALUE-MUST-NOT-LEAK"
		configPath := filepath.Join(t.TempDir(), "bad-oauth.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"bad": {
				"type": "http",
				"url":  "https://mcp.example.test/mcp",
				"oauth": map[string]any{
					"clientSecret": secretSentinel,
				},
			},
		})

		var stdout, stderr bytes.Buffer
		err := runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"), "--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("mcp status succeeded with clientSecret without clientId")
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("err = %T %v, want *mcpauth.AuthError(configuration)", err, err)
		}
		got := authErr.Error()
		if !strings.Contains(got, "clientSecret") || !strings.Contains(got, "clientId") {
			t.Fatalf("sanitized config error dropped field validation diagnostic: %q", got)
		}
		if strings.Contains(got, secretSentinel) {
			t.Fatalf("sanitized config error leaked configured secret: %q", got)
		}
	})

	t.Run("authorization-server response bodies and secret tokens remain redacted", func(t *testing.T) {
		const (
			asBodySentinel = "RAW-AS-BODY-SECRET-999"
			tokenSentinel  = "BEARER-TOKEN-SECRET-888"
		)
		rawAuthErr := &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "token exchange failed",
			Err:     errors.New("http 400: " + asBodySentinel + " token=" + tokenSentinel),
		}
		sanitized := sanitizeMCPError(rawAuthErr)
		if sanitized == nil {
			t.Fatal("sanitizeMCPError returned nil")
		}
		got := sanitized.Error()
		for _, forbidden := range []string{asBodySentinel, tokenSentinel} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("sanitizeMCPError leaked %q: %q", forbidden, got)
			}
		}
	})

	t.Run("loose token record during status preserves mode without leaking record path or token", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

		srv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"files:read"}})
		trustMCPTestServers(t, srv)
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		endpoint := mcpCanonicalEndpoint(t, srv.Endpoint)
		rec := mcpTestTokenRecord(srv.URL, endpoint)
		rec.AccessToken = "LOOSE-RECORD-SECRET-TOKEN"
		seedMCPTokenRecord(t, storeRoot, rec)
		tokenPath := filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(endpoint), mcpauth.CredentialKey(srv.URL, endpoint)+".json")
		if err := os.Chmod(tokenPath, 0o644); err != nil {
			t.Fatalf("Chmod tokenPath: %v", err)
		}

		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"loose-tok": {"type": "http", "url": srv.Endpoint},
		})
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		combined := stdout.String() + stderr.String()
		if !strings.Contains(stderr.String(), "0644") {
			t.Fatalf("degraded loose-token warning dropped mode 0644 diagnostic:\n%s", stderr.String())
		}
		for _, forbidden := range []string{tokenPath, storeRoot, "LOOSE-RECORD-SECRET-TOKEN"} {
			if strings.Contains(combined, forbidden) {
				t.Fatalf("degraded loose-token status leaked %q:\n%s", forbidden, combined)
			}
		}
	})

	t.Run("relative EVENER_LAUNCH_CONFIG_ROOT preserves env var diagnostic", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "relative/launch")
		var stdout, stderr bytes.Buffer
		err := runMCP([]string{"status", "--dir", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state")}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("mcp status succeeded with relative EVENER_LAUNCH_CONFIG_ROOT")
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("err = %T %v, want *mcpauth.AuthError(configuration)", err, err)
		}
		if !strings.Contains(authErr.Error(), "EVENER_LAUNCH_CONFIG_ROOT") {
			t.Fatalf("sanitized relative launch root error dropped EVENER_LAUNCH_CONFIG_ROOT token: %q", authErr.Error())
		}
	})

	t.Run("loose and corrupt challenge files during status preserve SafeDiagnostic without leaking path or content", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

		looseSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"files:read"}})
		corruptSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"files:read"}})
		trustMCPTestServers(t, looseSrv, corruptSrv)

		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}

		const (
			looseSecret   = "LOOSE-CHALLENGE-SECRET-111"
			corruptSecret = "CORRUPT-CHALLENGE-SECRET-222"
		)
		looseEndpoint := mcpCanonicalEndpoint(t, looseSrv.Endpoint)
		loosePath := filepath.Join(storeRoot, "challenges", mcpauth.EndpointKey(looseEndpoint)+".json")
		if err := os.WriteFile(loosePath, []byte(`{"secret":"`+looseSecret+`"}`), 0o600); err != nil {
			t.Fatalf("WriteFile loose challenge: %v", err)
		}
		if err := os.Chmod(loosePath, 0o644); err != nil {
			t.Fatalf("Chmod loose challenge: %v", err)
		}
		_, _, looseLoadErr := store.LoadChallenge(looseEndpoint)
		looseDiag := mcpauth.SafeDiagnostic(looseLoadErr)
		if looseDiag == "" {
			t.Fatalf("SafeDiagnostic(loose LoadChallenge) is empty (err=%v)", looseLoadErr)
		}

		corruptEndpoint := mcpCanonicalEndpoint(t, corruptSrv.Endpoint)
		corruptPath := filepath.Join(storeRoot, "challenges", mcpauth.EndpointKey(corruptEndpoint)+".json")
		if err := os.WriteFile(corruptPath, []byte("{malformed "+corruptSecret), 0o600); err != nil {
			t.Fatalf("WriteFile corrupt challenge: %v", err)
		}
		_, _, corruptLoadErr := store.LoadChallenge(corruptEndpoint)
		corruptDiag := mcpauth.SafeDiagnostic(corruptLoadErr)
		if corruptDiag == "" {
			t.Fatalf("SafeDiagnostic(corrupt LoadChallenge) is empty (err=%v)", corruptLoadErr)
		}

		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"loose-ch":   {"type": "http", "url": looseSrv.Endpoint},
			"corrupt-ch": {"type": "http", "url": corruptSrv.Endpoint},
		})
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		rows, _ := parseMCPStatusOutput(t, stdout.String())
		if rows["loose-ch"]["error"] != "challenge_unreadable" || rows["corrupt-ch"]["error"] != "challenge_unreadable" {
			t.Fatalf("rows = %+v, want challenge_unreadable for both servers", rows)
		}
		if !strings.Contains(stderr.String(), looseDiag) || !strings.Contains(stderr.String(), "0644") {
			t.Fatalf("loose challenge status warning omitted SafeDiagnostic %q:\n%s", looseDiag, stderr.String())
		}
		if !strings.Contains(stderr.String(), corruptDiag) {
			t.Fatalf("corrupt challenge status warning omitted SafeDiagnostic %q:\n%s", corruptDiag, stderr.String())
		}
		combined := stdout.String() + stderr.String()
		for _, forbidden := range []string{loosePath, corruptPath, storeRoot, looseSecret, corruptSecret} {
			if strings.Contains(combined, forbidden) {
				t.Fatalf("challenge status output leaked %q:\n%s", forbidden, combined)
			}
		}
	})
}

func TestMCPCLIStatusSanitizesQueryCredentialOn401(t *testing.T) {
	// Not parallel: mutates process-wide env vars and injects TLS CA.
	const querySecret = "cli-query-secret-marker-9045"
	srv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
		requireAuth: true,
		prmScopes:   []string{"files:read"},
	})
	trustMCPTestServers(t, srv)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	cleanEndpoint := srv.Endpoint
	endpointWithSecret := cleanEndpoint + "?api_key=" + querySecret
	srv.Endpoint = endpointWithSecret
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {"type": "http", "url": endpointWithSecret},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status",
		"--dir", t.TempDir(),
		"--state-dir", stateDir,
		"--plugin-root", t.TempDir(),
		"--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	row, ok := rows["alpha"]
	if !ok || row["status"] != "needs_auth" || row["oauth"] != "needs_auth" {
		t.Fatalf("alpha row = %v (ok=%v), want status=needs_auth oauth=needs_auth\nstdout=%s\nstderr=%s", row, ok, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), querySecret) || strings.Contains(stderr.String(), querySecret) ||
		strings.Contains(stdout.String(), "api_key") || strings.Contains(stderr.String(), "api_key") {
		t.Fatalf("CLI output leaked query credential:\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), cleanEndpoint) {
		t.Fatalf("stderr missing sanitized endpoint %q:\nstderr=%s", cleanEndpoint, stderr.String())
	}
	var sawQueryOnWire bool
	for _, req := range srv.RequestsFor("/mcp") {
		if req.Path == "/mcp" && req.Form.Get("api_key") == querySecret {
			sawQueryOnWire = true
		}
	}
	if !sawQueryOnWire {
		t.Fatalf("expected exact query credential to remain on wire protocol request")
	}
}

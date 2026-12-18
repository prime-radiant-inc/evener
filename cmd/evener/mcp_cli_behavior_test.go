package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/gittest"
)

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

func TestMCPStatusMultiIssuerReauthSelectionAndScopePreservation(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport via trustMCPTestServers.
	bothSrv, bothEP, bothIssA, bothIssB := newCLIMultiIssuerReauthServer(t, true)
	fallbackSrv, fallbackEP, fallbackIssA, fallbackIssB := newCLIMultiIssuerReauthServer(t, false)
	trustMCPTestServers(t, &mcpOAuthTestServer{srv: bothSrv}, &mcpOAuthTestServer{srv: fallbackSrv})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")

	// Case A: Both issuers advertised and reauth_required; issuerB has newer generation.
	bothRecA := mcpTestTokenRecord(bothIssA, mcpCanonicalEndpoint(t, bothEP))
	bothRecA.TokenEndpoint = bothIssA + "/token"
	bothRecA.SignInGeneration = 1
	bothRecA.State = mcpauth.TokenStateReauthRequired
	bothRecA.GrantedScopes = []string{"old:read"}
	bothRecA.PendingRequiredScopes = []string{"old:write"}
	bothRecA.DeniedScopeSets = [][]string{{"old:admin"}}
	seedMCPTokenRecord(t, storeRoot, bothRecA)

	bothRecB := mcpTestTokenRecord(bothIssB, mcpCanonicalEndpoint(t, bothEP))
	bothRecB.TokenEndpoint = bothIssB + "/token"
	bothRecB.SignInGeneration = 2
	bothRecB.State = mcpauth.TokenStateReauthRequired
	bothRecB.GrantedScopes = []string{"files:read"}
	bothRecB.PendingRequiredScopes = []string{"files:write"}
	bothRecB.DeniedScopeSets = [][]string{{"admin:all"}}
	seedMCPTokenRecord(t, storeRoot, bothRecB)

	// Case B: Newer stored issuerB is no longer advertised; older advertised issuerA is reauth_required.
	fbRecA := mcpTestTokenRecord(fallbackIssA, mcpCanonicalEndpoint(t, fallbackEP))
	fbRecA.TokenEndpoint = fallbackIssA + "/token"
	fbRecA.SignInGeneration = 1
	fbRecA.State = mcpauth.TokenStateReauthRequired
	fbRecA.GrantedScopes = []string{"files:read"}
	fbRecA.PendingRequiredScopes = []string{"files:write"}
	fbRecA.DeniedScopeSets = [][]string{{"admin:all"}}
	seedMCPTokenRecord(t, storeRoot, fbRecA)

	fbRecB := mcpTestTokenRecord(fallbackIssB, mcpCanonicalEndpoint(t, fallbackEP))
	fbRecB.TokenEndpoint = fallbackIssB + "/token"
	fbRecB.SignInGeneration = 2
	fbRecB.State = mcpauth.TokenStateReauthRequired
	fbRecB.GrantedScopes = []string{"stale:read"}
	fbRecB.PendingRequiredScopes = []string{"stale:write"}
	fbRecB.DeniedScopeSets = [][]string{{"stale:admin"}}
	seedMCPTokenRecord(t, storeRoot, fbRecB)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"both-advertised": {"type": "http", "url": bothEP, "oauth": map[string]any{"clientId": "config-client"}},
		"older-still-adv": {"type": "http", "url": fallbackEP, "oauth": map[string]any{"clientId": "config-client"}},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	for _, name := range []string{"both-advertised", "older-still-adv"} {
		got := rows[name]
		if got["status"] != "needs_auth" || got["oauth"] != "reauth_required" {
			t.Fatalf("%s row = %v, want status=needs_auth oauth=reauth_required\nstdout=%s", name, got, stdout.String())
		}
		if got["pending_scopes"] != "files:write" {
			t.Fatalf("%s pending_scopes = %q, want files:write (granted files:read should be excluded, pending preserved)\nstdout=%s", name, got["pending_scopes"], stdout.String())
		}
		if got["denied_scopes"] != "admin:all" {
			t.Fatalf("%s denied_scopes = %q, want admin:all\nstdout=%s", name, got["denied_scopes"], stdout.String())
		}
	}
}

func TestMCPCLIResolvesProjectAndPluginProcessEnvWithLaunchOverlayPrecedence(t *testing.T) {
	// Not parallel: mutates process-wide env vars and injects TLS CA.
	srv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"files:read"}})
	trustMCPTestServers(t, srv)

	const (
		projProcVar = "EVENER_TEST_CLI_PROJ_PROC_URL"
		projOverVar = "EVENER_TEST_CLI_PROJ_OVER_URL"
		plugProcVar = "EVENER_TEST_CLI_PLUG_PROC_URL"
		plugOverVar = "EVENER_TEST_CLI_PLUG_OVER_URL"
	)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv(projProcVar, srv.Endpoint)
	t.Setenv(projOverVar, "https://127.0.0.1:1/wrong-process-proj")
	t.Setenv(plugProcVar, srv.Endpoint)
	t.Setenv(plugOverVar, "https://127.0.0.1:1/wrong-process-plug")

	launchRoot := t.TempDir()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)
	launchTOML := "[env]\n" +
		projOverVar + " = " + `"` + srv.Endpoint + `"` + "\n" +
		plugOverVar + " = " + `"` + srv.Endpoint + `"` + "\n"
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launchTOML), 0o600); err != nil {
		t.Fatalf("WriteFile launch.toml: %v", err)
	}

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	evenerDir := filepath.Join(projectDir, ".evener")
	if err := os.MkdirAll(evenerDir, 0o755); err != nil {
		t.Fatalf("MkdirAll .evener: %v", err)
	}
	projectMCP := `{
  "mcpServers": {
    "proj-proc": {"type": "http", "url": "${` + projProcVar + `}"},
    "proj-over": {"type": "http", "url": "${` + projOverVar + `}"}
  }
}`
	if err := os.WriteFile(filepath.Join(evenerDir, "mcp.json"), []byte(projectMCP), 0o600); err != nil {
		t.Fatalf("WriteFile project mcp.json: %v", err)
	}

	pluginDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("MkdirAll .claude-plugin: %v", err)
	}
	manifest := `{"name":"envcli","mcpServers":{"plug-cmd":{"type":"http","url":"$(echo https://blocked.example/mcp)"}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatalf("WriteFile plugin.json: %v", err)
	}
	pluginMCP := `{
  "mcpServers": {
    "plug-proc": {"type": "http", "url": "${` + plugProcVar + `}"},
    "plug-over": {"type": "http", "url": "${` + plugOverVar + `}"}
  }
}`
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), []byte(pluginMCP), 0o600); err != nil {
		t.Fatalf("WriteFile plugin .mcp.json: %v", err)
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	pluginRoot := t.TempDir()
	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status",
		"--dir", projectDir,
		"--state-dir", stateDir,
		"--plugin-root", pluginRoot,
		"--plugin-dir", pluginDir,
		"--enabled-plugins", "envcli",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	for _, want := range []string{"proj-proc", "proj-over", "plugin_envcli_plug-proc", "plugin_envcli_plug-over"} {
		row, ok := rows[want]
		if !ok {
			t.Fatalf("missing server %q in CLI status output:\nstdout=%s\nstderr=%s", want, stdout.String(), stderr.String())
		}
		if row["status"] != "available" {
			t.Fatalf("%s status = %q, want available (launch overlay / process env mismatch)\nstdout=%s\nstderr=%s", want, row["status"], stdout.String(), stderr.String())
		}
	}
	if _, ok := rows["plugin_envcli_plug-cmd"]; ok {
		t.Fatalf("untrusted plugin command expression server must not load:\nstdout=%s", stdout.String())
	}

	// Verify project .evener/mcp.json still refuses $(command) under CLI process-env resolution.
	cmdProjectDir := t.TempDir()
	gittest.Run(t, cmdProjectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(cmdProjectDir, ".evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll cmd .evener: %v", err)
	}
	cmdMCP := `{"mcpServers":{"proj-cmd":{"type":"http","url":"$(echo https://blocked.example/mcp)"}}}`
	if err := os.WriteFile(filepath.Join(cmdProjectDir, ".evener", "mcp.json"), []byte(cmdMCP), 0o600); err != nil {
		t.Fatalf("WriteFile cmd project mcp.json: %v", err)
	}
	var cmdStdout, cmdStderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", cmdProjectDir, "--state-dir", stateDir, "--plugin-root", pluginRoot,
	}, strings.NewReader(""), &cmdStdout, &cmdStderr); err != nil {
		t.Fatalf("mcp status(cmd project) error = %v (stderr=%s)", err, cmdStderr.String())
	}
	cmdRows, _ := parseMCPStatusOutput(t, cmdStdout.String())
	if _, ok := cmdRows["proj-cmd"]; ok {
		t.Fatalf("untrusted project command expression server loaded:\nstdout=%s", cmdStdout.String())
	}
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

		var stdout, stderr bytes.Buffer
		err := runMCP([]string{"status", "--dir", t.TempDir(), "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("mcp status succeeded with mode-0644 lock file")
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("err = %T %v, want *mcpauth.AuthError(configuration)", err, err)
		}
		got := authErr.Error()
		if !strings.Contains(got, "0644") || !strings.Contains(got, "loose.lock") {
			t.Fatalf("sanitized OpenStore error dropped actionable mode/entry diagnostic: %q", got)
		}
		if strings.Contains(got, storeRoot) {
			t.Fatalf("sanitized OpenStore error leaked store root %q: %q", storeRoot, got)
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

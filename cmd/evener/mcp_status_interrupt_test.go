//go:build unix

package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/internal/testwait"
)

func TestMCPStatusDrainsPendingRefreshOnSIGINT(t *testing.T) {
	// Not parallel: starts a real helper process against a local TLS server.
	tokenStarted := make(chan struct{})
	releaseToken := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblockToken := func() { releaseOnce.Do(func() { close(releaseToken) }) }
	t.Cleanup(unblockToken)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "https://" + r.Host
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"resource":"`+base+`/mcp","authorization_servers":["`+base+`"],"scopes_supported":["read"]}`)
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"issuer":"`+base+`","authorization_endpoint":"`+base+`/authorize","token_endpoint":"`+base+`/token","code_challenge_methods_supported":["S256"]}`)
		case "/token":
			_, _ = io.Copy(io.Discard, r.Body)
			startOnce.Do(func() { close(tokenStarted) })
			select {
			case <-releaseToken:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"rotated-status-access","refresh_token":"rotated-status-refresh","token_type":"Bearer","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	srvURL := srv.URL
	endpoint := mcpCanonicalEndpoint(t, srvURL+"/mcp")
	caFile := writeMCPTestCAFile(t, &mcpOAuthTestServer{srv: srv})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	expiredAt := time.Now().Add(-time.Minute)
	rec := mcpTestTokenRecord(srvURL, endpoint)
	rec.RefreshToken = "initial-status-refresh"
	rec.Expiry = &expiredAt
	seedMCPTokenRecord(t, storeRoot, rec)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"slow": {
			"type":  "http",
			"url":   endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})

	cmd := startMCPLoginSubprocess(t, caFile, []string{
		"mcp", "status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	})
	stdout := &mcpSyncBuffer{}
	stderr := &mcpSyncBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting mcp status helper: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case <-tokenStarted:
	case err := <-waitCh:
		t.Fatalf("mcp status exited before refresh started: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	case <-timer.C:
		t.Fatalf("timed out waiting for refresh token request; stdout=%s stderr=%s", stdout.String(), stderr.String())
	}

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("sending SIGINT: %v", err)
	}
	// The probe must cancel while the dispatched refresh remains pending, and
	// the bounded drain must keep the process alive until that refresh settles.
	select {
	case err := <-waitCh:
		t.Fatalf("mcp status exited before pending refresh drained: %v stdout=%s stderr=%s", err, stdout.String(), stderr.String())
	case <-time.After(300 * time.Millisecond):
	}

	unblockToken()
	timer = time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case err := <-waitCh:
		var exitErr *exec.ExitError
		wantCode := exitCodeForSignal(syscall.SIGINT)
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != wantCode {
			t.Fatalf("mcp status exit = %v, want exit code %d; stdout=%s stderr=%s",
				err, wantCode, stdout.String(), stderr.String())
		}
	case <-timer.C:
		t.Fatalf("mcp status did not exit after refresh settled; stdout=%s stderr=%s", stdout.String(), stderr.String())
	}

	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	stored, found, err := store.LoadToken(srvURL, endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken after interrupt drain = (%+v, found=%v, err=%v)", stored, found, err)
	}
	if stored.State != mcpauth.TokenStateOK || stored.AccessToken != "rotated-status-access" {
		t.Fatalf("stored token after interrupt drain = (%q, %q), want (ok, rotated-status-access)",
			stored.State, stored.AccessToken)
	}
}

package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// The pane's credential-test probe is the one deliberate exception to the
// hub's never-mint contract (spec §10.1, ruled 2026-09-23): the user asks
// the hub to exercise the credential, so the probe resolves the command
// once and sends the mint to the instance's endpoint. This pins that
// ruling — a probe that refused command-credentialed instances fails
// here, and so does one that stopped sending what it resolved.
func TestCredentialTestProbesCommandCredential(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"probe-model"}]}`))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "providers.toml")
	cfg := "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \"" + srv.URL + "/v1\"\napi_key = '''$(gw-mint)'''\n" +
		"[providers.gw.models.\"probe-model\"]\n"
	if err := os.WriteFile(tomlPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrl := newTestAuthController(t, dir, t.TempDir(), tomlPath)

	loader := func(path string, _ bool) (credentialProbeClient, error) {
		r, err := registry.Load(
			registry.WithConfigPath(path),
			registry.WithStateRoot(t.TempDir()),
			registry.WithOffline(true),
			registry.WithoutCache(),
		)
		if err != nil {
			return nil, err
		}
		return llm.NewClient(llm.WithRegistry(r)), nil
	}
	resp, err := ctrl.runCredentialTest(context.Background(), "gw", "", loader)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != appwire.AuthTestStatusSuccess {
		t.Fatalf("status = %q (%s); want success", resp.Status, resp.Message)
	}
	if runs != 1 {
		t.Fatalf("the probe executed the credential command %d time(s); a user-initiated check mints exactly once", runs)
	}
	if gotAuth != "Bearer token" {
		t.Fatalf("the probe sent Authorization %q; want the minted bearer", gotAuth)
	}
}

// TestCredentialTestEmptyAccountRosterIsNotSetupSuccess pins the setup gate:
// the credentials work, the account answered, and it offers no model Evener
// can use, so the check must not report the instance ready.
func TestCredentialTestEmptyAccountRosterIsNotSetupSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	stateDir := t.TempDir()
	if err := githubcopilot.SaveAuth(stateDir, "work", githubcopilot.AuthRecord{
		Instance: "work", Scheme: githubcopilot.AuthScheme, Version: 1,
		AccessToken: "access", CopilotToken: "copilot", AccountID: "account-1",
		ObtainedAt: time.Now().Add(-time.Hour), CopilotExpiry: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	tomlPath := filepath.Join(dir, "providers.toml")
	cfg := "[providers.work]\nbase = \"github-copilot\"\nbase_url = \"" + srv.URL + "/v1\"\n"
	if err := os.WriteFile(tomlPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrl := newTestAuthController(t, dir, stateDir, tomlPath)
	loader := func(path string, _ bool) (credentialProbeClient, error) {
		r, err := registry.Load(
			registry.WithConfigPath(path), registry.WithStateRoot(stateDir),
			registry.WithOffline(true), registry.WithoutCache(),
		)
		if err != nil {
			return nil, err
		}
		return llm.NewClient(llm.WithRegistry(r)), nil
	}
	resp, err := ctrl.runCredentialTest(context.Background(), "work", "", loader)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status == appwire.AuthTestStatusSuccess {
		t.Fatalf("status = %q (%s), want no setup success without a usable model", resp.Status, resp.Message)
	}
	if resp.Message == "" {
		t.Fatal("the result must explain why setup is not ready")
	}
}

// A failed credential probe is classified by what the provider said: a 401 or
// 403 means it refused the credential, a configuration error means the probe
// never reached the provider, and anything else is an endpoint failure. The
// registry answers "this endpoint has no model list" through ModelListing.Live
// instead, so a configuration error is never anything but a configuration
// failure here.
func TestClassifyCredentialTestErrorByCause(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "configuration error", err: &llm.ConfigurationError{Message: "bad config"}, want: appwire.AuthTestStatusConfigurationFailure},
		{name: "configuration error naming model listing", err: &llm.ConfigurationError{Message: "provider does not support listing models"}, want: appwire.AuthTestStatusConfigurationFailure},
		{name: "unauthorized", err: errors.New("HTTP 401: unauthorized"), want: appwire.AuthTestStatusAuthRejected},
		{name: "forbidden", err: errors.New("status=403: forbidden"), want: appwire.AuthTestStatusAuthRejected},
		{name: "server error", err: errors.New("HTTP 500: server error"), want: appwire.AuthTestStatusEndpointFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if status, _ := classifyCredentialTestError(tt.err); status != tt.want {
				t.Fatalf("status = %q, want %q", status, tt.want)
			}
		})
	}
}

// The response names the provider that was probed, so a client with several
// probes in flight can attribute each answer.
func TestCredentialTestResponseNamesItsProvider(t *testing.T) {
	resp := credentialTestResponse("my-provider", appwire.AuthTestStatusSuccess, "ok")
	if resp.Provider != "my-provider" || resp.Status != appwire.AuthTestStatusSuccess || resp.Message != "ok" {
		t.Fatalf("credentialTestResponse = %+v", resp)
	}
}

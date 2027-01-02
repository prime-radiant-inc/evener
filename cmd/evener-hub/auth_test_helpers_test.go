package hub

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/githubcopilot"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/credentials"
)

// writeProvidersToml writes content to dir/providers.toml and returns the path.
func writeProvidersToml(t *testing.T, dir string, content string) string {
	t.Helper()
	return hubtest.WriteProvidersToml(t, dir, content)
}

// testRegistryLoader is the hermetic loader newTestRegistry holds: no
// network, no catalog cache, and only the env the test hands it. It is on its
// own for the test that wraps it to make one single reload fail.
func testRegistryLoader(stateDir, providersToml string, store *credentials.Store, env map[string]string) hubcore.RegistryLoader {
	return hubtest.RegistryLoader(stateDir, providersToml, store, env)
}

// newTestRegistry builds a hermetic registry holder over providersToml: no
// network, no catalog cache, and only the env the test hands it.
func newTestRegistry(t *testing.T, stateDir, providersToml string, store *credentials.Store, env map[string]string) *hubcore.ProviderRegistry {
	t.Helper()
	holder := hubcore.NewProviderRegistry(testRegistryLoader(stateDir, providersToml, store, env))
	if err := holder.Reload(); err != nil {
		t.Fatalf("registry: %v", err)
	}
	return holder
}

// newTestAuthController creates an isolated hubAuthController with:
//   - credentials store at credsDir/credentials.toml
//   - stateDir = stateDir (for OAuth records)
//   - a registry reading providersToml against the optional env
func newTestAuthController(t *testing.T, credsDir, stateDir, providersToml string, env ...map[string]string) *hubAuthController {
	t.Helper()
	credsPath := filepath.Join(credsDir, "credentials.toml")
	store, err := credentials.LoadStore(credsPath)
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	lookup := map[string]string{}
	if len(env) > 0 {
		lookup = env[0]
	}
	ctrl := newHubAuthControllerWithOptions(credsDir, AuthOptions{Store: store})
	ctrl.stateDir = stateDir
	ctrl.providersConfigPath = providersToml
	ctrl.reg = newTestRegistry(t, stateDir, providersToml, store, lookup)
	return ctrl
}

// makeOAuthRecord returns a valid unexpired OAuth record for the given instanceName.
func makeOAuthRecord(instanceName, email string) authopenai.AuthRecord {
	return hubtest.MakeOAuthRecord(instanceName, email)
}

// codexInstanceToml is one instance on the Codex transport under a name that
// is not the registry id, which is the shape every OAuth path must handle.
const codexInstanceToml = hubtest.CodexInstanceToml

// bearerInstanceToml is one key-authenticated instance under a custom name.
const bearerInstanceToml = hubtest.BearerInstanceToml

const copilotDeviceInstanceToml = hubtest.CopilotDeviceInstanceToml

// gatewayCopilotDeviceToml is a Copilot instance whose default model generates
// through a separate API-key gateway. Its connection is still the account, so
// Settings must offer the Copilot sign-in and not the gateway key.
const gatewayCopilotDeviceToml = hubtest.GatewayCopilotDeviceToml

// copilotDeviceTransport scripts the GitHub endpoints a Copilot device
// sign-in uses, so the hub runs its real device-flow code without a network.
// Requests are counted by path, which is how a test proves a poll stayed
// local.
type copilotDeviceTransport = hubtest.CopilotDeviceTransport

func newCopilotDeviceTransport() *copilotDeviceTransport {
	return hubtest.NewCopilotDeviceTransport()
}

// newCopilotDeviceTestController builds a hermetic controller over providers
// whose GitHub and Copilot endpoints are the transport's, with a movable clock.
func newCopilotDeviceTestController(t *testing.T, providers string) (*hubAuthController, *copilotDeviceTransport, *time.Time) {
	t.Helper()
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, providers))
	transport := newCopilotDeviceTransport()
	ctrl.client = &http.Client{Transport: transport}
	ctrl.copilotService = githubcopilot.NewService(ctrl.copilotCfg, ctrl.client)
	now := time.Now()
	ctrl.now = func() time.Time { return now }
	return ctrl, transport, &now
}

func hubAuthTestJWT(t *testing.T, payload map[string]any) string {
	t.Helper()
	return hubtest.AuthTestJWT(t, payload)
}

// renameProvidersEntry is what an instance rename leaves behind for a
// credential write already in flight: providers.toml re-keyed and the
// registry reloaded onto it.
func renameProvidersEntry(t *testing.T, c *hubAuthController, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("rewrite providers.toml: %v", err)
	}
	if err := c.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
}

// attachTestRegistry gives a controller a hermetic registry rooted at its own
// state dir and credentials store, so instance resolution sees exactly the
// credential state the test set up and nothing from the machine.
func attachTestRegistry(t *testing.T, c *hubAuthController) {
	t.Helper()
	c.reg = newTestRegistry(t, c.stateDir, "", c.creds, nil)
}

// startCopilotDeviceFlow starts one Copilot device flow and returns its id.
func startCopilotDeviceFlow(t *testing.T, ctrl *hubAuthController, provider string) string {
	t.Helper()
	start, err := ctrl.DeviceStart(context.Background(), appwire.AuthDeviceStartParams{Provider: provider})
	if err != nil {
		t.Fatalf("DeviceStart(%s): %v", provider, err)
	}
	if start.Fallback || start.FlowID == "" {
		t.Fatalf("DeviceStart(%s) = %+v, want a device flow", provider, start)
	}
	return start.FlowID
}

// vertexInstanceToml is one gcp-adc instance under a custom name with its
// project and location as instance vars, the shape the hub's add dialog writes.
const vertexInstanceToml = hubtest.VertexInstanceToml

// authorizedUserJSON is a syntactically valid Google credential with no real
// secret in it; google.CredentialsFromJSON accepts the shape without any
// network or key parsing.
const authorizedUserJSON = hubtest.AuthorizedUserJSON

func newVertexController(t *testing.T) (*hubAuthController, string) {
	t.Helper()
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	// HOME points at an empty directory so no ADC file resolves.
	ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, vertexInstanceToml), map[string]string{"HOME": t.TempDir()})
	return ctrl, dir
}

// scriptCodexLogin installs the Codex login token-exchange stub shared by the
// login tests. duringExchange runs inside the exchange, at the point a test
// changes the instance mid-flow.
func scriptCodexLogin(ctrl *hubAuthController, duringExchange func()) {
	ctrl.exchangeCode = func(context.Context, *http.Client, authopenai.Config, authopenai.TokenExchangeRequest) (authopenai.TokenSet, error) {
		if duringExchange != nil {
			duringExchange()
		}
		return authopenai.TokenSet{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			TokenType:    "Bearer",
			Scope:        "openid profile email",
			Expiry:       time.Now().Add(time.Hour),
		}, nil
	}
}

// codexDeviceCode is the minimal device code the Codex device-flow tests script.
var codexDeviceCode = authopenai.DeviceCode{
	UserCode:        "U",
	VerificationURL: "https://x",
	DeviceAuthID:    "d",
	Interval:        time.Second,
}

// codexStartDeviceCode is the GitHub-shaped device code the device-start tests
// script.
var codexStartDeviceCode = authopenai.DeviceCode{
	UserCode:        "USER-1",
	VerificationURL: "https://auth.openai.com/codex/device",
	DeviceAuthID:    "dev-1",
	Interval:        5 * time.Second,
}

// scriptCodexDevice installs the Codex device-flow stubs shared by the device
// tests: a device-code request serving code, an authorized first poll, and a
// token exchange. duringRequest and duringExchange run inside the request and
// exchange, at the points a test changes the instance mid-flow.
func scriptCodexDevice(ctrl *hubAuthController, code authopenai.DeviceCode, duringRequest, duringExchange func()) {
	ctrl.requestDeviceCode = func(context.Context, *http.Client, authopenai.Config) (authopenai.DeviceCode, error) {
		if duringRequest != nil {
			duringRequest()
		}
		return code, nil
	}
	ctrl.pollDeviceOnce = func(context.Context, *http.Client, authopenai.Config, authopenai.DeviceCode) (authopenai.DeviceCodeSuccess, bool, error) {
		return authopenai.DeviceCodeSuccess{AuthorizationCode: "ac", CodeVerifier: "cv"}, false, nil
	}
	ctrl.exchangeDevice = func(context.Context, *http.Client, authopenai.Config, string, string) (authopenai.TokenSet, error) {
		if duringExchange != nil {
			duringExchange()
		}
		return authopenai.TokenSet{AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)}, nil
	}
}

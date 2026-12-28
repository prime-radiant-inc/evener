package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/githubcopilot"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
)

// writeProvidersToml writes content to dir/providers.toml and returns the path.
func writeProvidersToml(t *testing.T, dir string, content string) string {
	t.Helper()
	path := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	return path
}

// testRegistryLoader is the hermetic loader newTestRegistry holds: no
// network, no catalog cache, and only the env the test hands it. It is on its
// own for the test that wraps it to make one single reload fail.
func testRegistryLoader(stateDir, providersToml string, store *credentials.Store, env map[string]string) hubcore.RegistryLoader {
	return func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		opts := []registry.Option{
			registry.WithOffline(true),
			registry.WithoutCache(),
			registry.WithStateRoot(stateDir),
			registry.WithCredentials(cmdutil.StoreCredentialSource{Store: store}),
			registry.WithEnv(func(name string) (string, bool) {
				v, ok := env[name]
				return v, ok
			}),
		}
		if providersToml != "" {
			opts = append(opts, registry.WithConfigPath(providersToml))
		} else {
			opts = append(opts, registry.WithNoUserLayer())
		}
		r, err := registry.Load(append(opts, extra...)...)
		return r, store, err
	}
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
	ctrl := newHubAuthControllerWithStore(credsDir, store)
	ctrl.stateDir = stateDir
	ctrl.providersConfigPath = providersToml
	ctrl.reg = newTestRegistry(t, stateDir, providersToml, store, lookup)
	return ctrl
}

// makeOAuthRecord returns a valid unexpired OAuth record for the given instanceName.
func makeOAuthRecord(instanceName, email string) authopenai.AuthRecord {
	return authopenai.AuthRecord{
		Version:      1,
		Provider:     instanceName,
		Source:       authopenai.AuthSourceOAuth,
		ObtainedAt:   time.Now().Add(-time.Hour),
		TokenType:    "Bearer",
		Scope:        "openid profile email",
		AccessToken:  "access-" + instanceName,
		RefreshToken: "refresh-" + instanceName,
		Expiry:       time.Now().Add(time.Hour),
		Email:        email,
	}
}

// codexInstanceToml is one instance on the Codex transport under a name that
// is not the registry id, which is the shape every OAuth path must handle.
const codexInstanceToml = `[providers.work]
base = "openai-codex"
`

// bearerInstanceToml is one key-authenticated instance under a custom name.
const bearerInstanceToml = `[providers.work-ant]
base = "anthropic"
api_key_env = ["WORK_ANT_KEY"]
`

const copilotDeviceInstanceToml = "[providers.work]\nbase = \"github-copilot\"\n"

// gatewayCopilotDeviceToml is a Copilot instance whose default model generates
// through a separate API-key gateway. Its connection is still the account, so
// Settings must offer the Copilot sign-in and not the gateway key.
const gatewayCopilotDeviceToml = `
[providers.work]
base = "github-copilot"
api_key_env = ["GATEWAY_KEY"]
default_model = "claude-x"
[providers.work.models."claude-x"]
auth = "bearer"
base_url = "https://gateway.example.com/v1"
`

// copilotDeviceTransport scripts the GitHub endpoints a Copilot device
// sign-in uses, so the hub runs its real device-flow code without a network.
// Requests are counted by path, which is how a test proves a poll stayed
// local.
type copilotDeviceTransport struct {
	mu            sync.Mutex
	calls         map[string]int
	device        string
	polls         []string
	user          string
	session       string
	userEntered   chan struct{}
	userRelease   chan struct{}
	userEnterOnce *sync.Once
}

func newCopilotDeviceTransport() *copilotDeviceTransport {
	return &copilotDeviceTransport{
		calls: map[string]int{},
		device: `{"device_code":"device-code-1","user_code":"USER-1",` +
			`"verification_uri":"https://github.com/login/device","expires_in":600,"interval":5}`,
		polls: []string{`{"error":"authorization_pending"}`},
		user:  `{"id":42,"login":"octocat","email":"octocat@example.test"}`,
		session: fmt.Sprintf(`{"token":"copilot-session-token","expires_at":%d}`,
			time.Now().Add(24*time.Hour).Unix()),
	}
}

func (t *copilotDeviceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.calls[req.URL.Path]++
	call := t.calls[req.URL.Path]
	body := ""
	var entered, release chan struct{}
	var enterOnce *sync.Once
	switch req.URL.Path {
	case "/login/device/code":
		body = t.device
	case "/login/oauth/access_token":
		index := min(call-1, len(t.polls)-1)
		body = t.polls[index]
	case "/user":
		entered, release, enterOnce = t.userEntered, t.userRelease, t.userEnterOnce
		body = t.user
	case "/copilot_internal/v2/token":
		body = t.session
	default:
		t.mu.Unlock()
		return nil, fmt.Errorf("unexpected Copilot request path %q", req.URL.Path)
	}
	t.mu.Unlock()
	if entered != nil {
		enterOnce.Do(func() { close(entered) })
	}
	if release != nil {
		<-release
	}
	return &http.Response{
		StatusCode: http.StatusOK, Status: "200 OK",
		Header:  http.Header{"Content-Type": {"application/json"}},
		Body:    io.NopCloser(strings.NewReader(body)),
		Request: req,
	}, nil
}

func (t *copilotDeviceTransport) callCount(path string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls[path]
}

// blockAccountPreparation parks the account request until release runs and
// returns the channel that reports it arrived.
func (t *copilotDeviceTransport) blockAccountPreparation() (entered <-chan struct{}, release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	t.userEntered, t.userRelease = enteredCh, releaseCh
	t.userEnterOnce = &sync.Once{}
	var once sync.Once
	return enteredCh, func() { once.Do(func() { close(releaseCh) }) }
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
	headerBytes, err := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(payloadBytes) + "."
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
const vertexInstanceToml = `[providers.vertex]
base = "google-vertex"
[providers.vertex.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
`

// authorizedUserJSON is a syntactically valid Google credential with no real
// secret in it; google.CredentialsFromJSON accepts the shape without any
// network or key parsing.
const authorizedUserJSON = `{"type":"authorized_user","client_id":"cid","client_secret":"csecret","refresh_token":"rtoken"}`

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

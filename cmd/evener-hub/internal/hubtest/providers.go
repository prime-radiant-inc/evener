package hubtest

import (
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

	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
)

// CodexInstanceToml is one instance on the Codex transport under a name that
// is not the registry id, which is the shape every OAuth path must handle.
const CodexInstanceToml = `[providers.work]
base = "openai-codex"
`

// BearerInstanceToml is one key-authenticated instance under a custom name.
const BearerInstanceToml = `[providers.work-ant]
base = "anthropic"
api_key_env = ["WORK_ANT_KEY"]
`

// CopilotDeviceInstanceToml is a Copilot instance under a custom name.
const CopilotDeviceInstanceToml = "[providers.work]\nbase = \"github-copilot\"\n"

// GatewayCopilotDeviceToml is a Copilot instance whose default model generates
// through a separate API-key gateway. Its connection is still the account.
const GatewayCopilotDeviceToml = `
[providers.work]
base = "github-copilot"
api_key_env = ["GATEWAY_KEY"]
default_model = "claude-x"
[providers.work.models."claude-x"]
auth = "bearer"
base_url = "https://gateway.example.com/v1"
`

// VertexInstanceToml is one gcp-adc instance under a custom name with its
// project and location as instance vars.
const VertexInstanceToml = `[providers.vertex]
base = "google-vertex"
[providers.vertex.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
`

// AuthorizedUserJSON is a syntactically valid Google credential with no real
// secret in it.
const AuthorizedUserJSON = `{"type":"authorized_user","client_id":"cid","client_secret":"csecret","refresh_token":"rtoken"}`

// WriteProvidersToml writes content to dir/providers.toml and returns the path.
func WriteProvidersToml(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	return path
}

// RegistryLoader builds a hermetic registry loader: no network, no catalog
// cache, and only the env map the caller supplies.
func RegistryLoader(stateDir, providersToml string, store *credentials.Store, env map[string]string) func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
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

// MakeOAuthRecord returns a valid unexpired OAuth record for instanceName.
func MakeOAuthRecord(instanceName, email string) authopenai.AuthRecord {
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

// AuthTestJWT encodes payload as an unsigned JWT suitable for auth tests.
func AuthTestJWT(t *testing.T, payload map[string]any) string {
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

// CopilotDeviceTransport scripts the GitHub endpoints a Copilot device sign-in
// uses so tests exercise the real device-flow code without a network.
type CopilotDeviceTransport struct {
	mu            sync.Mutex
	calls         map[string]int
	Device        string
	Polls         []string
	User          string
	Session       string
	userEntered   chan struct{}
	userRelease   chan struct{}
	userEnterOnce *sync.Once
}

// NewCopilotDeviceTransport returns a CopilotDeviceTransport with default
// device, pending poll, user, and session responses.
func NewCopilotDeviceTransport() *CopilotDeviceTransport {
	return &CopilotDeviceTransport{
		calls: map[string]int{},
		Device: `{"device_code":"device-code-1","user_code":"USER-1",` +
			`"verification_uri":"https://github.com/login/device","expires_in":600,"interval":5}`,
		Polls: []string{`{"error":"authorization_pending"}`},
		User:  `{"id":42,"login":"octocat","email":"octocat@example.test"}`,
		Session: fmt.Sprintf(`{"token":"copilot-session-token","expires_at":%d}`,
			time.Now().Add(24*time.Hour).Unix()),
	}
}

// RoundTrip serves scripted responses for GitHub Copilot device-login paths.
func (t *CopilotDeviceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.calls[req.URL.Path]++
	call := t.calls[req.URL.Path]
	body := ""
	var entered, release chan struct{}
	var enterOnce *sync.Once
	switch req.URL.Path {
	case "/login/device/code":
		body = t.Device
	case "/login/oauth/access_token":
		index := min(call-1, len(t.Polls)-1)
		body = t.Polls[index]
	case "/user":
		entered, release, enterOnce = t.userEntered, t.userRelease, t.userEnterOnce
		body = t.User
	case "/copilot_internal/v2/token":
		body = t.Session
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

// CallCount returns how many requests reached path.
func (t *CopilotDeviceTransport) CallCount(path string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.calls[path]
}

// BlockAccountPreparation parks the account request until release runs and
// returns the channel that reports it arrived.
func (t *CopilotDeviceTransport) BlockAccountPreparation() (entered <-chan struct{}, release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	t.userEntered, t.userRelease = enteredCh, releaseCh
	t.userEnterOnce = &sync.Once{}
	var once sync.Once
	return enteredCh, func() { once.Do(func() { close(releaseCh) }) }
}

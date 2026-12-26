package hub

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	authopenai "primeradiant.com/evener/auth/openai"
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

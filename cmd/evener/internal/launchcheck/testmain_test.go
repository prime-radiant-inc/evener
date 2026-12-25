package launchcheck

import (
	"os"
	"testing"

	"primeradiant.com/evener/internal/loopbackguard"
)

// TestMain isolates the launchcheck test package from the developer's real
// environment. XDG_CONFIG_HOME is pointed at a throwaway directory so anything
// resolving the evener config root (userdirs.DefaultConfigRoot — the
// providers.toml + credentials.toml location) sees an empty fixture rather than
// the user's real ~/.config/evener. Tests that need specific provider config
// set it (and OPENAI_BASE_URL / provider key envs) explicitly.
func TestMain(m *testing.M) {
	envRoot, err := os.MkdirTemp("", "evener-launchcheck-test-env-*")
	if err != nil {
		panic(err)
	}
	// Clear Evener's configuration and provider variables (including
	// EVENER_PROVIDERS_CONFIG and EVENER_STATE_DIR, the project/session state
	// override).
	for _, v := range loopbackguard.HostConfigEnvVars() {
		_ = os.Unsetenv(v.Name)
	}
	os.Setenv("HOME", envRoot)
	os.Setenv("XDG_CONFIG_HOME", envRoot+"/config")
	os.Setenv("XDG_STATE_HOME", envRoot+"/state")
	os.Setenv("XDG_CACHE_HOME", envRoot+"/cache")
	report := loopbackguard.ForTests()
	code := report(m.Run())
	os.RemoveAll(envRoot)
	os.Exit(code)
}

// TestHostConfigNeverReachesTheTestEnvironment pins that TestMain clears what a
// developer's shell or a CI host may export: a value left in place would
// configure these tests, and a provider key would let them use a real service.
func TestHostConfigNeverReachesTheTestEnvironment(t *testing.T) {
	loopbackguard.RequireHostConfigCleared(t)
}

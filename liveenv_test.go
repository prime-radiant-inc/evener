package evener_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars"
)

func TestLiveEnvStoreRequiresOptIn(t *testing.T) {
	home := t.TempDir()
	store := filepath.Join(home, ".config", "evener", "credentials.toml")
	writeTestFile(t, store, nil, 0o600)
	check := func(wantStore string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "scripts/live/with-live-env", append(args, "--", "env")...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + t.TempDir(), "GOENV=off",
			envvars.EVENERCredentialsConfig.Assignment("inherited.toml"),
		}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("with-live-env %v: %v", args, err)
		}
		child := make(map[string]string)
		for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
			key, value, _ := strings.Cut(line, "=")
			child[key] = value
		}
		if got, set := child[envvars.EVENERCredentialsConfig.Name]; got != wantStore || set != (wantStore != "") {
			t.Errorf("with-live-env %v: credentials override %q (set=%t), want %q", args, got, set, wantStore)
		}
		// Without an explicit store, credentials resolve beside providers.toml.
		private := child["HOME"]
		if private == "" || private == home || child[envvars.EVENERProvidersConfig.Name] != filepath.Join(private, "providers.toml") ||
			child[envvars.EVENERStateDir.Name] != filepath.Join(private, "state") {
			t.Errorf("with-live-env %v: provider configuration and state must stay under a private home", args)
		}
	}
	check("")
	dotenv := envvars.EVENERCredentialsConfig.Assignment("sourced.toml") + "\n" +
		envvars.EVENERProvidersConfig.Assignment("sourced-providers.toml") + "\n" +
		envvars.EVENERStateDir.Assignment("sourced-state") + "\n"
	writeTestFile(t, filepath.Join(home, "git", "prime-radiant", "serf", ".env"), []byte(dotenv), 0o600)
	check("")
	check(store, "--store")
}

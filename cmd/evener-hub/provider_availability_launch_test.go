package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestPrepareLocalSpawnRefusesAmbientHubOffDefault(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(tomlPath, []byte("[providers.work]\nbase = \"openai\"\napi_key = \"sk\"\ndisabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	launchRoot := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launchRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte("model = \"work/gpt-5.6\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{
		Registry: newTestRegistry(t, t.TempDir(), tomlPath, nil, nil),
		Spawner: &fakeRPCSpawner{launchModels: func(context.Context) ([]appwire.ModelDescriptor, error) {
			return []appwire.ModelDescriptor{{Provider: "work", Model: "gpt-5.6", InstanceDisabled: true}}, nil
		}},
		LaunchConfigRoot: launchRoot,
	}
	params := appwire.ThreadStartParams{CWD: dir}
	if _, err := prepareLocalSpawn(t.Context(), cfg, params); err == nil {
		t.Fatal("ambient hub-off launch default must require an explicit draft choice")
	}
	params.ModelProvider = "work"
	params.Model = "gpt-5.6"
	if _, err := prepareLocalSpawn(t.Context(), cfg, params); err != nil {
		t.Fatalf("explicit draft opt-in must remain launchable: %v", err)
	}
}

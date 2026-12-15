package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm/registry"
)

func TestHubSpawnerProviderAvailabilitySupported(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags string
		want  bool
	}{
		{name: "supported", flags: `["api-log","provider-availability"]`, want: true},
		{name: "older runtime", flags: `["api-log"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			argsPath := filepath.Join(dir, "args")
			t.Setenv("ARGS_OUT", argsPath)
			binary := filepath.Join(dir, "evener")
			script := "#!/bin/sh\nprintf '%s' \"$*\" > \"$ARGS_OUT\"\nprintf '{\"launch_flags\":" + tc.flags + "}\n'\n"
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			spawner := &HubSpawner{EvenerBinary: binary}
			got, err := spawner.ProviderAvailabilitySupported(context.Background())
			if err != nil || got != tc.want {
				t.Fatalf("ProviderAvailabilitySupported = %v, %v; want %v", got, err, tc.want)
			}
			args, err := os.ReadFile(argsPath)
			if err != nil || string(args) != "launch-check --protocol evener-appwire-v7 --json" {
				t.Fatalf("probe args = %q, %v", args, err)
			}
		})
	}
}

func TestInstances_SetDisabledRefusesUnsupportedRuntime(t *testing.T) {
	f := newInstancesFixture(t, map[string]string{"ANTHROPIC_API_KEY": "sk"})
	f.ctl.providerAvailabilitySupported = func(context.Context) (bool, error) { return false, nil }
	if err := f.ctl.SetDisabled(appwire.InstanceSetDisabledParams{Name: "anthropic", Disabled: true}); err == nil {
		t.Fatal("availability write must be refused by an unsupported selected runtime")
	}
	if _, err := os.Stat(f.tomlPath); !os.IsNotExist(err) {
		t.Fatalf("refused write changed providers.toml; Stat error = %v", err)
	}
}

func TestInstances_SetDisabledAllowsCompatibleRuntime(t *testing.T) {
	f := newInstancesFixture(t, map[string]string{"ANTHROPIC_API_KEY": "sk"})
	f.ctl.providerAvailabilitySupported = func(context.Context) (bool, error) { return true, nil }
	if err := f.ctl.SetDisabled(appwire.InstanceSetDisabledParams{Name: "anthropic", Disabled: true}); err != nil {
		t.Fatalf("compatible runtime refused availability: %v", err)
	}
	if !registry.BoolValue(authoredEntry(t, f.tomlPath, "anthropic").Disabled) {
		t.Fatal("compatible runtime did not persist disabled=true")
	}
}

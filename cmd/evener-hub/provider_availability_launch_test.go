package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func providerAvailabilityLaunchConfig(t *testing.T) hubcore.WebConfig {
	t.Helper()
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "providers.toml")
	config := "[providers.other]\nbase = \"openai\"\napi_key = \"sk\"\n[providers.work]\nbase = \"openai\"\napi_key = \"sk\"\ndisabled = true\n"
	if err := os.WriteFile(tomlPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	launchRoot := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launchRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	launch := "model = \"other/gpt-5.6\"\nreasoning_effort = \"low\"\nfast_cheap_model = \"work/gpt-5.6\"\nmodel_fallbacks = [\"work/gpt-5.6\", \"other/gpt-5.6\"]\n"
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launch), 0o600); err != nil {
		t.Fatal(err)
	}
	return hubcore.WebConfig{
		Registry: newTestRegistry(t, t.TempDir(), tomlPath, nil, nil),
		Spawner: &fakeRPCSpawner{launchModels: func(context.Context) ([]appwire.ModelDescriptor, error) {
			return []appwire.ModelDescriptor{
				{Provider: "other", Model: "gpt-5.6"},
				{Provider: "other", Model: "gpt-5"},
				{Provider: "work", Model: "gpt-5.6", InstanceDisabled: true},
			}, nil
		}},
		LaunchConfigRoot: launchRoot,
	}
}

func TestSessionSpawnInheritsOnlyEnabledProvider(t *testing.T) {
	cfg := providerAvailabilityLaunchConfig(t)
	ctx, binding := sessionSpawnStarter(t)
	parent := appwire.Thread{CWD: t.TempDir(), Evener: appwire.EvenerThread{
		Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Access: appwire.SessionAccess("off", nil), DefaultReasoningEffort: "medium",
	}}
	for _, tc := range []struct{ provider, model, effort, wantModel, wantEffort string }{
		{"work", "gpt-5.6", "high", "other/gpt-5.6", "low"},
		{"work", "gpt-5.6", "", "other/gpt-5.6", "low"},
		{"other", "gpt-5", "high", "other/gpt-5", "high"},
		{"other", "gpt-5", "", "other/gpt-5", "medium"},
	} {
		parent.Evener.Profile, parent.ModelProvider = tc.provider, tc.model
		parent.Evener.ReasoningEffort = tc.effort
		params, err := sessionSpawnParams(binding, parent, appwire.SessionSpawnRequest{Task: "review", ClientMutationID: "call-1"})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := prepareLocalSpawn(ctx, cfg, params)
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.modelRef.Qualified(); got != tc.wantModel || plan.resolved.Effective.ReasoningEffort != tc.wantEffort {
			t.Errorf("parent %s/%s effort %q: got %s at %s, want %s at %s", tc.provider, tc.model, tc.effort, got, plan.resolved.Effective.ReasoningEffort, tc.wantModel, tc.wantEffort)
		}
	}
}

func TestPrepareLocalSpawnFiltersInheritedSecondaryProviders(t *testing.T) {
	cfg := providerAvailabilityLaunchConfig(t)
	params := appwire.ThreadStartParams{CWD: t.TempDir(), ModelProvider: "other", Model: "gpt-5.6"}
	plan, err := prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil {
		t.Fatal(err)
	}
	if plan.resolved.Effective.FastCheapModel != "" {
		t.Fatalf("FastCheapModel = %q, want the disabled inherited value cleared", plan.resolved.Effective.FastCheapModel)
	}
	if fallbacks := plan.resolved.Effective.ModelFallbacks; fallbacks == nil || len(*fallbacks) != 1 || (*fallbacks)[0] != "other/gpt-5.6" {
		t.Fatalf("ModelFallbacks = %v, want only the enabled primary instance", fallbacks)
	}

	params.LaunchOverrides = &appwire.LaunchConfigLayer{FastCheapModel: "work/gpt-5.6", ModelFallbacks: []string{"work/gpt-5.6"}}
	plan, err = prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil {
		t.Fatal(err)
	}
	if plan.resolved.Effective.FastCheapModel != "work/gpt-5.6" || plan.resolved.Effective.ModelFallbacks == nil || len(*plan.resolved.Effective.ModelFallbacks) != 1 {
		t.Fatalf("explicit secondary opt-ins were not preserved: %+v", plan.resolved.Effective)
	}
}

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
	ctx, _ := sessionSpawnStarter(t)
	params.ModelProvider, params.Model = "", "work/gpt-5.6"
	if _, err := prepareLocalSpawn(ctx, cfg, params); err == nil {
		t.Fatal("agent inherited a disabled provider with no enabled default")
	}
}

func TestPrepareLocalSpawnKeepsFullIDFallbackServedByPrimary(t *testing.T) {
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "providers.toml")
	config := "[providers.openrouter]\nbase = \"openai\"\napi_key = \"sk\"\n" +
		"[providers.openrouter.models.\"anthropic/claude-opus-5\"]\ncontext_window = 200000\n" +
		"[providers.anthropic]\nbase = \"anthropic\"\napi_key = \"sk\"\ndisabled = true\n"
	if err := os.WriteFile(tomlPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	launchRoot := filepath.Join(dir, "launch")
	if err := os.MkdirAll(launchRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	launch := "model = \"openrouter/anthropic/claude-opus-5\"\n" +
		"model_fallbacks = [\"anthropic/claude-opus-5\", \"anthropic/claude-sonnet-4-5\"]\n"
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launch), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{
		Registry: newTestRegistry(t, t.TempDir(), tomlPath, nil, nil),
		Spawner: &fakeRPCSpawner{launchModels: func(context.Context) ([]appwire.ModelDescriptor, error) {
			return []appwire.ModelDescriptor{
				{Provider: "openrouter", Model: "anthropic/claude-opus-5"},
				{Provider: "anthropic", Model: "claude-opus-5", InstanceDisabled: true},
			}, nil
		}},
		LaunchConfigRoot: launchRoot,
	}
	params := appwire.ThreadStartParams{CWD: dir}
	plan, err := prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil {
		t.Fatal(err)
	}
	fallbacks := plan.resolved.Effective.ModelFallbacks
	if fallbacks == nil || len(*fallbacks) != 1 || (*fallbacks)[0] != "anthropic/claude-opus-5" {
		t.Fatalf("ModelFallbacks = %v, want only the full ID served by the primary instance", fallbacks)
	}
}

func TestPrepareLocalSpawnQualifiesFullIDFastCheapServedByPrimary(t *testing.T) {
	for _, tc := range []struct {
		name              string
		anthropicDisabled bool
		want              string
	}{
		{
			name:              "disabled prefix routes through the primary instance",
			anthropicDisabled: true,
			want:              "openrouter/anthropic/claude-opus-5",
		},
		{
			name:              "enabled cross-instance ref keeps its provider",
			anthropicDisabled: false,
			want:              "anthropic/claude-opus-5",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tomlPath := filepath.Join(dir, "providers.toml")
			disabled := ""
			if tc.anthropicDisabled {
				disabled = "disabled = true\n"
			}
			config := "[providers.openrouter]\nbase = \"openai\"\napi_key = \"sk\"\n" +
				"[providers.openrouter.models.\"anthropic/claude-opus-5\"]\ncontext_window = 200000\n" +
				"[providers.anthropic]\nbase = \"anthropic\"\napi_key = \"sk\"\n" + disabled
			if err := os.WriteFile(tomlPath, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			launchRoot := filepath.Join(dir, "launch")
			if err := os.MkdirAll(launchRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			launch := "model = \"openrouter/anthropic/claude-opus-5\"\n" +
				"fast_cheap_model = \"anthropic/claude-opus-5\"\n"
			if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte(launch), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := hubcore.WebConfig{
				Registry: newTestRegistry(t, t.TempDir(), tomlPath, nil, nil),
				Spawner: &fakeRPCSpawner{launchModels: func(context.Context) ([]appwire.ModelDescriptor, error) {
					return []appwire.ModelDescriptor{
						{Provider: "openrouter", Model: "anthropic/claude-opus-5"},
						{Provider: "anthropic", Model: "claude-opus-5", InstanceDisabled: tc.anthropicDisabled},
					}, nil
				}},
				LaunchConfigRoot: launchRoot,
			}
			plan, err := prepareLocalSpawn(t.Context(), cfg, appwire.ThreadStartParams{CWD: dir})
			if err != nil {
				t.Fatal(err)
			}
			if got := plan.resolved.Effective.FastCheapModel; got != tc.want {
				t.Fatalf("FastCheapModel = %q, want %q", got, tc.want)
			}
		})
	}
}

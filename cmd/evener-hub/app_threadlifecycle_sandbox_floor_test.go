package hub

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/rendezvous"
)

func TestHostSandboxFloor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		host   string
		launch string
		wantOK bool
	}{
		{"host unset", "", "", true},
		{"host off", "off", "off", true},
		{"launch unset inherits", "restricted", "", true},
		{"launch matches", "restricted", "restricted", true},
		{"launch off", "restricted", "off", false},
		{"launch weakens reads", "restricted", "workspace-write", false},
		{"launch tightens writes", "workspace-write", "read-only", true},
		{"incomparable modes", "read-only", "restricted", false},
		{"launch tightens", "workspace-write", "restricted", true},
		{"invalid host mode keeps spawn diagnostics", "restrcted", "off", true},
		{"invalid launch mode", "restricted", "restrcted", false},
		{"whitespace launch mode", "restricted", "   ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved := launchconfig.Resolved{Layers: map[launchconfig.LayerName]launchconfig.Layer{
				launchconfig.LayerGlobal: {Sandbox: tc.host},
				launchconfig.LayerLaunch: {Sandbox: tc.launch},
			}}
			err := enforceHostSandboxFloor(resolved)
			if tc.wantOK && err != nil {
				t.Fatalf("enforceHostSandboxFloor(%q, %q): %v", tc.host, tc.launch, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("enforceHostSandboxFloor(%q, %q) accepted a weaker launch", tc.host, tc.launch)
			}
		})
	}
}

func TestThreadStartRefusesLaunchSandboxWeakerThanHost(t *testing.T) {
	for _, tc := range []struct {
		name   string
		launch string
	}{
		{"weaker mode", "off"},
		{"unparseable mode", "restrcted"},
		{"whitespace-only mode", "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolve := hubResolveLaunch
			hubResolveLaunch = func(string, string, launchconfig.Layer) (launchconfig.Resolved, error) {
				return launchconfig.Resolved{
					Effective: launchconfig.Layer{Model: "openai/gpt-5", Sandbox: tc.launch},
					Layers: map[launchconfig.LayerName]launchconfig.Layer{
						launchconfig.LayerGlobal: {Sandbox: "restricted"},
						launchconfig.LayerLaunch: {Sandbox: tc.launch},
					},
				}, nil
			}
			t.Cleanup(func() { hubResolveLaunch = resolve })

			spawned := false
			cfg := hubcore.WebConfig{
				LaunchConfigRoot: t.TempDir(),
				Spawner: &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
					spawned = true
					return rendezvous.Entry{}, appwire.Unavailable("stop after spawn")
				}},
			}
			_, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
				Model:           "openai/gpt-5",
				CWD:             t.TempDir(),
				LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: tc.launch},
			})
			if spawned {
				t.Fatal("a refused launch override reached the spawner")
			}
			wire, _ := wireErrorData(t, err)
			if wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("refusal code=%d, want %d: %v", wire.Code, appwire.CodeInvalidParams, err)
			}
		})
	}
}

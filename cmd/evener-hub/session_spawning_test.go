package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/testfs"
)

func TestLaunchController_SessionSpawningGlobalDefaultOff(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	got, err := c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.SessionSpawning == nil || *got.Effective.SessionSpawning {
		t.Fatalf("Effective.SessionSpawning = %v, want builtin false", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != string(launchconfig.LayerBuiltin) {
		t.Fatalf("provenance = %q, want builtin", got.Provenance["session_spawning"])
	}
}

func TestLaunchController_SetLayer_SessionSpawningGlobalRoundtrip(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	off := false
	resolved, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &off},
	})
	if err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	if resolved.Effective.SessionSpawning == nil || *resolved.Effective.SessionSpawning {
		t.Fatalf("SetLayer Effective.SessionSpawning = %v, want explicit false", resolved.Effective.SessionSpawning)
	}
	got, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
	if err != nil {
		t.Fatalf("GetLayer: %v", err)
	}
	if got.SessionSpawning == nil || *got.SessionSpawning {
		t.Fatalf("GetLayer SessionSpawning = %v, want explicit false", got.SessionSpawning)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal global layer: %v", err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode global layer: %v", err)
	}
	if string(obj["sessionSpawning"]) != "false" {
		t.Fatalf("wire sessionSpawning = %s, want false (raw %s)", obj["sessionSpawning"], raw)
	}
}

func TestLaunchController_Resolve_SessionSpawningLaunchOverrideWins(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	on, off := true, false
	if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &on},
	}); err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	got, err := c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.SessionSpawning == nil || !*got.Effective.SessionSpawning {
		t.Fatalf("Effective.SessionSpawning = %v, want global true", got.Effective.SessionSpawning)
	}
	got, err = c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{
		CWD:             cwd,
		LaunchOverrides: &appwire.LaunchConfigLayer{SessionSpawning: &off},
	})
	if err != nil {
		t.Fatalf("Resolve with override: %v", err)
	}
	if got.Effective.SessionSpawning == nil || *got.Effective.SessionSpawning {
		t.Fatalf("Effective.SessionSpawning = %v, want explicit launch false", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != string(launchconfig.LayerLaunch) {
		t.Fatalf("provenance = %q, want launch", got.Provenance["session_spawning"])
	}

	if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &off},
	}); err != nil {
		t.Fatalf("SetLayer off: %v", err)
	}
	got, err = c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{
		CWD:             cwd,
		LaunchOverrides: &appwire.LaunchConfigLayer{SessionSpawning: &on},
	})
	if err != nil {
		t.Fatalf("Resolve with true override: %v", err)
	}
	if got.Effective.SessionSpawning == nil || !*got.Effective.SessionSpawning {
		t.Fatalf("Effective.SessionSpawning = %v, want explicit launch true", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != string(launchconfig.LayerLaunch) {
		t.Fatalf("provenance = %q, want launch", got.Provenance["session_spawning"])
	}
}

func TestLaunchController_SetLayer_RejectsProjectSessionSpawning(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	paths, pathErr := launchconfig.PathsFor(stateRoot, cwd)
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	on, off := true, false
	for _, value := range []*bool{&on, &off} {
		_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
			CWD: cwd, Layer: "project",
			Config: appwire.LaunchConfigLayer{SessionSpawning: value},
		})
		if !errors.Is(err, errSessionSpawningScope) {
			t.Fatalf("value %v: SetLayer error = %v, want scope rejection", *value, err)
		}
		if _, statErr := os.Stat(paths.ProjectFile); !os.IsNotExist(statErr) {
			t.Fatalf("value %v: project layer was persisted, stat error = %v", *value, statErr)
		}
	}
}

func TestBuildSpawnArgsSessionSpawning(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name  string
		value *bool
		want  bool
	}{
		{name: "enabled", value: &on, want: true},
		{name: "disabled", value: &off, want: false},
		{name: "unset", value: nil, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := buildSpawnArgs(hubcore.SpawnRequest{
				Resolved: launchconfig.Resolved{Effective: launchconfig.Layer{SessionSpawning: tc.value}},
			})
			if got := slices.Contains(args, "--session-spawning"); got != tc.want {
				t.Fatalf("args = %v, --session-spawning present = %v, want %v", args, got, tc.want)
			}
		})
	}
	t.Run("acp harness", func(t *testing.T) {
		args := buildSpawnArgs(hubcore.SpawnRequest{
			ACPHarness: "pi",
			Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{SessionSpawning: &on}},
		})
		if slices.Contains(args, "--session-spawning") {
			t.Fatalf("acp args = %v, native session-spawning flag must not be emitted", args)
		}
	})
}

func TestBuildResumeArgsNeverCarriesSessionSpawning(t *testing.T) {
	on := true
	for _, layer := range []launchconfig.LayerName{launchconfig.LayerGlobal, launchconfig.LayerLaunch, ""} {
		args := buildResumeArgs(hubcore.ResumeRequest{
			SessionID: "sess",
			Resolved: launchconfig.Resolved{
				Effective:  launchconfig.Layer{SessionSpawning: &on},
				Provenance: map[string]launchconfig.LayerName{"session_spawning": layer},
			},
		})
		if slices.Contains(args, "--session-spawning") {
			t.Fatalf("layer %q: session-spawning leaked into resume args: %v", layer, args)
		}
	}
}

func TestResumeRequestCarriesNoSessionSpawningLaunchLayer(t *testing.T) {
	launchRoot := t.TempDir()
	cwd := t.TempDir()
	c := newHubLaunchController(launchRoot, false)
	on := true
	if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &on},
	}); err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	past := hubcore.NewPastIndex("")
	id := identifier.MustNewSessionID()
	past.SeedForTest([]schema.SessionMeta{{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-test",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: cwd},
	}})
	req, err := resumeRequestForConfig(hubcore.WebConfig{Past: past, LaunchConfigRoot: launchRoot}, id)
	if err != nil {
		t.Fatalf("resumeRequestForConfig: %v", err)
	}
	if req.Resolved.Effective.SessionSpawning != nil {
		t.Fatalf("resume Resolved.SessionSpawning = %v, want nil", req.Resolved.Effective.SessionSpawning)
	}
	if args := buildResumeArgs(req); slices.Contains(args, "--session-spawning") {
		t.Fatalf("resume argv %v, want no session-spawning token", args)
	}
}

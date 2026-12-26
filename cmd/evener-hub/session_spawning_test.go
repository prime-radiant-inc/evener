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

func TestLaunchController_SessionSpawningDefaultAndGlobalRoundtrip(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	ctx := context.Background()
	off := false

	fresh, err := c.GetLayer(ctx, appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
	if err != nil {
		t.Fatalf("GetLayer fresh: %v", err)
	}
	if fresh.SessionSpawning != nil {
		t.Fatalf("fresh global SessionSpawning = %v, want unset", *fresh.SessionSpawning)
	}
	if got := rawSessionSpawning(t, fresh); got != "" {
		t.Fatalf("fresh global wire sessionSpawning = %q, want omitted", got)
	}

	resolved, err := c.Resolve(ctx, appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve fresh: %v", err)
	}
	if resolved.Effective.SessionSpawning == nil || *resolved.Effective.SessionSpawning {
		t.Fatalf("fresh Effective.SessionSpawning = %v, want builtin false", resolved.Effective.SessionSpawning)
	}
	if got := resolved.Provenance[launchconfig.SessionSpawningField]; got != string(launchconfig.LayerBuiltin) {
		t.Fatalf("fresh provenance = %q, want builtin", got)
	}

	saved, err := c.SetLayer(ctx, appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &off},
	})
	if err != nil {
		t.Fatalf("SetLayer explicit false: %v", err)
	}
	if saved.Effective.SessionSpawning == nil || *saved.Effective.SessionSpawning {
		t.Fatalf("saved Effective.SessionSpawning = %v, want explicit false", saved.Effective.SessionSpawning)
	}
	if got := saved.Provenance[launchconfig.SessionSpawningField]; got != string(launchconfig.LayerGlobal) {
		t.Fatalf("saved provenance = %q, want global", got)
	}

	got, err := c.GetLayer(ctx, appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
	if err != nil {
		t.Fatalf("GetLayer after save: %v", err)
	}
	if got.SessionSpawning == nil || *got.SessionSpawning {
		t.Fatalf("loaded global SessionSpawning = %v, want explicit false", got.SessionSpawning)
	}
	if raw := rawSessionSpawning(t, got); raw != "false" {
		t.Fatalf("loaded global wire sessionSpawning = %q, want false", raw)
	}
}

func rawSessionSpawning(t *testing.T, layer appwire.LaunchConfigLayer) string {
	t.Helper()
	raw, err := json.Marshal(layer)
	if err != nil {
		t.Fatalf("marshal launch layer: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode launch layer: %v", err)
	}
	return string(fields["sessionSpawning"])
}

func TestLaunchController_SessionSpawningRejectsProjectLayer(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	paths, err := launchconfig.PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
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
		name    string
		harness string
		value   *bool
		want    bool
	}{
		{name: "native enabled", value: &on, want: true},
		{name: "native disabled", value: &off, want: false},
		{name: "acp enabled", harness: "pi", value: &on, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := buildSpawnArgs(hubcore.SpawnRequest{
				ACPHarness: tc.harness,
				Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{SessionSpawning: tc.value}},
			})
			if got := slices.Contains(args, "--session-spawning"); got != tc.want {
				t.Fatalf("args = %v, --session-spawning present = %v, want %v", args, got, tc.want)
			}
		})
	}
}

func TestBuildResumeArgsSessionSpawning(t *testing.T) {
	on := true
	for _, layer := range []launchconfig.LayerName{launchconfig.LayerGlobal, launchconfig.LayerLaunch, ""} {
		args := buildResumeArgs(hubcore.ResumeRequest{
			SessionID: "sess",
			Resolved: launchconfig.Resolved{
				Effective:  launchconfig.Layer{SessionSpawning: &on},
				Provenance: map[string]launchconfig.LayerName{launchconfig.SessionSpawningField: layer},
			},
		})
		if slices.Contains(args, "--session-spawning") {
			t.Fatalf("layer %q: session-spawning leaked into resume args: %v", layer, args)
		}
	}

	launchRoot := t.TempDir()
	cwd := t.TempDir()
	c := newHubLaunchController(launchRoot, false)
	saved, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &on},
	})
	if err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	if saved.Effective.SessionSpawning == nil || !*saved.Effective.SessionSpawning {
		t.Fatalf("saved global SessionSpawning = %v, want true", saved.Effective.SessionSpawning)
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
	// The resumed daemon restores the session's saved state, so the current
	// global default must not be injected as a fresh launch layer.
	if req.Resolved.Effective.SessionSpawning != nil {
		t.Fatalf("resume Resolved.SessionSpawning = %v, want nil", req.Resolved.Effective.SessionSpawning)
	}
	if args := buildResumeArgs(req); slices.Contains(args, "--session-spawning") {
		t.Fatalf("resume argv %v, want no session-spawning token", args)
	}
}

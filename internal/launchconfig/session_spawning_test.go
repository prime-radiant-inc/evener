package launchconfig

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSessionSpawningSchema(t *testing.T) {
	opts := LaunchOptionSchema()
	idx := indexOption(opts, "session_spawning")
	if idx < 0 {
		t.Fatal("session_spawning is not in the launch option schema")
	}
	opt := opts[idx]
	if opt.WireField != "sessionSpawning" {
		t.Fatalf("WireField = %q, want sessionSpawning", opt.WireField)
	}
	if opt.Kind != LaunchControlBoolean {
		t.Fatalf("Kind = %q, want %q", opt.Kind, LaunchControlBoolean)
	}
	if !opt.PerLaunch {
		t.Fatal("session_spawning must be offered per launch")
	}
	if !slices.Equal(opt.DefaultableLayers, []LaunchLayerSupport{LaunchLayerGlobal}) {
		t.Fatalf("defaultable layers = %v, want [global]", opt.DefaultableLayers)
	}
	if !opt.DriverSupport["evener"] || len(opt.DriverSupport) != 1 {
		t.Fatalf("DriverSupport = %v, want evener only", opt.DriverSupport)
	}
	if opt.BuiltinDefaultBool == nil || *opt.BuiltinDefaultBool {
		t.Fatalf("BuiltinDefaultBool = %v, want explicit false default", opt.BuiltinDefaultBool)
	}
	if !AllowsLayer("session_spawning", LayerGlobal) {
		t.Fatal("global layer should allow session_spawning")
	}
	if !AllowsLayer("session_spawning", LayerLaunch) {
		t.Fatal("launch layer should allow session_spawning")
	}
	if AllowsLayer("session_spawning", LayerRepo) || AllowsLayer("session_spawning", LayerProject) {
		t.Fatal("repo/project layers must not allow session_spawning")
	}
}

func TestMergeSessionSpawning(t *testing.T) {
	on, off := true, false

	got, diags := mergeLayers(map[LayerName]Layer{
		LayerGlobal: {SessionSpawning: &on},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if got.Effective.SessionSpawning == nil || !*got.Effective.SessionSpawning {
		t.Fatalf("effective = %v, want true", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != LayerGlobal {
		t.Fatalf("provenance = %q, want global", got.Provenance["session_spawning"])
	}

	got, diags = mergeLayers(map[LayerName]Layer{
		LayerGlobal: {SessionSpawning: &on},
		LayerLaunch: {SessionSpawning: &off},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if got.Effective.SessionSpawning == nil || *got.Effective.SessionSpawning {
		t.Fatalf("effective = %v, want explicit launch false", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != LayerLaunch {
		t.Fatalf("provenance = %q, want launch", got.Provenance["session_spawning"])
	}

	got, diags = mergeLayers(map[LayerName]Layer{
		LayerGlobal: {SessionSpawning: &off},
		LayerLaunch: {SessionSpawning: &on},
	})
	if len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if got.Effective.SessionSpawning == nil || !*got.Effective.SessionSpawning {
		t.Fatalf("effective = %v, want explicit launch true", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != LayerLaunch {
		t.Fatalf("provenance = %q, want launch", got.Provenance["session_spawning"])
	}

	for _, layer := range []LayerName{LayerRepo, LayerProject} {
		for _, value := range []*bool{&on, &off} {
			got, diags = mergeLayers(map[LayerName]Layer{layer: {SessionSpawning: value}})
			if got.Effective.SessionSpawning != nil {
				t.Fatalf("layer %q value leaked into effective: %v", layer, *got.Effective.SessionSpawning)
			}
			if len(diags) != 1 || diags[0].Field != "session_spawning" || diags[0].Layer != layer {
				t.Fatalf("layer %q value %v diagnostics = %v, want one session_spawning diagnostic", layer, *value, diags)
			}
		}
	}
}

func TestSessionSpawningToArgs(t *testing.T) {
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
			args := ToArgs(Resolved{Effective: Layer{SessionSpawning: tc.value}})
			if got := slices.Contains(args, "--session-spawning"); got != tc.want {
				t.Fatalf("args = %v, --session-spawning present = %v, want %v", args, got, tc.want)
			}
		})
	}
}

func TestSessionSpawningWireRoundTrip(t *testing.T) {
	off := false
	wire := ToWire(Layer{SessionSpawning: &off})
	if wire.SessionSpawning == nil || *wire.SessionSpawning {
		t.Fatalf("wire value = %v, want explicit false", wire.SessionSpawning)
	}
	got := FromWire(wire)
	if got.SessionSpawning == nil || *got.SessionSpawning {
		t.Fatalf("round trip = %v, want explicit false", got.SessionSpawning)
	}
	if unset := FromWire(ToWire(Layer{})); unset.SessionSpawning != nil {
		t.Fatalf("unset round trip = %v, want nil", unset.SessionSpawning)
	}
}

func TestSessionSpawningSavesToLayer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "launch.toml")
	off := false
	if err := SaveLayer(path, Layer{SessionSpawning: &off}); err != nil {
		t.Fatalf("SaveLayer: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(raw), "session_spawning = false") {
		t.Fatalf("saved layer does not carry session_spawning: %s", raw)
	}
	got, err := LoadLayer(path)
	if err != nil {
		t.Fatalf("LoadLayer: %v", err)
	}
	if got.SessionSpawning == nil || *got.SessionSpawning {
		t.Fatalf("loaded = %v, want explicit false", got.SessionSpawning)
	}
}

func TestSessionSpawningRuntimeDefaultOff(t *testing.T) {
	resolved, _ := mergeLayers(nil)
	got := ApplyRuntimeDefaults(resolved, func(string) string { return "" }, LaunchOptionSchema())
	if got.Effective.SessionSpawning == nil || *got.Effective.SessionSpawning {
		t.Fatalf("Effective.SessionSpawning = %v, want builtin false", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != LayerBuiltin {
		t.Fatalf("provenance = %q, want builtin", got.Provenance["session_spawning"])
	}

	on := true
	resolved, _ = mergeLayers(map[LayerName]Layer{LayerGlobal: {SessionSpawning: &on}})
	got = ApplyRuntimeDefaults(resolved, func(string) string { return "" }, LaunchOptionSchema())
	if got.Effective.SessionSpawning == nil || !*got.Effective.SessionSpawning {
		t.Fatalf("Effective.SessionSpawning = %v, want global true", got.Effective.SessionSpawning)
	}
	if got.Provenance["session_spawning"] != LayerGlobal {
		t.Fatalf("provenance = %q, want global", got.Provenance["session_spawning"])
	}
}

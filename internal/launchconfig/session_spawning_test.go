package launchconfig

import (
	"slices"
	"testing"
)

func TestSessionSpawningSchema(t *testing.T) {
	opts := LaunchOptionSchema()
	idx := indexOption(opts, SessionSpawningField)
	if idx < 0 {
		t.Fatal("session_spawning missing from schema")
	}
	opt := opts[idx]
	if opt.WireField != "sessionSpawning" || opt.Kind != LaunchControlBoolean || !opt.PerLaunch ||
		!slices.Equal(opt.DefaultableLayers, []LaunchLayerSupport{LaunchLayerGlobal}) ||
		!opt.DriverSupport["evener"] || len(opt.DriverSupport) != 1 ||
		opt.BuiltinDefaultBool == nil || *opt.BuiltinDefaultBool {
		t.Fatalf("session_spawning schema = %+v, want evener-only boolean with global default false and per-launch choice", opt)
	}
	for _, tc := range []struct {
		layer LayerName
		want  bool
	}{
		{layer: LayerGlobal, want: true},
		{layer: LayerLaunch, want: true},
		{layer: LayerRepo, want: false},
		{layer: LayerProject, want: false},
	} {
		if got := AllowsLayer(SessionSpawningField, tc.layer); got != tc.want {
			t.Errorf("AllowsLayer(%q) = %v, want %v", tc.layer, got, tc.want)
		}
	}
}

func TestMergeSessionSpawning(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name         string
		layers       map[LayerName]Layer
		want         *bool
		wantProv     LayerName
		ignoredLayer LayerName
	}{
		{
			name:     "global on",
			layers:   map[LayerName]Layer{LayerGlobal: {SessionSpawning: &on}},
			want:     &on,
			wantProv: LayerGlobal,
		},
		{
			name: "launch off overrides global on",
			layers: map[LayerName]Layer{
				LayerGlobal: {SessionSpawning: &on},
				LayerLaunch: {SessionSpawning: &off},
			},
			want:     &off,
			wantProv: LayerLaunch,
		},
		{
			name: "launch on overrides global off",
			layers: map[LayerName]Layer{
				LayerGlobal: {SessionSpawning: &off},
				LayerLaunch: {SessionSpawning: &on},
			},
			want:     &on,
			wantProv: LayerLaunch,
		},
		{name: "repo true ignored", layers: map[LayerName]Layer{LayerRepo: {SessionSpawning: &on}}, ignoredLayer: LayerRepo},
		{name: "repo false ignored", layers: map[LayerName]Layer{LayerRepo: {SessionSpawning: &off}}, ignoredLayer: LayerRepo},
		{name: "project true ignored", layers: map[LayerName]Layer{LayerProject: {SessionSpawning: &on}}, ignoredLayer: LayerProject},
		{name: "project false ignored", layers: map[LayerName]Layer{LayerProject: {SessionSpawning: &off}}, ignoredLayer: LayerProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, diags := mergeLayers(tc.layers)
			if tc.ignoredLayer != "" {
				checkSessionSpawning(t, "effective", got.Effective.SessionSpawning, nil)
				if len(diags) != 1 || diags[0].Field != SessionSpawningField || diags[0].Layer != tc.ignoredLayer {
					t.Fatalf("diagnostics = %v, want one %s diagnostic at %s", diags, SessionSpawningField, tc.ignoredLayer)
				}
				return
			}
			if len(diags) != 0 {
				t.Fatalf("unexpected diagnostics: %v", diags)
			}
			checkSessionSpawning(t, "effective", got.Effective.SessionSpawning, tc.want)
			if got.Provenance[SessionSpawningField] != tc.wantProv {
				t.Fatalf("provenance = %q, want %q", got.Provenance[SessionSpawningField], tc.wantProv)
			}
		})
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

func checkSessionSpawning(t *testing.T, what string, got, want *bool) {
	t.Helper()
	if boolPtrEq(got, want) {
		return
	}
	describe := func(value *bool) string {
		if value == nil {
			return "unset"
		}
		if *value {
			return "true"
		}
		return "false"
	}
	t.Fatalf("%s = %s, want %s", what, describe(got), describe(want))
}

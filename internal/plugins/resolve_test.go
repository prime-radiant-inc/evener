package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	agentplugin "primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/bundled"
)

func TestResolveForLaunch_Contract(t *testing.T) {
	tests := []struct {
		name  string
		check func(t *testing.T, root string, m *Manager)
	}{
		{
			name: "selection presence and load order",
			check: func(t *testing.T, root string, m *Manager) {
				a := filepath.Join(root, "alpha")
				b := filepath.Join(root, "beta")
				writePlugin(t, a, "alpha", nil)
				writePlugin(t, b, "beta", nil)

				all := resolvePlugins(t, m, []string{a, b}, nil)
				assertCandidateNames(t, all, []string{"alpha", "beta"})
				assertStrings(t, all.SelectedDirs, []string{a, b})

				none := []string{}
				empty := resolvePlugins(t, m, []string{a, b}, &none)
				assertStrings(t, empty.SelectedDirs, []string{})
				if err := empty.ValidateSelection(); err != nil {
					t.Fatal(err)
				}

				names := []string{"beta", "alpha"}
				one := resolvePlugins(t, m, []string{a, b}, &names)
				assertStrings(t, one.SelectedDirs, []string{a, b})
				if !one.Candidates[0].Selected || !one.Candidates[1].Selected {
					t.Fatalf("candidates not selected: %+v", one.Candidates)
				}
			},
		},
		{
			name: "explicit precedence and deterministic registry order",
			check: func(t *testing.T, root string, m *Manager) {
				explicit := filepath.Join(root, "explicit")
				zeta := filepath.Join(root, "zeta")
				alpha := filepath.Join(root, "alpha-installed")
				writePlugin(t, explicit, "same", nil)
				writePlugin(t, filepath.Join(root, "same-installed"), "same", nil)
				writePlugin(t, zeta, "zeta", nil)
				writePlugin(t, alpha, "alpha", nil)
				saveTestRegistry(t, m, map[string][]InstallEntry{
					"zeta@m":  {{InstallPath: zeta, Version: "2", Enabled: true}},
					"same@m":  {{InstallPath: filepath.Join(root, "same-installed"), Version: "3", Enabled: true}},
					"alpha@m": {{InstallPath: alpha, Version: "1", Enabled: true}},
				})

				got := resolvePlugins(t, m, []string{explicit}, nil)
				assertCandidateNames(t, got, []string{"same", "alpha", "zeta"})
				assertStrings(t, got.SelectedDirs, []string{explicit, alpha, zeta})
				dup := got.Diagnostics[0]
				if len(got.Diagnostics) != 1 || dup.Name != "same" || !strings.Contains(dup.Message, "duplicate") {
					t.Fatalf("duplicate diagnostic = %+v", got.Diagnostics)
				}
				installed := filepath.Join(root, "same-installed")
				explicitAt, installedAt := strings.Index(dup.Message, explicit), strings.Index(dup.Message, installed)
				if explicitAt < 0 || installedAt < 0 || explicitAt > installedAt {
					t.Fatalf("duplicate diagnostic = %+v, want every competing path with the winner first", dup)
				}
			},
		},
		{
			name: "enabled-by-default, disabled-by-default, and broken registry entries",
			check: func(t *testing.T, root string, m *Manager) {
				good := filepath.Join(root, "good")
				optional := filepath.Join(root, "optional")
				broken := filepath.Join(root, "broken")
				writePlugin(t, good, "good", nil)
				writePlugin(t, optional, "optional", nil)
				os.MkdirAll(broken, 0o755)
				saveTestRegistry(t, m, map[string][]InstallEntry{
					"good@m":     {{InstallPath: good, Version: "2", Enabled: true}},
					"optional@m": {{InstallPath: optional, Version: "3", Enabled: false}},
					"broken@m":   {{InstallPath: broken, Version: "4", Enabled: true}},
				})

				// Omitted selection takes the defaults: the on-by-default
				// plugin is selected, the off-by-default one is listed but
				// unselected, and a broken entry stays a diagnostic.
				got := resolvePlugins(t, m, nil, nil)
				assertCandidateNames(t, got, []string{"good", "optional"})
				assertStrings(t, got.SelectedDirs, []string{good})
				if !got.Candidates[0].Selected {
					t.Errorf("enabled-by-default candidate not selected: %+v", got.Candidates[0])
				}
				if got.Candidates[1].Selected {
					t.Errorf("disabled-by-default candidate selected: %+v", got.Candidates[1])
				}
				if len(got.Diagnostics) != 1 || got.Diagnostics[0].Name != "broken" || got.Diagnostics[0].Source != LaunchPluginSourceInstalled {
					t.Fatalf("broken diagnostic = %+v", got.Diagnostics)
				}

				// A session allow-list can turn on a plugin whose default is
				// off, without changing the registry.
				names := []string{"optional"}
				on := resolvePlugins(t, m, nil, &names)
				if err := on.ValidateSelection(); err != nil {
					t.Fatalf("disabled-by-default plugin not selectable: %v", err)
				}
				assertStrings(t, on.SelectedDirs, []string{optional})
			},
		},
		{
			name: "an off-by-default plugin cannot shadow an on-by-default one",
			check: func(t *testing.T, root string, m *Manager) {
				// The off-by-default entry sorts first by plugin name and
				// shares the manifest name of the on-by-default one. The
				// on-by-default copy must stay the winner, the way it was when
				// only enabled entries were candidates.
				optional := filepath.Join(root, "aaa-optional")
				enabled := filepath.Join(root, "zzz-enabled")
				writePlugin(t, optional, "shared", nil)
				writePlugin(t, enabled, "shared", nil)
				saveTestRegistry(t, m, map[string][]InstallEntry{
					"aaa-optional@m": {{InstallPath: optional, Version: "1", Enabled: false}},
					"zzz-enabled@m":  {{InstallPath: enabled, Version: "2", Enabled: true}},
				})

				got := resolvePlugins(t, m, nil, nil)
				assertCandidateNames(t, got, []string{"shared"})
				if got.Candidates[0].Path != enabled || !got.Candidates[0].Selected {
					t.Fatalf("candidate = %+v, want the on-by-default copy %s", got.Candidates[0], enabled)
				}
				assertStrings(t, got.SelectedDirs, []string{enabled})
				if len(got.Diagnostics) != 1 || got.Diagnostics[0].Name != "shared" || !strings.Contains(got.Diagnostics[0].Message, "duplicate") {
					t.Fatalf("diagnostics = %+v, want one duplicate diagnostic for the off-by-default loser", got.Diagnostics)
				}
			},
		},
		{
			name: "invalid explicit and duplicate losers",
			check: func(t *testing.T, root string, m *Manager) {
				invalid := filepath.Join(root, "invalid")
				first := filepath.Join(root, "first")
				second := filepath.Join(root, "second")
				os.MkdirAll(invalid, 0o755)
				writePlugin(t, first, "dup", nil)
				writePlugin(t, second, "dup", nil)
				got := resolvePlugins(t, m, []string{invalid, first, second}, nil)
				assertCandidateNames(t, got, []string{"dup"})
				if len(got.Diagnostics) != 2 {
					t.Fatalf("diagnostics = %+v", got.Diagnostics)
				}
				if got.Diagnostics[0].Path != invalid || !strings.Contains(got.Diagnostics[0].Message, "load") && !strings.Contains(got.Diagnostics[0].Message, "plugin") {
					t.Fatalf("invalid diagnostic = %+v", got.Diagnostics[0])
				}
				dup := got.Diagnostics[1]
				if dup.Name != "dup" || dup.Path != second {
					t.Fatalf("duplicate diagnostic = %+v", dup)
				}
				firstAt, secondAt := strings.Index(dup.Message, first), strings.Index(dup.Message, second)
				if firstAt < 0 || secondAt < 0 || firstAt > secondAt {
					t.Fatalf("duplicate diagnostic = %+v, want every competing path with the winner first", dup)
				}
			},
		},
		{
			name: "third duplicate names every competing path",
			check: func(t *testing.T, root string, m *Manager) {
				first := filepath.Join(root, "d1")
				second := filepath.Join(root, "d2")
				third := filepath.Join(root, "d3")
				writePlugin(t, first, "tri", nil)
				writePlugin(t, second, "tri", nil)
				writePlugin(t, third, "tri", nil)
				got := resolvePlugins(t, m, []string{first, second, third}, nil)
				if len(got.Diagnostics) != 2 {
					t.Fatalf("diagnostics = %+v", got.Diagnostics)
				}
				// The second copy's diagnostic names the winner and itself.
				for _, path := range []string{first, second} {
					if !strings.Contains(got.Diagnostics[0].Message, path) {
						t.Fatalf("second copy's diagnostic = %q, missing competing path %s", got.Diagnostics[0].Message, path)
					}
				}
				// The third copy's diagnostic names every competing path.
				for _, path := range []string{first, second, third} {
					if !strings.Contains(got.Diagnostics[1].Message, path) {
						t.Fatalf("third copy's diagnostic = %q, missing competing path %s", got.Diagnostics[1].Message, path)
					}
				}
			},
		},
		{
			name: "selection errors are complete and deterministic",
			check: func(t *testing.T, root string, m *Manager) {
				valid := filepath.Join(root, "valid")
				invalid := filepath.Join(root, "invalid")
				writePlugin(t, valid, "valid", nil)
				writePlugin(t, invalid, "selected", map[string]string{"hooks/hooks.json": "{not json"})
				names := []string{"unknown", "selected", "valid"}
				got := resolvePlugins(t, m, []string{valid, invalid}, &names)
				assertStrings(t, got.SelectedDirs, []string{valid})
				if len(got.SelectionErrors) != 2 {
					t.Fatalf("selection errors = %+v", got.SelectionErrors)
				}
				if got.SelectionErrors[0].Name != "unknown" || got.SelectionErrors[1].Name != "selected" {
					t.Fatalf("selection errors = %+v", got.SelectionErrors)
				}
				if err := got.ValidateSelection(); err == nil || !strings.Contains(err.Error(), "selected") || !strings.Contains(err.Error(), "unknown") {
					t.Fatalf("ValidateSelection error = %v", err)
				}
			},
		},
		{
			name: "metadata and component counts",
			check: func(t *testing.T, root string, m *Manager) {
				dir := filepath.Join(root, "counted")
				installedDir := filepath.Join(root, "installed")
				writeCountedPlugin(t, dir)
				writePlugin(t, installedDir, "installed", nil)
				saveTestRegistry(t, m, map[string][]InstallEntry{
					"installed@market": {{InstallPath: installedDir, Version: "9.9.9", Enabled: true}},
				})
				got := resolvePlugins(t, m, []string{dir}, nil)
				if len(got.Candidates) != 2 {
					t.Fatalf("candidates = %+v", got.Candidates)
				}
				c := got.Candidates[0]
				want := LaunchPluginCandidate{
					Name: "counted", Version: "2.3.4", Description: "description", Source: LaunchPluginSourceDirectory, Path: dir, Selected: true,
					SkillCount: 1, AgentCount: 1, CommandCount: 1, HookCount: 2, MCPCount: 1,
					Components: PluginComponents{
						Skills: []string{"one"}, Agents: []string{"one"}, Commands: []string{"one"},
						Hooks: []PluginHookEvent{{Event: "PreToolUse", Count: 2}}, MCPServers: []string{"one"},
					},
				}
				if !reflect.DeepEqual(c, want) {
					t.Fatalf("candidate = %+v, want %+v", c, want)
				}
				installed := got.Candidates[1]
				wantInstalled := LaunchPluginCandidate{Name: "installed", Version: "9.9.9", Source: LaunchPluginSourceInstalled, Marketplace: "market", Path: installedDir, Selected: true}
				if !reflect.DeepEqual(installed, wantInstalled) {
					t.Fatalf("installed candidate = %+v, want %+v", installed, wantInstalled)
				}
			},
		},
		{
			name: "registry failure preserves explicit candidates",
			check: func(t *testing.T, root string, m *Manager) {
				dir := filepath.Join(root, "explicit")
				writePlugin(t, dir, "explicit", nil)
				mustMkdirAll(t, m.Root)
				writeFile(t, m.registryPath(), []byte("{"), 0o644)
				got, err := m.ResolveForLaunch(context.Background(), []string{dir}, nil)
				if err == nil {
					t.Fatal("ResolveForLaunch error = nil")
				}
				assertCandidateNames(t, got, []string{"explicit"})
				assertStrings(t, got.SelectedDirs, []string{dir})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { test.check(t, t.TempDir(), NewManager(filepath.Join(t.TempDir(), "store"))) })
	}
}

func TestResolveForLaunch_SelectionValidationSortsErrors(t *testing.T) {
	r := LaunchPluginResolution{SelectionErrors: []PluginSelectionError{{Name: "z", Reason: "z-reason"}, {Name: "a", Reason: "a-reason"}}}
	if got, want := r.ValidateSelection().Error(), "enabled plugin selection is unavailable: a: a-reason; z: z-reason"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
}

// Every loadable candidate carries its loaded inventory: bare sorted names,
// one hook-count row per declared event, and load warnings. A manifest-only
// plugin carries the zero inventory.
func TestResolveForLaunch_DescribesCandidateComponents(t *testing.T) {
	m := NewManager(filepath.Join(t.TempDir(), "store"))
	countedDir := filepath.Join(t.TempDir(), "counted")
	writeCountedPlugin(t, countedDir)
	manifestOnlyDir := filepath.Join(t.TempDir(), "bare")
	writePlugin(t, manifestOnlyDir, "bare", nil)
	warnedDir := filepath.Join(t.TempDir(), "warned")
	writePlugin(t, warnedDir, "warned", map[string]string{
		"hooks/hooks.json": `{"hooks":{"Setup":[{"hooks":[{"type":"command","command":"c"}]}]}}`,
	})
	res := resolvePlugins(t, m, []string{countedDir, manifestOnlyDir, warnedDir}, nil)
	byName := make(map[string]LaunchPluginCandidate, len(res.Candidates))
	for _, candidate := range res.Candidates {
		byName[candidate.Name] = candidate
	}
	wantCounted := PluginComponents{
		Skills: []string{"one"}, Agents: []string{"one"}, Commands: []string{"one"},
		Hooks: []PluginHookEvent{{Event: "PreToolUse", Count: 2}}, MCPServers: []string{"one"},
	}
	if got := byName["counted"].Components; !reflect.DeepEqual(got, wantCounted) {
		t.Errorf("counted components = %+v, want %+v", got, wantCounted)
	}
	if got := byName["bare"].Components; !reflect.DeepEqual(got, PluginComponents{}) {
		t.Errorf("manifest-only components = %+v, want the zero inventory", got)
	}
	if got := byName["warned"].Components; len(got.Warnings) == 0 || len(got.Skills)+len(got.Agents)+len(got.Commands)+len(got.Hooks)+len(got.MCPServers) != 0 {
		t.Errorf("warned components = %+v, want only its load warnings", got)
	}

	saveTestRegistry(t, m, map[string][]InstallEntry{
		"counted@market": {{InstallPath: countedDir, Version: "9.9.9", Enabled: true}},
	})
	installed := resolvePlugins(t, m, nil, nil)
	if len(installed.Candidates) != 1 || installed.Candidates[0].Source != LaunchPluginSourceInstalled {
		t.Fatalf("installed candidates = %+v, want the registered plugin", installed.Candidates)
	}
	if got := installed.Candidates[0].Components; !reflect.DeepEqual(got, wantCounted) {
		t.Errorf("installed components = %+v, want %+v", got, wantCounted)
	}

	bundled := previewBundled(t, m)
	var bundledCandidate *LaunchPluginCandidate
	for i := range bundled.Candidates {
		if bundled.Candidates[i].Source == LaunchPluginSourceBundled {
			bundledCandidate = &bundled.Candidates[i]
		}
	}
	if bundledCandidate == nil || len(bundledCandidate.Components.Agents) == 0 {
		t.Errorf("bundled components = %+v, want the workflow roster described", bundled.Candidates)
	}
}

func saveTestRegistry(t *testing.T, m *Manager, plugins map[string][]InstallEntry) {
	t.Helper()
	for _, entries := range plugins {
		for i := range entries {
			if entries[i].Source.Kind == "" {
				entries[i].Source = Source{Kind: SourceDirectory, Path: entries[i].InstallPath}
			}
		}
	}
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: plugins}); err != nil {
		t.Fatal(err)
	}
}

func assertCandidateNames(t *testing.T, r LaunchPluginResolution, want []string) {
	t.Helper()
	got := make([]string, len(r.Candidates))
	for i := range r.Candidates {
		got[i] = r.Candidates[i].Name
	}
	assertStrings(t, got, want)
}

func assertStrings(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func writeCountedPlugin(t *testing.T, dir string) {
	t.Helper()
	manifest := map[string]any{
		"name": "counted", "version": "2.3.4", "description": "description",
		"hooks":      map[string]any{"PreToolUse": []any{map[string]any{"hooks": []any{map[string]any{"type": "prompt", "prompt": "one"}, map[string]any{"type": "prompt", "prompt": "two"}}}}},
		"mcpServers": map[string]any{"one": map[string]any{"command": "echo"}},
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, ".claude-plugin", "plugin.json"), string(body))
	writeTestFile(t, filepath.Join(dir, "skills", "one", "SKILL.md"), "---\nname: one\ndescription: one\n---\none\n")
	writeTestFile(t, filepath.Join(dir, "agents", "one.md"), "---\nname: one\ndescription: one\n---\none\n")
	writeTestFile(t, filepath.Join(dir, "commands", "one.md"), "one\n")
}

// previewOrLaunchResolvers are the two entry points a bundled plugin store
// behavior must hold for: preview describes the store without changing it and
// launch may publish into it. Each selects coordinator-workflow by name.
var previewOrLaunchResolvers = []struct {
	name    string
	resolve func(context.Context, *Manager) (LaunchPluginResolution, error)
}{
	{
		name: "preview",
		resolve: func(ctx context.Context, m *Manager) (LaunchPluginResolution, error) {
			return m.PreviewForLaunch(ctx, nil, &[]string{"coordinator-workflow"})
		},
	},
	{
		name: "launch",
		resolve: func(ctx context.Context, m *Manager) (LaunchPluginResolution, error) {
			return m.ResolveForLaunch(ctx, nil, &[]string{"coordinator-workflow"})
		},
	},
}

// mustBundledPluginDigest returns the content digest of the named embedded
// plugin, failing the test when it cannot be computed.
func mustBundledPluginDigest(t *testing.T, name string) string {
	t.Helper()
	digest, err := bundledPluginDigest(name)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// bundledPluginDestination returns the content digest of the named embedded
// plugin and the destination in m's store where its published copy lives.
func bundledPluginDestination(t *testing.T, m *Manager, name string) (string, string) {
	t.Helper()
	digest := mustBundledPluginDigest(t, name)
	return digest, m.bundledPluginPath(name, digest)
}

func publishBundled(t *testing.T, m *Manager) string {
	t.Helper()
	published, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	return published
}

func resolvePlugins(t *testing.T, m *Manager, dirs []string, names *[]string) LaunchPluginResolution {
	t.Helper()
	res, err := m.ResolveForLaunch(context.Background(), dirs, names)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func previewPlugins(t *testing.T, m *Manager, dirs []string, names *[]string) LaunchPluginResolution {
	t.Helper()
	res, err := m.PreviewForLaunch(context.Background(), dirs, names)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func resolveBundled(t *testing.T, m *Manager) LaunchPluginResolution {
	t.Helper()
	return resolvePlugins(t, m, nil, &[]string{"coordinator-workflow"})
}

func previewBundled(t *testing.T, m *Manager) LaunchPluginResolution {
	t.Helper()
	return previewPlugins(t, m, nil, &[]string{"coordinator-workflow"})
}

func plantAbandonedBundled(t *testing.T, m *Manager, suffix string) string {
	t.Helper()
	staging := filepath.Join(m.Root, "bundled", ".stage-coordinator-workflow-"+suffix)
	mustMkdirAll(t, staging)
	writeFile(t, filepath.Join(staging, stagingMarker), nil, 0o600)
	m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	return staging
}

func holdBundledLock(t *testing.T, m *Manager) func() {
	t.Helper()
	release, err := acquireLock(context.Background(), m.bundledLockPath(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

// saveSeam returns the current value of a package seam and restores it when
// the test finishes.
func saveSeam[T any](t *testing.T, seam *T) T {
	t.Helper()
	original := *seam
	t.Cleanup(func() { *seam = original })
	return original
}

func skipIfRoot(t *testing.T, reason string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip(reason)
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path string, body []byte, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

func TestResolveForLaunch_BundledPluginPublishing(t *testing.T) {
	tests := []struct {
		name  string
		check func(t *testing.T, m *Manager, res LaunchPluginResolution, want string)
	}{
		// A bundled plugin (shipped inside the binary) is a launch candidate only when
		// a launch names it; it is materialized under the store root and selected.
		{
			name: "named plugin is selected from a new copy",
			check: func(t *testing.T, m *Manager, res LaunchPluginResolution, _ string) {
				if err := res.ValidateSelection(); err != nil {
					t.Fatalf("bundled plugin not selectable: %v", err)
				}
				if len(res.Candidates) != 1 || res.Candidates[0].Name != "coordinator-workflow" || res.Candidates[0].Source != LaunchPluginSourceBundled || !res.Candidates[0].Selected {
					t.Fatalf("candidates = %+v, want the bundled coordinator-workflow selected", res.Candidates)
				}
				if res.Candidates[0].AgentCount < 7 {
					t.Errorf("bundled coordinator-workflow AgentCount = %d, want the workflow roster", res.Candidates[0].AgentCount)
				}
				if len(res.SelectedDirs) != 1 || filepath.Dir(res.SelectedDirs[0]) != filepath.Join(m.Root, "bundled") {
					t.Fatalf("SelectedDirs = %v, want one materialized dir in %s", res.SelectedDirs, filepath.Join(m.Root, "bundled"))
				}
				if _, err := os.Stat(filepath.Join(res.SelectedDirs[0], ".claude-plugin", "plugin.json")); err != nil {
					t.Errorf("materialized plugin has no manifest: %v", err)
				}
				// Not requested: bundled plugins stay out of the inventory.
				quiet := resolvePlugins(t, m, nil, nil)
				if len(quiet.Candidates) != 0 {
					t.Errorf("unrequested launch listed bundled candidates: %+v", quiet.Candidates)
				}
			},
		},
		// Bundled plugins publish into an immutable content-addressed directory, so a
		// launch never rewrites a copy an earlier session may still be reading.
		{
			name: "published copy is content addressed and unmarked",
			check: func(t *testing.T, _ *Manager, res LaunchPluginResolution, want string) {
				if len(res.SelectedDirs) != 1 || res.SelectedDirs[0] != want {
					t.Fatalf("SelectedDirs = %v, want [%s]", res.SelectedDirs, want)
				}
				if len(res.Candidates) != 1 || res.Candidates[0].Path != want {
					t.Fatalf("Candidates = %+v, want Path %s", res.Candidates, want)
				}
				// The published copy is the embedded plugin and nothing else: the marker
				// that makes staging reclaimable stays behind in the staging directory.
				if _, err := os.Stat(filepath.Join(want, stagingMarker)); !os.IsNotExist(err) {
					t.Fatalf("published copy carries the staging marker (stat err = %v)", err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			want := filepath.Join(m.Root, "bundled", "coordinator-workflow-"+mustBundledPluginDigest(t, "coordinator-workflow"))
			res := resolveBundled(t, m)
			test.check(t, m, res, want)
		})
	}
}

// A bundled plugin (shipped inside the binary) is a launch candidate only when
// a launch names it; it is materialized under the store root and selected.
func TestResolveForLaunch_BundledPluginByName(t *testing.T) {
	m := NewManager(t.TempDir())
	res, err := m.ResolveForLaunch(context.Background(), nil, &[]string{"coordinator-workflow"})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.ValidateSelection(); err != nil {
		t.Fatalf("bundled plugin not selectable: %v", err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Name != "coordinator-workflow" || res.Candidates[0].Source != LaunchPluginSourceBundled || !res.Candidates[0].Selected {
		t.Fatalf("candidates = %+v, want the bundled coordinator-workflow selected", res.Candidates)
	}
	if res.Candidates[0].AgentCount < 7 {
		t.Errorf("bundled coordinator-workflow AgentCount = %d, want the workflow roster", res.Candidates[0].AgentCount)
	}
	if len(res.SelectedDirs) != 1 || filepath.Dir(res.SelectedDirs[0]) != filepath.Join(m.Root, "bundled") {
		t.Fatalf("SelectedDirs = %v, want one materialized dir in %s", res.SelectedDirs, filepath.Join(m.Root, "bundled"))
	}
	if _, err := os.Stat(filepath.Join(res.SelectedDirs[0], ".claude-plugin", "plugin.json")); err != nil {
		t.Errorf("materialized plugin has no manifest: %v", err)
	}
	// Not requested: bundled plugins stay out of the inventory.
	quiet, err := m.ResolveForLaunch(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(quiet.Candidates) != 0 {
		t.Errorf("unrequested launch listed bundled candidates: %+v", quiet.Candidates)
	}
}

func TestResolveForLaunch_EvenerFeedbackBundledPlugin(t *testing.T) {
	m := NewManager(t.TempDir())
	preview := previewPlugins(t, m, nil, &[]string{"evener-feedback"})
	if err := preview.ValidateSelection(); err != nil {
		t.Fatalf("preview ValidateSelection: %v", err)
	}
	if len(preview.Candidates) != 1 || preview.Candidates[0].Name != "evener-feedback" || preview.Candidates[0].Source != LaunchPluginSourceBundled || preview.Candidates[0].SkillCount != 1 {
		t.Fatalf("preview candidates = %+v, want bundled evener-feedback with 1 skill", preview.Candidates)
	}

	res := resolvePlugins(t, m, nil, &[]string{"evener-feedback"})
	if err := res.ValidateSelection(); err != nil {
		t.Fatalf("resolve ValidateSelection: %v", err)
	}
	instance, err := enabledLoad(res.SelectedDirs[0])
	if err != nil {
		t.Fatalf("load materialized evener-feedback plugin: %v", err)
	}
	meta, ok := instance.Skills["evener-feedback:reporting-feedback"]
	if !ok {
		t.Fatalf("skills = %v, want evener-feedback:reporting-feedback", instance.Skills)
	}
	if _, err := os.Stat(filepath.Join(meta.Dir, "scripts", "evener-feedback")); err != nil {
		t.Fatalf("skill base directory missing scripts/evener-feedback: %v", err)
	}
}

// Bundled plugins publish into an immutable content-addressed directory, so a
// launch never rewrites a copy an earlier session may still be reading.
func TestMaterializeBundledPlugin_PublishesContentAddressedDir(t *testing.T) {
	m := NewManager(t.TempDir())
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(m.Root, "bundled", "coordinator-workflow-"+digest)
	res, err := m.ResolveForLaunch(context.Background(), nil, &[]string{"coordinator-workflow"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.SelectedDirs) != 1 || res.SelectedDirs[0] != want {
		t.Fatalf("SelectedDirs = %v, want [%s]", res.SelectedDirs, want)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Path != want {
		t.Fatalf("Candidates = %+v, want Path %s", res.Candidates, want)
	}
	// The published copy is the embedded plugin and nothing else: the marker
	// that makes staging reclaimable stays behind in the staging directory.
	if _, err := os.Stat(filepath.Join(want, stagingMarker)); !os.IsNotExist(err) {
		t.Fatalf("published copy carries the staging marker (stat err = %v)", err)
	}
}

func TestMaterializeBundledPlugin_RejectsTraversingNames(t *testing.T) {
	m := NewManager(t.TempDir())
	keep := filepath.Join(m.Root, "bundled", "keep")
	mustMkdirAll(t, filepath.Dir(keep))
	writeFile(t, keep, []byte("x"), 0o644)
	for _, name := range []string{".", "..", "", "a/b", "../coordinator-workflow", "/coordinator-workflow"} {
		if path, _, err := m.materializeBundledPlugin(context.Background(), name); err == nil {
			t.Errorf("materializeBundledPlugin(%q) = %s, want an error", name, path)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("a rejected name touched the bundled store: %v", err)
	}
}

func TestBundledStore_ReusesAPublishedCopy(t *testing.T) {
	checkAdopted := func(t *testing.T, res LaunchPluginResolution, m *Manager, published string) {
		t.Helper()
		if err := res.ValidateSelection(); err != nil {
			t.Fatal(err)
		}
		if len(res.Candidates) != 1 || res.Candidates[0].Path != published || res.Candidates[0].AgentCount < 7 {
			t.Fatalf("Candidates = %+v, want the published copy at %s", res.Candidates, published)
		}
		entries := bundledStoreEntries(t, m.bundledDir())
		if len(entries) != 1 {
			t.Errorf("bundled store holds %v, want only the published copy", entries)
		}
	}
	tests := []struct {
		name  string
		check func(t *testing.T, m *Manager, published string)
	}{
		{
			name: "a second materialization keeps the same directory",
			check: func(t *testing.T, m *Manager, published string) {
				// The directory a live session is reading, identified by more than its
				// path: republishing renames a fresh copy into place, and a reader holding
				// the old one would go on reading a directory nothing else can reach.
				before, err := os.Stat(published)
				if err != nil {
					t.Fatal(err)
				}
				second := publishBundled(t, m)
				if second != published {
					t.Fatalf("second materialization = %s, want the published %s", second, published)
				}
				after, err := os.Stat(second)
				if err != nil {
					t.Fatal(err)
				}
				if !os.SameFile(before, after) {
					t.Fatal("published copy was replaced by a new directory")
				}
				entries := bundledStoreEntries(t, m.bundledDir())
				if len(entries) != 1 {
					t.Fatalf("bundled store has %d entries, want only the published copy: %v", len(entries), entries)
				}
			},
		},
		{
			name: "preview describes the published copy",
			check: func(t *testing.T, m *Manager, published string) {
				// A published copy holds the embedded contents or it is not adopted at
				// all, so nothing in the result says which directory was read. The
				// loader does: preview must read the published copy, not a staged one.
				var loaded []string
				load := saveSeam(t, &enabledLoad)
				enabledLoad = func(dir string) (agentplugin.Instance, error) {
					loaded = append(loaded, dir)
					return load(dir)
				}

				res := previewBundled(t, m)
				if err := res.ValidateSelection(); err != nil {
					t.Fatal(err)
				}
				assertStrings(t, loaded, []string{published})
				if len(res.Candidates) != 1 || res.Candidates[0].Path != published {
					t.Errorf("Candidates = %+v, want the published copy at %s", res.Candidates, published)
				}
			},
		},
		// A destination is adopted only when its contents are the contents its name
		// promises. <name>-<digest> is a claim about what is inside, so a directory
		// that hashes to anything else was not published by this code — a foreign
		// directory that took the name, or a published copy somebody edited.
		{
			name: "preview adopts the copy the digest names",
			check: func(t *testing.T, m *Manager, published string) {
				checkAdopted(t, previewBundled(t, m), m, published)
			},
		},
		{
			name: "launch adopts the copy the digest names",
			check: func(t *testing.T, m *Manager, published string) {
				checkAdopted(t, resolveBundled(t, m), m, published)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			published := publishBundled(t, m)
			test.check(t, m, published)
		})
	}
}

func TestMaterializeBundledPlugin_NeverReplacesAPublishedCopy(t *testing.T) {
	m := NewManager(t.TempDir())
	first, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	// The directory a live session is reading, identified by more than its
	// path: republishing renames a fresh copy into place, and a reader holding
	// the old one would go on reading a directory nothing else can reach.
	before, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Fatalf("second materialization = %s, want the published %s", second, first)
	}
	after, err := os.Stat(second)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("published copy was replaced by a new directory")
	}
	entries := bundledStoreEntries(t, m.bundledDir())
	if len(entries) != 1 {
		t.Fatalf("bundled store has %d entries, want only the published copy: %v", len(entries), entries)
	}
}

func TestMaterializeBundledPlugin_ConcurrentCallsPublishOnce(t *testing.T) {
	m := NewManager(t.TempDir())
	const workers = 8
	paths := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			paths[i], _, errs[i] = m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
		})
	}
	wg.Wait()
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if paths[i] != paths[0] {
			t.Fatalf("worker %d published %s, worker 0 published %s", i, paths[i], paths[0])
		}
	}
	if _, err := os.Stat(filepath.Join(paths[0], ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("published copy incomplete: %v", err)
	}
	entries := bundledStoreEntries(t, m.bundledDir())
	if len(entries) != 1 {
		t.Fatalf("bundled store has %d entries after a race, want one: %v", len(entries), entries)
	}
}

// Preview only inspects: a bundled plugin is described with the path a launch
// would publish it at, and nothing is published — the staging preview reads is
// gone by the time it returns.
func TestPreviewForLaunch_PublishesNothing(t *testing.T) {
	m := NewManager(t.TempDir())
	digest := mustBundledPluginDigest(t, "coordinator-workflow")
	res := previewBundled(t, m)
	if err := res.ValidateSelection(); err != nil {
		t.Fatalf("bundled plugin not previewable: %v", err)
	}
	want := filepath.Join(m.Root, "bundled", "coordinator-workflow-"+digest)
	if len(res.Candidates) != 1 || res.Candidates[0].Path != want || res.Candidates[0].Source != LaunchPluginSourceBundled || res.Candidates[0].AgentCount < 7 {
		t.Fatalf("Candidates = %+v, want the bundled coordinator-workflow at %s", res.Candidates, want)
	}
	entries := bundledStoreEntries(t, m.bundledDir())
	if len(entries) != 0 {
		t.Fatalf("preview left %d entries in the plugin store: %v", len(entries), entries)
	}
}

// Preview must agree with launch about the published destination: a
// destination a launch rejects fails preview the same way, and when a copy is
// already published, preview describes that copy rather than the embedded one.
func TestPreviewForLaunch_ClassifiesTheDestinationLikeLaunch(t *testing.T) {
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a foreign destination fails preview as it fails launch", func(t *testing.T) {
		m := NewManager(t.TempDir())
		dest := m.bundledPluginPath("coordinator-workflow", digest)
		mustMkdirAll(t, filepath.Dir(dest))
		if err := os.WriteFile(dest, []byte("not a plugin"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := m.PreviewForLaunch(context.Background(), nil, &[]string{"coordinator-workflow"})
		if err != nil {
			t.Fatal(err)
		}
		if err := res.ValidateSelection(); err == nil {
			t.Errorf("preview accepted a selection a launch rejects: %+v", res.Candidates)
		}
		if len(res.Diagnostics) != 1 || res.Diagnostics[0].Source != LaunchPluginSourceBundled {
			t.Errorf("Diagnostics = %+v, want one bundled diagnostic", res.Diagnostics)
		}
	})

	t.Run("a published copy is the one preview describes", func(t *testing.T) {
		m := NewManager(t.TempDir())
		published, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
		if err != nil {
			t.Fatal(err)
		}
		// A published copy holds the embedded contents or it is not adopted at
		// all, so nothing in the result says which directory was read. The
		// loader does: preview must read the published copy, not a staged one.
		var loaded []string
		load := enabledLoad
		enabledLoad = func(dir string) (agentplugin.Instance, error) {
			loaded = append(loaded, dir)
			return load(dir)
		}
		t.Cleanup(func() { enabledLoad = load })

		res, err := m.PreviewForLaunch(context.Background(), nil, &[]string{"coordinator-workflow"})
		if err != nil {
			t.Fatal(err)
		}
		if err := res.ValidateSelection(); err != nil {
			t.Fatal(err)
		}
		assertStrings(t, loaded, []string{published})
		if len(res.Candidates) != 1 || res.Candidates[0].Path != published {
			t.Errorf("Candidates = %+v, want the published copy at %s", res.Candidates, published)
		}
	})
}

// A launch resolves plugins before the startup call that creates the user
// config tree with a private mode: cmd/evener runs ResolveForLaunch ahead of
// cmdutil.EnsureUserConfigDirs. Materializing a bundled plugin on a fresh
// install must therefore not be what creates those parents, world-readable,
// on the store root's behalf.
func TestBundledStore_CreatesMissingParentsPrivately(t *testing.T) {
	pinPermissiveUmask(t)
	for _, test := range previewOrLaunchResolvers {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			m := NewManager(filepath.Join(base, "evener", "plugins"))
			res, err := test.resolve(context.Background(), m)
			if err != nil {
				t.Fatal(err)
			}
			if err := res.ValidateSelection(); err != nil {
				t.Fatal(err)
			}
			assertMode(t, filepath.Join(base, "evener"), 0o700)
			assertMode(t, m.Root, 0o700)
			assertMode(t, filepath.Join(m.Root, "bundled"), 0o755)
		})
	}
}

// Reclaiming abandoned staging is a launch's job. Preview inspects, so an
// orphan survives a preview and is collected by the launch that follows.
func TestPreviewForLaunch_ReclaimsNothing(t *testing.T) {
	m := NewManager(t.TempDir())
	staging := plantAbandonedBundled(t, m, "abandoned")

	previewBundled(t, m)
	if _, err := os.Stat(staging); err != nil {
		t.Fatalf("preview reclaimed abandoned staging: %v", err)
	}

	resolveBundled(t, m)
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("the launch after a preview left abandoned staging behind (stat err = %v)", err)
	}
}

// An unresolved store root is not a relative one. DefaultRoot returns "" when
// no XDG_CONFIG_HOME is set and the home directory cannot be found; every
// store path built from that root would be relative, so a launch would
// materialize <cwd>/bundled and then load a plugin out of whatever directory
// the process happened to be in. The registry is such a path too: a
// working-directory installed_plugins.json naming the requested plugin would
// answer the request from ambient state and never reach the store check.
// cmdutil owns evener's config-root fallback and already depends on this
// package, so there is no fallback to share here: the root is rejected before
// anything is read or created.
func TestBundledStore_RejectsAnUnresolvedRoot(t *testing.T) {
	for _, test := range previewOrLaunchResolvers {
		t.Run(test.name, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			t.Setenv(envvars.XDGConfigHome.Name, "")
			saveSeam(t, &pluginUserHomeDir)
			pluginUserHomeDir = func() (string, error) { return "", errors.New("no home directory") }

			// The ambient registry an unresolved root would read: it names the
			// requested plugin, so reading it would answer the request.
			ambient := filepath.Join(t.TempDir(), "coordinator-workflow")
			writePlugin(t, ambient, "coordinator-workflow", nil)
			saveTestRegistry(t, NewManager(cwd), map[string][]InstallEntry{
				"coordinator-workflow@ambient": {{InstallPath: ambient, Version: "1", Enabled: true}},
			})

			m := NewManager("")
			if m.Root != "" {
				t.Fatalf("Root = %q, want the unresolved root this test covers", m.Root)
			}
			res, err := test.resolve(context.Background(), m)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Candidates) != 0 {
				t.Errorf("Candidates = %+v, want nothing resolved from the working directory", res.Candidates)
			}
			if err := res.ValidateSelection(); err == nil {
				t.Errorf("selected a bundled plugin with no store root: %+v", res.Candidates)
			}
			if len(res.Diagnostics) != 1 || res.Diagnostics[0].Source != LaunchPluginSourceBundled {
				t.Fatalf("Diagnostics = %+v, want one bundled diagnostic", res.Diagnostics)
			}
			entries, err := os.ReadDir(cwd)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "installed_plugins.json" {
				t.Errorf("working directory holds %v, want only the registry this test planted", entries)
			}
		})
	}
}

func TestBundledStore_RejectsForeignDestinations(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, m *Manager, dest string)
	}{
		// Preview must agree with launch about the published destination: a
		// destination a launch rejects fails preview the same way, and when a copy is
		// already published, preview describes that copy rather than the embedded one.
		{
			name: "preview reports a foreign file as a conflict",
			run: func(t *testing.T, m *Manager, dest string) {
				mustMkdirAll(t, filepath.Dir(dest))
				writeFile(t, dest, []byte("not a plugin"), 0o644)
				res := previewBundled(t, m)
				if err := res.ValidateSelection(); err == nil {
					t.Errorf("preview accepted a selection a launch rejects: %+v", res.Candidates)
				}
				if len(res.Diagnostics) != 1 || res.Diagnostics[0].Source != LaunchPluginSourceBundled {
					t.Errorf("Diagnostics = %+v, want one bundled diagnostic", res.Diagnostics)
				}
			},
		},
		// A published copy is reused only when the destination is a real directory. A
		// file or a symlink there belongs to someone else: adopting it would load an
		// unrelated directory and report it as the bundled plugin.
		{
			name: "materialize rejects a regular file",
			run: func(t *testing.T, m *Manager, dest string) {
				mustMkdirAll(t, filepath.Dir(dest))
				writeFile(t, dest, []byte("not a plugin"), 0o644)
				path, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
				if err == nil {
					t.Fatalf("materializeBundledPlugin = %s, want an error for a regular file at the destination", path)
				}
			},
		},
		{
			name: "materialize rejects a symlink to an unrelated plugin",
			run: func(t *testing.T, m *Manager, dest string) {
				mustMkdirAll(t, filepath.Dir(dest))
				impostor := filepath.Join(t.TempDir(), "impostor")
				writePlugin(t, impostor, "coordinator-workflow", nil)
				if err := os.Symlink(impostor, dest); err != nil {
					t.Fatal(err)
				}
				path, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
				if err == nil {
					t.Fatalf("materializeBundledPlugin = %s, want an error for a symlink to an unrelated plugin at the destination", path)
				}
			},
		},
		// Not parallel: swaps the package's copyBundledPayload seam.
		{
			name: "publishing over a foreign file leaves it untouched",
			run: func(t *testing.T, m *Manager, dest string) {
				mustMkdirAll(t, filepath.Dir(dest))
				writeFile(t, dest, []byte("foreign"), 0o644)
				saveSeam(t, &copyBundledPayload)
				copyBundledPayload = func(dst string, _ fs.FS) error {
					return os.WriteFile(filepath.Join(dst, "plugin.md"), []byte("content"), 0o644)
				}

				if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err == nil {
					t.Fatal("publication over a foreign file reported success")
				}
				if got, err := os.ReadFile(dest); err != nil || string(got) != "foreign" {
					t.Fatalf("foreign destination = %q, %v, want it untouched", got, err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
			test.run(t, m, dest)
		})
	}
}

// A published copy is reused only when the destination is a real directory. A
// file or a symlink there belongs to someone else: adopting it would load an
// unrelated directory and report it as the bundled plugin.
func TestMaterializeBundledPlugin_RejectsAForeignDestination(t *testing.T) {
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(t *testing.T, dest string){
		"regular file": func(t *testing.T, dest string) {
			if err := os.WriteFile(dest, []byte("not a plugin"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"symlink to an unrelated plugin": func(t *testing.T, dest string) {
			impostor := filepath.Join(t.TempDir(), "impostor")
			writePlugin(t, impostor, "coordinator-workflow", nil)
			if err := os.Symlink(impostor, dest); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, plant := range tests {
		t.Run(name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			dest := m.bundledPluginPath("coordinator-workflow", digest)
			mustMkdirAll(t, filepath.Dir(dest))
			plant(t, dest)
			path, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
			if err == nil {
				t.Fatalf("materializeBundledPlugin = %s, want an error for a %s at the destination", path, name)
			}
		})
	}
}

// A publish killed between staging and rename leaves an orphan directory in
// the store; the next publish reclaims it. Staging a live publisher may still
// be filling, and a directory this code never staged, are left alone.
func TestMaterializeBundledPlugin_ReclaimsAbandonedStaging(t *testing.T) {
	plantStaging := func(t *testing.T, m *Manager, marked bool) string {
		t.Helper()
		staging := filepath.Join(m.Root, "bundled", ".stage-coordinator-workflow-abandoned")
		mustMkdirAll(t, staging)
		if marked {
			writeFile(t, filepath.Join(staging, stagingMarker), nil, 0o600)
		}
		return staging
	}

	t.Run("abandoned staging is reclaimed", func(t *testing.T) {
		m := NewManager(t.TempDir())
		staging := plantAbandonedBundled(t, m, "abandoned")
		publishBundled(t, m)
		if _, err := os.Stat(staging); !os.IsNotExist(err) {
			t.Fatalf("abandoned staging survived a later publish (stat err = %v)", err)
		}
	})

	t.Run("staging in flight is left alone", func(t *testing.T) {
		m := NewManager(t.TempDir())
		staging := plantStaging(t, m, true)
		publishBundled(t, m)
		if _, err := os.Stat(staging); err != nil {
			t.Fatalf("staging of a concurrent publish was reclaimed: %v", err)
		}
	})

	t.Run("an aged directory this code never staged is left alone", func(t *testing.T) {
		m := NewManager(t.TempDir())
		m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
		staging := plantStaging(t, m, false)
		keep := filepath.Join(staging, "someone-elses-data")
		writeFile(t, keep, []byte("x"), 0o644)
		publishBundled(t, m)
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("the sweep removed a directory it never staged: %v", err)
		}
	})

	t.Run("an aged entry that is not a staging directory is left alone", func(t *testing.T) {
		m := NewManager(t.TempDir())
		m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
		mustMkdirAll(t, filepath.Join(m.Root, "bundled"))
		stray := filepath.Join(m.Root, "bundled", ".stage-coordinator-workflow-notes")
		writeFile(t, stray, []byte("not staging"), 0o644)
		publishBundled(t, m)
		if _, err := os.Stat(stray); err != nil {
			t.Fatalf("the sweep removed an entry it never staged: %v", err)
		}
	})
}

// A publisher that lost the rename and was killed before it cleaned up leaves
// an orphan beside the winner's published copy. Every later materialization
// takes the published path, so the sweep has to run there too or the orphan is
// never reclaimed.
func TestMaterializeBundledPlugin_ReclaimsStagingBesideAPublishedCopy(t *testing.T) {
	m := NewManager(t.TempDir())
	published := publishBundled(t, m)
	staging := plantAbandonedBundled(t, m, "orphan")

	again := publishBundled(t, m)
	if again != published {
		t.Fatalf("materialization = %s, want the published %s", again, published)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("staging beside a published copy was never reclaimed (stat err = %v)", err)
	}
}

// A publish that dies between parking the previous occupant of the conflict
// slot and removing it leaves that parked copy behind forever, and a version
// bump that changes a plugin's digest leaves its old .conflict and
// .conflict.previous behind too: neither is a .stage- directory the staging
// sweep looks for, and Gc only walks the install cache, never the bundled
// store. The next publish's sweep has to reclaim both, while never touching
// the one .conflict the design promises to keep: the preserved copy for the
// digest this binary still ships.
func TestMaterializeBundledPlugin_ReclaimsConflictSlots(t *testing.T) {
	t.Run("an aged conflict.previous beside an existing conflict is reclaimed", func(t *testing.T) {
		m := NewManager(t.TempDir())
		dest := publishBundled(t, m)
		conflict := dest + conflictSuffix
		previous := conflict + previousSuffix
		// The sibling .conflict is what tells the sweep this .previous is the
		// occupant a completed swap replaced and failed to remove, not one
		// still waiting on the recovery rename.
		mustMkdirAll(t, conflict)
		mustMkdirAll(t, previous)
		m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }

		publishBundled(t, m)
		if _, err := os.Stat(previous); !os.IsNotExist(err) {
			t.Fatalf("aged conflict.previous survived a later publish (stat err = %v)", err)
		}
	})

	t.Run("a fresh conflict.previous beside an existing conflict survives", func(t *testing.T) {
		m := NewManager(t.TempDir())
		dest := publishBundled(t, m)
		conflict := dest + conflictSuffix
		previous := conflict + previousSuffix
		mustMkdirAll(t, conflict)
		mustMkdirAll(t, previous)
		publishBundled(t, m)
		if _, err := os.Stat(previous); err != nil {
			t.Fatalf("fresh conflict.previous was reclaimed: %v", err)
		}
	})

	// A crash between the two renames in setAsideBundledConflict — the old
	// .conflict moved to .previous, dest not yet moved into the now-vacant
	// .conflict — leaves a .previous with no sibling .conflict. Its mtime is
	// inherited from whenever that content was first set aside, which can
	// already be older than the reclaim threshold the moment the crash
	// happens. setAsideBundledConflict's own recovery (renaming .previous back
	// to .conflict) runs the next time this dest is classified as a conflict,
	// so the sweep must never delete it first: doing so would destroy the one
	// copy that recovery is waiting to restore.
	t.Run("an aged conflict.previous with no sibling conflict is never reclaimed", func(t *testing.T) {
		m := NewManager(t.TempDir())
		dest := publishBundled(t, m)
		previous := dest + conflictSuffix + previousSuffix
		mustMkdirAll(t, previous)
		m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }

		publishBundled(t, m)
		if _, err := os.Stat(previous); err != nil {
			t.Fatalf("interrupted set-aside's preserved copy was reclaimed before recovery could restore it: %v", err)
		}
	})

	t.Run("a conflict for a stale digest is reclaimed", func(t *testing.T) {
		m := NewManager(t.TempDir())
		digest := mustBundledPluginDigest(t, "coordinator-workflow")
		staleConflict := m.bundledPluginPath("coordinator-workflow", staleBundledDigest(digest)) + conflictSuffix
		mustMkdirAll(t, staleConflict)
		publishBundled(t, m)
		if _, err := os.Stat(staleConflict); !os.IsNotExist(err) {
			t.Fatalf("conflict for a stale digest survived a publish (stat err = %v)", err)
		}
	})

	t.Run("a conflict for the current digest is never reclaimed", func(t *testing.T) {
		m := NewManager(t.TempDir())
		dest := publishBundled(t, m)
		conflict := dest + conflictSuffix
		mustMkdirAll(t, conflict)
		digest := mustBundledPluginDigest(t, "coordinator-workflow")
		// Something else for the sweep to reclaim alongside it, so the
		// assertion below proves the sweep ran and chose to spare the
		// current-digest conflict rather than merely never being triggered.
		staleConflict := m.bundledPluginPath("coordinator-workflow", staleBundledDigest(digest)) + conflictSuffix
		mustMkdirAll(t, staleConflict)
		m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }

		publishBundled(t, m)
		if _, err := os.Stat(staleConflict); !os.IsNotExist(err) {
			t.Fatalf("sweep did not run: the stale conflict planted beside it is still present (stat err = %v)", err)
		}
		if _, err := os.Stat(conflict); err != nil {
			t.Fatalf("conflict for the current digest was reclaimed: %v", err)
		}
	})
}

// staleBundledDigest returns a same-length hex digest that differs from
// current, standing in for what a version bump leaves behind: a digest this
// binary no longer computes for any bundled plugin.
func staleBundledDigest(current string) string {
	if current[:1] == "0" {
		return "1" + current[1:]
	}
	return "0" + current[1:]
}

// The resolver looks a bundled plugin up by its embedded directory name and
// then keys the inventory by the manifest name the loader reports, so every
// bundled plugin must carry the manifest name its directory promises.
func TestBundledPluginsAreNamedAfterTheirDirectory(t *testing.T) {
	entries, err := fs.ReadDir(bundled.Plugins(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no bundled plugins are embedded")
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		m := NewManager(t.TempDir())
		path, _, err := m.materializeBundledPlugin(context.Background(), entry.Name())
		if err != nil {
			t.Fatalf("materialize %s: %v", entry.Name(), err)
		}
		instance, err := enabledLoad(path)
		if err != nil {
			t.Fatalf("load %s: %v", entry.Name(), err)
		}
		if instance.Manifest.Name != entry.Name() {
			t.Errorf("bundled plugin %s declares manifest name %q, want %q", entry.Name(), instance.Manifest.Name, entry.Name())
		}
	}
}

// Published copies and staging share the <Root>/bundled namespace, and the
// reclaim sweep tells them apart by stagingPrefix. A bundled plugin whose
// directory name wore that prefix would publish to a path the sweep reads as
// an abandoned orphan, so an hour later it would delete a published copy live
// sessions are reading.
func TestBundledPluginNamesStayOutOfTheStagingNamespace(t *testing.T) {
	entries, err := fs.ReadDir(bundled.Plugins(), ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no bundled plugins are embedded")
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), stagingPrefix) {
			t.Errorf("bundled plugin %s publishes inside the %q staging namespace; the reclaim sweep would delete its published copy", entry.Name(), stagingPrefix)
		}
	}
}

// A destination is adopted only when its contents are the contents its name
// promises. <name>-<digest> is a claim about what is inside, so a directory
// that hashes to anything else was not published by this code — a foreign
// directory that took the name, or a published copy somebody edited.
func TestBundledStore_AdoptsOnlyTheContentTheDigestNames(t *testing.T) {
	for _, resolver := range previewOrLaunchResolvers {
		t.Run(resolver.name+" adopts the published copy", func(t *testing.T) {
			m := NewManager(t.TempDir())
			published, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
			if err != nil {
				t.Fatal(err)
			}
			res, err := resolver.resolve(context.Background(), m)
			if err != nil {
				t.Fatal(err)
			}
			if err := res.ValidateSelection(); err != nil {
				t.Fatal(err)
			}
			if len(res.Candidates) != 1 || res.Candidates[0].Path != published || res.Candidates[0].AgentCount < 7 {
				t.Fatalf("Candidates = %+v, want the published copy at %s", res.Candidates, published)
			}
			entries := bundledStoreEntries(t, m.bundledDir())
			if len(entries) != 1 {
				t.Errorf("bundled store holds %v, want only the published copy", entries)
			}
		})
	}
}

// <Root>/bundled is evener's own cache of what the running binary ships, so a
// destination that holds something else is stale or foreign rather than
// authoritative: refusing it forever would leave a stray file — a .DS_Store
// Finder wrote, an editor's backup — permanently unlaunchable. The conflicting
// directory is moved to the one sibling slot kept beside it and publication
// continues, so the launch selects a copy that matches the binary. What was
// there is never deleted; only an earlier occupant of that slot is replaced.
// Only a launch does any of this: a preview reports the conflict and leaves
// the directory where it is, which
// TestPreviewForLaunch_LeavesAMismatchedDestinationWhereItIs covers.
func TestBundledStore_SetsAsideAConflictingDestination(t *testing.T) {
	t.Run("a launch sets a conflicting destination aside", func(t *testing.T) {
		m := NewManager(t.TempDir())
		_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
		// A plausible impostor: a loadable plugin under the right name,
		// holding contents the digest never described.
		writePlugin(t, dest, "coordinator-workflow", map[string]string{"theirs.md": "someone else's data"})

		res := resolveBundled(t, m)
		if err := res.ValidateSelection(); err != nil {
			t.Fatalf("a conflicting destination left the bundled plugin unselectable: %v", err)
		}
		if len(res.Candidates) != 1 || res.Candidates[0].Path != dest || res.Candidates[0].AgentCount < 7 {
			t.Fatalf("Candidates = %+v, want the copy this build ships at %s", res.Candidates, dest)
		}
		aside := dest + conflictSuffix
		if len(res.Diagnostics) != 1 || res.Diagnostics[0].Source != LaunchPluginSourceBundled ||
			!strings.Contains(res.Diagnostics[0].Message, aside) {
			t.Fatalf("Diagnostics = %+v, want one bundled warning naming %s", res.Diagnostics, aside)
		}
		if content, err := os.ReadFile(filepath.Join(aside, "theirs.md")); err != nil || string(content) != "someone else's data" {
			t.Errorf("set-aside content = %q (err %v), want what was there preserved", content, err)
		}
	})

	// The realistic case: Finder or an editor drops a file into a published
	// copy. The next launch sets the changed copy aside and republishes, so
	// the plugin keeps working without anybody deleting anything.
	t.Run("a stray file in a published copy heals on the next launch", func(t *testing.T) {
		m := NewManager(t.TempDir())
		first := resolveBundled(t, m)
		if err := first.ValidateSelection(); err != nil {
			t.Fatal(err)
		}
		published := first.SelectedDirs[0]
		writeFile(t, filepath.Join(published, ".DS_Store"), []byte("finder"), 0o644)

		again := resolveBundled(t, m)
		if err := again.ValidateSelection(); err != nil {
			t.Fatalf("a stray file left the bundled plugin unlaunchable: %v", err)
		}
		if len(again.SelectedDirs) != 1 || again.SelectedDirs[0] != published {
			t.Fatalf("SelectedDirs = %v, want a republished copy at %s", again.SelectedDirs, published)
		}
		if _, err := os.Stat(filepath.Join(published, ".DS_Store")); !os.IsNotExist(err) {
			t.Errorf("the republished copy carries the stray file (stat err = %v)", err)
		}
		if _, err := os.Stat(filepath.Join(published+conflictSuffix, ".DS_Store")); err != nil {
			t.Errorf("the copy that was set aside lost the file it was kept for: %v", err)
		}
	})

	// One slot per plugin, so a store that keeps meeting conflicts does not
	// grow without bound: the second set-aside copy replaces the first.
	t.Run("a later conflict replaces the copy set aside before it", func(t *testing.T) {
		m := NewManager(t.TempDir())
		_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
		writePlugin(t, dest, "coordinator-workflow", map[string]string{"first.md": "first"})
		resolveBundled(t, m)
		writeFile(t, filepath.Join(dest, "second.md"), []byte("second"), 0o644)
		resolveBundled(t, m)

		aside := dest + conflictSuffix
		if _, err := os.Stat(filepath.Join(aside, "second.md")); err != nil {
			t.Errorf("the latest conflict was not the one kept: %v", err)
		}
		if _, err := os.Stat(filepath.Join(aside, "first.md")); !os.IsNotExist(err) {
			t.Errorf("an earlier set-aside copy survived (stat err = %v), want one slot per plugin", err)
		}
		entries := bundledStoreEntries(t, m.bundledDir())
		if len(entries) != 2 {
			t.Errorf("bundled store holds %v, want the published copy and the one slot beside it", entries)
		}
	})

	// A set-aside copy lives in the store beside staging, and it is not
	// staging: the sweep that reclaims abandoned publishes must leave it alone
	// however old it gets.
	t.Run("the staging sweep leaves a set-aside copy alone", func(t *testing.T) {
		m := NewManager(t.TempDir())
		_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
		writePlugin(t, dest, "coordinator-workflow", map[string]string{"theirs.md": "someone else's data"})
		resolveBundled(t, m)
		m.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
		resolveBundled(t, m)
		if _, err := os.Stat(filepath.Join(dest+conflictSuffix, "theirs.md")); err != nil {
			t.Errorf("the sweep collected a set-aside copy: %v", err)
		}
	})
}

// A published copy is a copy: every entry in it is a regular file or a
// directory. A symlink inside one is neither, however the bytes at the other
// end read today — the target is somebody else's to change, and the copy the
// digest vouched for would change with it. The destination is set aside and a
// real copy published in its place.
func TestBundledStore_SetsAsideADestinationHoldingASymlink(t *testing.T) {
	m := NewManager(t.TempDir())
	published := publishBundled(t, m)
	manifest := filepath.Join(published, ".claude-plugin", "plugin.json")
	content, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	// The very same bytes, one indirection away: the tree reads identically
	// and is still not a copy of anything.
	target := filepath.Join(t.TempDir(), "plugin.json")
	writeFile(t, target, content, 0o644)
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, manifest); err != nil {
		t.Fatal(err)
	}

	res := resolveBundled(t, m)
	if err := res.ValidateSelection(); err != nil {
		t.Fatalf("a linked destination left the bundled plugin unselectable: %v", err)
	}
	if len(res.SelectedDirs) != 1 || res.SelectedDirs[0] != published {
		t.Fatalf("SelectedDirs = %v, want a republished copy at %s", res.SelectedDirs, published)
	}
	info, err := os.Lstat(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("republished manifest mode = %v, want a regular file", info.Mode())
	}
	aside, err := os.Lstat(filepath.Join(published+conflictSuffix, ".claude-plugin", "plugin.json"))
	if err != nil || aside.Mode()&os.ModeSymlink == 0 {
		t.Errorf("set-aside manifest mode = %v (err %v), want the symlink preserved", aside, err)
	}
}

// The slot beside a destination holds a copy somebody may still want. Freeing
// the destination must not begin by emptying that slot: a destination that
// turns out not to be movable — gone, or held by something this cannot
// rename — would leave nothing preserved where a copy used to be.
func TestSetAsideBundledConflict_KeepsWhatItHoldsWhenThereIsNothingToMove(t *testing.T) {
	store := t.TempDir()
	dest := filepath.Join(store, "coordinator-workflow-0123456789abcdef")
	aside := dest + conflictSuffix
	writePlugin(t, aside, "coordinator-workflow", map[string]string{"kept.md": "the copy set aside earlier"})

	// Nothing at the destination: the set-aside has no work to do and no
	// business touching what the slot already holds.
	warnings, err := setAsideBundledConflict(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want nothing to report with nothing at the destination", warnings)
	}
	content, err := os.ReadFile(filepath.Join(aside, "kept.md"))
	if err != nil || string(content) != "the copy set aside earlier" {
		t.Errorf("earlier set-aside copy = %q (err %v), want it untouched", content, err)
	}
	entries, err := os.ReadDir(store)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(aside) {
		t.Errorf("store holds %v, want only the slot it started with", entries)
	}
}

// A set-aside interrupted between its two renames leaves the copy it was
// preserving under the ".previous" name with the slot itself empty. That copy
// is the only one there is, so the next set-aside has to put it back before it
// does anything else — reading it as residue and deleting it is how the
// preserved conflict gets lost for good.
func TestSetAsideBundledConflict_RecoversAnInterruptedSetAside(t *testing.T) {
	t.Run("with nothing at the destination the copy goes back", func(t *testing.T) {
		store := t.TempDir()
		dest := filepath.Join(store, "coordinator-workflow-0123456789abcdef")
		aside := dest + conflictSuffix
		writePlugin(t, aside+previousSuffix, "coordinator-workflow", map[string]string{"kept.md": "the copy set aside earlier"})

		if _, err := setAsideBundledConflict(dest); err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(aside, "kept.md"))
		if err != nil || string(content) != "the copy set aside earlier" {
			t.Errorf("copy at the slot = %q (err %v), want the interrupted set-aside put back", content, err)
		}
		entries, err := os.ReadDir(store)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != filepath.Base(aside) {
			t.Errorf("store holds %v, want only the slot the copy was put back into", entries)
		}
	})

	// Recovered and then replaced: one slot per plugin, so the copy from the
	// interrupted set-aside is the older occupant, and the conflict this
	// launch found takes its place. It is dropped after the newer one is
	// safely in the slot, never before.
	t.Run("a launch that finds a conflict replaces the recovered copy", func(t *testing.T) {
		m := NewManager(t.TempDir())
		_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
		writePlugin(t, dest, "coordinator-workflow", map[string]string{"newer.md": "the conflict this launch found"})
		writePlugin(t, dest+conflictSuffix+previousSuffix, "coordinator-workflow", map[string]string{"older.md": "the copy set aside earlier"})

		res := resolveBundled(t, m)
		if err := res.ValidateSelection(); err != nil {
			t.Fatalf("a recovered set-aside left the bundled plugin unselectable: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest+conflictSuffix, "newer.md")); err != nil {
			t.Errorf("the slot does not hold the conflict this launch found: %v", err)
		}
		entries := bundledStoreEntries(t, m.bundledDir())
		if len(entries) != 2 {
			t.Errorf("bundled store holds %v, want the published copy and the one slot beside it", entries)
		}
	})
}

// A caller that has already given up must not be handed an inventory to admit
// a launch on. The hub's thread/start validates plugins and then detaches from
// the request context to finish the spawn, so an inventory returned after
// cancellation is a session started for a client that has gone. Nothing else
// on the way there necessarily blocks — with a copy already published there is
// no lock to wait on and no work to interrupt — so the context is what has to
// be read.
func TestBundledStore_StopsForACallerThatHasGivenUp(t *testing.T) {
	for _, resolver := range previewOrLaunchResolvers {
		t.Run(resolver.name+" resolver", func(t *testing.T) {
			m := NewManager(t.TempDir())
			publishBundled(t, m)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			res, err := resolver.resolve(ctx, m)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want the cancellation", err)
			}
			// The cancellation is the answer, carried as the error: an empty
			// inventory with no selection is nothing to admit a launch on, and
			// naming the requested plugin as a missing candidate would blame
			// the plugin for the caller leaving.
			if len(res.Candidates) != 0 || len(res.SelectedDirs) != 0 || len(res.Diagnostics) != 0 {
				t.Errorf("resolved %+v for a caller that had given up", res)
			}
		})
	}
	t.Run("prepare bundled store", func(t *testing.T) {
		m := NewManager(t.TempDir())
		publishBundled(t, m)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, _, _, err := m.prepareBundledStore(ctx, "coordinator-workflow", publishBundledStore)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("prepareBundledStore for a caller that left = %v, want the context error", err)
		}
	})
}

// A caller that has already given up must not be handed an inventory to admit
// a launch on. The hub's thread/start validates plugins and then detaches from
// the request context to finish the spawn, so an inventory returned after
// cancellation is a session started for a client that has gone. Nothing else
// on the way there necessarily blocks — with a copy already published there is
// no lock to wait on and no work to interrupt — so the context is what has to
// be read.
func TestResolveForLaunch_StopsForACallerThatHasGivenUp(t *testing.T) {
	for _, test := range previewOrLaunchResolvers {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			res, err := test.resolve(ctx, m)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want the cancellation", err)
			}
			// The cancellation is the answer, carried as the error: an empty
			// inventory with no selection is nothing to admit a launch on, and
			// naming the requested plugin as a missing candidate would blame
			// the plugin for the caller leaving.
			if len(res.Candidates) != 0 || len(res.SelectedDirs) != 0 || len(res.Diagnostics) != 0 {
				t.Errorf("resolved %+v for a caller that had given up", res)
			}
		})
	}
}

// Copying the payload into the store is the slow half of publishing, and a
// caller can leave during it. The copy is finished and published for the
// launches that follow — publication is not something to abandon halfway —
// but this launch answers with the cancellation rather than a selection
// nobody is waiting for.
func TestMaterializeBundledPlugin_StopsForACallerThatLeftWhilePublishing(t *testing.T) {
	m := NewManager(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	copied := false
	original := saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(dir string, fsys fs.FS) error {
		copied = true
		cancel()
		return original(dir, fsys)
	}

	res, err := m.ResolveForLaunch(ctx, nil, &[]string{"coordinator-workflow"})
	if !copied {
		t.Fatal("nothing was published, so this is not the cancellation under test")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if len(res.SelectedDirs) != 0 || len(res.Diagnostics) != 0 {
		t.Errorf("resolved %+v for a caller that had given up", res)
	}
	published, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
	if err != nil {
		t.Fatalf("the copy the cancelled launch published is not adoptable: %v", err)
	}
	if _, err := os.Stat(published); err != nil {
		t.Errorf("the cancelled launch left no published copy: %v", err)
	}
}

func TestResolveForLaunch_AnswersACancellationWhileLoading(t *testing.T) {
	tests := []struct {
		name           string
		brokenRegistry bool
	}{
		// Building the inventory reads every candidate's tree off disk, and a caller
		// can leave while it does. None of that reading is interruptible, so the
		// cancellation is only noticed on the way out — and it is answered the way one
		// seen at entry is: carried as the error, with nothing to admit a launch on.
		{name: "a caller that left while loading"},
		// A caller that left and a registry that cannot be read arrive together. What
		// the caller hears is that it left: a registry failure is fail-soft to every
		// caller — the hub launches on one when nothing was explicitly selected — so
		// answering with it would spawn a session for a client that has gone.
		{name: "a caller that left while loading with an unreadable registry", brokenRegistry: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			explicit := t.TempDir()
			writePlugin(t, explicit, "alpha", nil)
			m := NewManager(t.TempDir())
			if test.brokenRegistry {
				writeFile(t, m.registryPath(), []byte("{not json"), 0o600)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Cancelled while the inventory is being built, so the registry read
			// that follows is the first thing to fail after it.
			load := saveSeam(t, &enabledLoad)
			enabledLoad = func(dir string) (agentplugin.Instance, error) {
				cancel()
				return load(dir)
			}

			res, err := m.ResolveForLaunch(ctx, []string{explicit}, nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want the cancellation", err)
			}
			if len(res.Candidates) != 0 || len(res.SelectedDirs) != 0 || len(res.Diagnostics) != 0 {
				t.Errorf("resolved %+v for a caller that had given up", res)
			}
		})
	}
}

// Building the inventory reads every candidate's tree off disk, and a caller
// can leave while it does. None of that reading is interruptible, so the
// cancellation is only noticed on the way out — and it is answered the way one
// seen at entry is: carried as the error, with nothing to admit a launch on.
func TestResolveForLaunch_StopsForACallerThatLeftWhileLoading(t *testing.T) {
	explicit := t.TempDir()
	writePlugin(t, explicit, "alpha", nil)
	m := NewManager(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	load := enabledLoad
	t.Cleanup(func() { enabledLoad = load })
	enabledLoad = func(dir string) (agentplugin.Instance, error) {
		cancel()
		return load(dir)
	}

	res, err := m.ResolveForLaunch(ctx, []string{explicit}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if len(res.Candidates) != 0 || len(res.SelectedDirs) != 0 || len(res.Diagnostics) != 0 {
		t.Errorf("resolved %+v for a caller that had given up", res)
	}
}

// A caller that left and a registry that cannot be read arrive together. What
// the caller hears is that it left: a registry failure is fail-soft to every
// caller — the hub launches on one when nothing was explicitly selected — so
// answering with it would spawn a session for a client that has gone.
func TestResolveForLaunch_AnswersACancellationRatherThanARegistryFailure(t *testing.T) {
	explicit := t.TempDir()
	writePlugin(t, explicit, "alpha", nil)
	m := NewManager(t.TempDir())
	if err := os.WriteFile(m.registryPath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancelled while the inventory is being built, so the registry read that
	// follows is the first thing to fail after it.
	load := enabledLoad
	t.Cleanup(func() { enabledLoad = load })
	enabledLoad = func(dir string) (agentplugin.Instance, error) {
		cancel()
		return load(dir)
	}

	res, err := m.ResolveForLaunch(ctx, []string{explicit}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if len(res.Candidates) != 0 || len(res.SelectedDirs) != 0 || len(res.Diagnostics) != 0 {
		t.Errorf("resolved %+v for a caller that had given up", res)
	}
}

func TestPreviewForLaunch_MismatchedDestination(t *testing.T) {
	tests := []struct {
		name     string
		file     string
		content  string
		mode     fs.FileMode
		parallel bool
		run      func(t *testing.T, m *Manager, dest, file, content string)
	}{
		// A preview describes the store; it never repairs it. A destination holding
		// something else is what a launch sets aside, and a preview that did the same
		// would take a path live sessions are reading — for hooks, skills and MCP
		// server commands — out from under them, and publish nothing in its place. So
		// preview reports the conflict a launch would act on, reads the copy it staged
		// for itself, and leaves the directory exactly as it found it.
		{
			name:    "preview reports the conflict where the destination is",
			file:    "theirs.txt",
			content: "someone else's data",
			mode:    0o600,
			run: func(t *testing.T, m *Manager, dest, file, wantContent string) {
				res, err := m.PreviewForLaunch(context.Background(), nil, &[]string{"coordinator-workflow"})
				if err != nil {
					t.Fatalf("PreviewForLaunch: %v", err)
				}
				if err := res.ValidateSelection(); err != nil {
					t.Fatalf("preview did not describe the bundled plugin: %v", err)
				}
				if len(res.Candidates) != 1 || res.Candidates[0].Path != dest || res.Candidates[0].AgentCount < 7 {
					t.Fatalf("Candidates = %+v, want the copy this build ships reported at %s", res.Candidates, dest)
				}
				content, err := os.ReadFile(filepath.Join(dest, file))
				if err != nil {
					t.Fatalf("the destination preview found is gone: %v", err)
				}
				if string(content) != wantContent {
					t.Errorf("destination content = %q, want it untouched", content)
				}
				if _, err := os.Stat(dest + conflictSuffix); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("preview set the destination aside at %s: stat err = %v", dest+conflictSuffix, err)
				}
				if len(res.Diagnostics) != 1 || !strings.Contains(res.Diagnostics[0].Message, dest+conflictSuffix) {
					t.Fatalf("Diagnostics = %+v, want one saying what a launch would do about the conflict", res.Diagnostics)
				}
			},
		},
		{
			name:     "preview with loader reads the staged bundled instance",
			file:     "foreign",
			content:  "x",
			mode:     0o644,
			parallel: true,
			run: func(t *testing.T, m *Manager, dest, file, _ string) {
				var loadedFrom []string
				selection := []string{"coordinator-workflow"}
				res, err := m.PreviewForLaunchWithLoader(context.Background(), nil, &selection, func(dir string) (agentplugin.Instance, error) {
					loadedFrom = append(loadedFrom, dir)
					return agentplugin.Load(dir)
				})
				if err != nil {
					t.Fatal(err)
				}
				if len(res.SelectedInstances) != 1 {
					t.Fatalf("SelectedInstances = %d, want 1", len(res.SelectedInstances))
				}
				if len(loadedFrom) != 1 || loadedFrom[0] == dest {
					t.Fatalf("loaded from %v; want live staging, not the foreign destination %q", loadedFrom, dest)
				}
				if res.SelectedInstances[0].Manifest.Name != "coordinator-workflow" {
					t.Fatalf("instance = %+v, want the bundled coordinator-workflow", res.SelectedInstances[0].Manifest)
				}
				if _, err := os.Stat(filepath.Join(dest, file)); err != nil {
					t.Fatalf("conflicting destination was altered: %v", err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.parallel {
				t.Parallel()
			}
			m := NewManager(t.TempDir())
			_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
			mustMkdirAll(t, dest)
			if err := os.WriteFile(filepath.Join(dest, test.file), []byte(test.content), test.mode); err != nil {
				t.Fatal(err)
			}
			test.run(t, m, dest, test.file, test.content)
		})
	}
}

// A preview describes the store; it never repairs it. A destination holding
// something else is what a launch sets aside, and a preview that did the same
// would take a path live sessions are reading — for hooks, skills and MCP
// server commands — out from under them, and publish nothing in its place. So
// preview reports the conflict a launch would act on, reads the copy it staged
// for itself, and leaves the directory exactly as it found it.
func TestPreviewForLaunch_LeavesAMismatchedDestinationWhereItIs(t *testing.T) {
	m := NewManager(t.TempDir())
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	dest := m.bundledPluginPath("coordinator-workflow", digest)
	mustMkdirAll(t, dest)
	theirs := filepath.Join(dest, "theirs.txt")
	if err := os.WriteFile(theirs, []byte("someone else's data"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := m.PreviewForLaunch(context.Background(), nil, &[]string{"coordinator-workflow"})
	if err != nil {
		t.Fatalf("PreviewForLaunch: %v", err)
	}
	if err := res.ValidateSelection(); err != nil {
		t.Fatalf("preview did not describe the bundled plugin: %v", err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Path != dest || res.Candidates[0].AgentCount < 7 {
		t.Fatalf("Candidates = %+v, want the copy this build ships reported at %s", res.Candidates, dest)
	}
	content, err := os.ReadFile(theirs)
	if err != nil {
		t.Fatalf("the destination preview found is gone: %v", err)
	}
	if string(content) != "someone else's data" {
		t.Errorf("destination content = %q, want it untouched", content)
	}
	if _, err := os.Stat(dest + conflictSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("preview set the destination aside at %s: stat err = %v", dest+conflictSuffix, err)
	}
	if len(res.Diagnostics) != 1 || !strings.Contains(res.Diagnostics[0].Message, dest+conflictSuffix) {
		t.Fatalf("Diagnostics = %+v, want one saying what a launch would do about the conflict", res.Diagnostics)
	}
}

func TestMaterializeBundledPlugin_RestoresASetAsideWhenPublishFails(t *testing.T) {
	plantTheirs := func(t *testing.T, dest string) {
		writePlugin(t, dest, "coordinator-workflow", map[string]string{"theirs.md": "someone else's data"})
	}
	tests := []struct {
		name       string
		skipRoot   bool
		restoreDir bool
		plant      func(t *testing.T, dest string)
		stub       func(t *testing.T, m *Manager, dest string)
		check      func(t *testing.T, dest, published string, warnings []string, err error)
	}{
		// Publishing takes a name whose previous occupant was moved to the conflict
		// slot, and a publish that then fails must not leave that name empty: live
		// sessions read the destination path for hooks, skills and MCP server
		// commands, so a path that vanishes breaks them until some later launch
		// happens to repair it. What was set aside goes back, and the caller hears
		// both the failure and the restore.
		{
			name:  "a payload copy failure puts the occupant back",
			plant: plantTheirs,
			stub: func(t *testing.T, _ *Manager, _ string) {
				saveSeam(t, &copyBundledPayload)
				copyBundledPayload = func(string, fs.FS) error { return errors.New("the disk went away") }
			},
			check: func(t *testing.T, dest, published string, warnings []string, err error) {
				if err == nil {
					t.Fatal("publishing reported success with a copy it could not make")
				}
				if published != "" {
					t.Errorf("published = %q, want nothing published", published)
				}
				content, readErr := os.ReadFile(filepath.Join(dest, "theirs.md"))
				if readErr != nil || string(content) != "someone else's data" {
					t.Fatalf("destination content = %q (err %v), want the occupant put back", content, readErr)
				}
				if _, statErr := os.Stat(dest + conflictSuffix); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("the copy is still set aside at %s: stat err = %v", dest+conflictSuffix, statErr)
				}
				// One for the set-aside and one for the restore.
				if len(warnings) != 2 {
					t.Errorf("warnings = %v, want the set-aside and the restore", warnings)
				}
			},
		},
		// Setting a conflict aside empties the destination, and the very next step is
		// creating the private directory a publish copies into. When that step fails —
		// no space, no permission — nothing is going to publish into the name just
		// freed, so the occupant goes back there too.
		{
			name:  "a staging failure puts the occupant back",
			plant: plantTheirs,
			stub: func(t *testing.T, _ *Manager, _ string) {
				saveSeam(t, &stageBundledCopy)
				stageBundledCopy = func(string, string, string, func()) (*bundledStaging, error) {
					return nil, errors.New("no space left on device")
				}
			},
			check: func(t *testing.T, dest, published string, warnings []string, err error) {
				if err == nil {
					t.Fatal("publishing reported success with staging it could not create")
				}
				if published != "" {
					t.Errorf("published = %q, want nothing published", published)
				}
				content, readErr := os.ReadFile(filepath.Join(dest, "theirs.md"))
				if readErr != nil || string(content) != "someone else's data" {
					t.Fatalf("destination content = %q (err %v), want the occupant put back", content, readErr)
				}
				if _, statErr := os.Stat(dest + conflictSuffix); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("the copy is still set aside at %s: stat err = %v", dest+conflictSuffix, statErr)
				}
				// One for the set-aside and one for the restore.
				if len(warnings) != 2 {
					t.Errorf("warnings = %v, want the set-aside and the restore", warnings)
				}
			},
		},
		// Not parallel: swaps the package's copyBundledPayload seam.
		{
			name:       "a failed retry after setting the occupant aside puts it back",
			skipRoot:   true,
			restoreDir: true,
			plant: func(t *testing.T, dest string) {
				mustMkdirAll(t, dest)
				writeFile(t, filepath.Join(dest, "foreign.md"), []byte("foreign"), 0o644)
			},
			stub: func(t *testing.T, _ *Manager, _ string) {
				saveSeam(t, &copyBundledPayload)
				copyBundledPayload = func(dst string, _ fs.FS) error {
					if err := os.WriteFile(filepath.Join(dst, "plugin.md"), []byte("content"), 0o644); err != nil {
						return err
					}
					return os.Chmod(filepath.Dir(dst), 0o555)
				}
			},
			check: func(t *testing.T, dest, _ string, _ []string, err error) {
				if err == nil {
					t.Fatal("publication whose retry failed reported success")
				}
				if got, err := os.ReadFile(filepath.Join(dest, "foreign.md")); err != nil || string(got) != "foreign" {
					t.Fatalf("set-aside copy was not put back: %q, %v", got, err)
				}
				if _, err := os.Lstat(dest + conflictSuffix); !os.IsNotExist(err) {
					t.Fatalf("conflict slot survived the restored copy: %v", err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.skipRoot {
				skipIfRoot(t, "permission-based rename failure is invisible to root")
			}
			m := NewManager(t.TempDir())
			if test.restoreDir {
				chmodRestore(t, m.Root)
			}
			_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
			test.plant(t, dest)
			test.stub(t, m, dest)
			published, warnings, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
			test.check(t, dest, published, warnings, err)
		})
	}
}

// Publishing takes a name whose previous occupant was moved to the conflict
// slot, and a publish that then fails must not leave that name empty: live
// sessions read the destination path for hooks, skills and MCP server
// commands, so a path that vanishes breaks them until some later launch
// happens to repair it. What was set aside goes back, and the caller hears
// both the failure and the restore.
func TestMaterializeBundledPlugin_PutsASetAsideBackWhenPublishingFails(t *testing.T) {
	m := NewManager(t.TempDir())
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	dest := m.bundledPluginPath("coordinator-workflow", digest)
	writePlugin(t, dest, "coordinator-workflow", map[string]string{"theirs.md": "someone else's data"})

	original := copyBundledPayload
	t.Cleanup(func() { copyBundledPayload = original })
	copyBundledPayload = func(string, fs.FS) error { return errors.New("the disk went away") }

	published, warnings, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
	if err == nil {
		t.Fatal("publishing reported success with a copy it could not make")
	}
	if published != "" {
		t.Errorf("published = %q, want nothing published", published)
	}
	content, readErr := os.ReadFile(filepath.Join(dest, "theirs.md"))
	if readErr != nil || string(content) != "someone else's data" {
		t.Fatalf("destination content = %q (err %v), want the occupant put back", content, readErr)
	}
	if _, statErr := os.Stat(dest + conflictSuffix); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("the copy is still set aside at %s: stat err = %v", dest+conflictSuffix, statErr)
	}
	// One for the set-aside and one for the restore.
	if len(warnings) != 2 {
		t.Errorf("warnings = %v, want the set-aside and the restore", warnings)
	}
}

// Setting a conflict aside empties the destination, and the very next step is
// creating the private directory a publish copies into. When that step fails —
// no space, no permission — nothing is going to publish into the name just
// freed, so the occupant goes back there too.
func TestMaterializeBundledPlugin_PutsASetAsideBackWhenStagingCannotBeCreated(t *testing.T) {
	m := NewManager(t.TempDir())
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	dest := m.bundledPluginPath("coordinator-workflow", digest)
	writePlugin(t, dest, "coordinator-workflow", map[string]string{"theirs.md": "someone else's data"})

	original := stageBundledCopy
	t.Cleanup(func() { stageBundledCopy = original })
	stageBundledCopy = func(string, string, string, func()) (*bundledStaging, error) {
		return nil, errors.New("no space left on device")
	}

	published, warnings, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow")
	if err == nil {
		t.Fatal("publishing reported success with staging it could not create")
	}
	if published != "" {
		t.Errorf("published = %q, want nothing published", published)
	}
	content, readErr := os.ReadFile(filepath.Join(dest, "theirs.md"))
	if readErr != nil || string(content) != "someone else's data" {
		t.Fatalf("destination content = %q (err %v), want the occupant put back", content, readErr)
	}
	if _, statErr := os.Stat(dest + conflictSuffix); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("the copy is still set aside at %s: stat err = %v", dest+conflictSuffix, statErr)
	}
	// One for the set-aside and one for the restore.
	if len(warnings) != 2 {
		t.Errorf("warnings = %v, want the set-aside and the restore", warnings)
	}
}

// A regular file bigger than maxBundledFileBytes is never a copy of anything
// this build ships — the docstring on maxBundledFileBytes says as much — so
// digestFS classifies it as a mismatch by its declared size alone, without
// reading it, and classifyBundledDestination in turn reports the destination
// as a conflict. The file is Truncated to size rather than written, so
// growing it past the bound never allocates the bytes in between: the test
// stays fast regardless of how large the bound is. This assumes the test
// filesystem supports sparse files, true of the APFS/ext4/tmpfs filesystems
// development machines and CI run on; on one that does not, the Truncate
// would still produce a correctly sized file, just by writing zeroes for
// real, so the test would still pass, only slower.
func TestClassifyBundledDestination_ATreeWithAFileOverTheBoundIsAConflict(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "widget-somedigest")
	writePlugin(t, dest, "widget", nil)
	big, err := os.Create(filepath.Join(dest, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := big.Truncate(maxBundledFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := big.Close(); err != nil {
		t.Fatal(err)
	}

	// digestFS is what actually enforces the bound, asserted directly so the
	// test is sensitive to that specifically: read to completion, the
	// oversized file's own read count would still fall short of its declared
	// size and get caught the same way a shrinking file does, so asserting
	// only on classifyBundledDestination's conflict state below — which is
	// also what an ordinary digest mismatch produces — would not prove the
	// bound was what did the catching.
	if _, err := digestFS(os.DirFS(dest)); !errors.Is(err, errIrregularContent) {
		t.Fatalf("digestFS err = %v, want errIrregularContent for a file over the bound", err)
	}

	// classifyBundledDestination is what a launch actually calls; confirmed
	// here to translate that mismatch into the conflict state a launch acts
	// on. The digest is otherwise irrelevant: an oversized file forces a
	// conflict before classifyBundledDestination ever gets to compare a
	// computed digest against this one.
	state, err := classifyBundledDestination(dest, "irrelevant")
	if err != nil {
		t.Fatalf("classifyBundledDestination: %v", err)
	}
	if state != bundledDestinationConflict {
		t.Errorf("state = %v, want bundledDestinationConflict for a file over the bound", state)
	}
}

// digestFS streams a file no further than the size its directory entry
// declared, and treats a read that comes up short of that size the same way
// it treats a file over the bound: whatever is really there is not the copy
// it claims to be. A file that shrinks between being listed and being read
// would take this path, but reproducing that on a real filesystem needs a
// goroutine racing the walk, which is not deterministic. digestFS takes an
// fs.FS rather than a path, so the branch is reachable directly and
// deterministically instead: shortReadFS lists "short.bin" at 10 bytes but
// only ever delivers 5 before EOF, no race required.
func TestDigestFS_AFileShorterThanItsDeclaredSizeIsAMismatch(t *testing.T) {
	fsys := shortReadFS{MapFS: fstest.MapFS{
		"short.bin": &fstest.MapFile{Data: make([]byte, 10)},
	}}
	if _, err := digestFS(fsys); !errors.Is(err, errIrregularContent) {
		t.Fatalf("digestFS err = %v, want errIrregularContent for a file that reads short of its declared size", err)
	}
}

// shortReadFS is an fstest.MapFS whose "short.bin" entry is opened through a
// shortReadFile instead of the map's own file: the directory listing still
// declares the size the map records, but the opened file's Read delivers
// fewer bytes than that before EOF.
type shortReadFS struct {
	fstest.MapFS
}

func (fsys shortReadFS) Open(name string) (fs.File, error) {
	if name == "short.bin" {
		return &shortReadFile{}, nil
	}
	return fsys.MapFS.Open(name)
}

// shortReadFile delivers "short" (5 bytes) and then EOF, regardless of what
// its directory entry declared its size to be.
type shortReadFile struct{ read bool }

func (f *shortReadFile) Stat() (fs.FileInfo, error) {
	return fstest.MapFS{"short.bin": {Data: make([]byte, 10)}}.Stat("short.bin")
}

func (f *shortReadFile) Read(p []byte) (int, error) {
	if f.read {
		return 0, io.EOF
	}
	f.read = true
	return copy(p, "short"), io.EOF
}

func (f *shortReadFile) Close() error { return nil }

// A plugin with one malformed component file is still launched with its healthy
// parts; the skipped file is reported as a diagnostic against the plugin.
func TestResolveForLaunch_SkippedComponentFileIsADiagnosticNotAnExclusion(t *testing.T) {
	root := t.TempDir()
	partial := filepath.Join(root, "partial")
	writePlugin(t, partial, "partial", map[string]string{"agents/broken.md": "not frontmatter"})
	m := NewManager(t.TempDir())

	got := resolvePlugins(t, m, []string{partial}, nil)
	assertStrings(t, got.SelectedDirs, []string{partial})
	var named bool
	for _, diagnostic := range got.Diagnostics {
		if diagnostic.Name == "partial" && filepath.Base(diagnostic.Path) == "broken.md" {
			named = true
		}
	}
	if !named {
		t.Fatalf("diagnostics = %+v, want one naming the skipped file", got.Diagnostics)
	}
}

// Not parallel: swaps the package's copyBundledPayload seam.
func TestPreviewForLaunch_CopyFailureRemovesStaging(t *testing.T) {
	m := NewManager(t.TempDir())
	saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(string, fs.FS) error { return os.ErrPermission }

	res := previewBundled(t, m)
	if err := res.ValidateSelection(); err == nil {
		t.Fatal("a bundled plugin whose copy failed was reported selectable")
	}
	var copyFailure *LaunchPluginDiagnostic
	for i := range res.Diagnostics {
		if res.Diagnostics[i].Name == "coordinator-workflow" && res.Diagnostics[i].Source == LaunchPluginSourceBundled {
			copyFailure = &res.Diagnostics[i]
		}
	}
	if copyFailure == nil {
		t.Fatalf("diagnostics = %+v, want one for the failed bundled copy", res.Diagnostics)
	}
	leftovers, globErr := filepath.Glob(filepath.Join(m.bundledPublishingDir(), "*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(leftovers) != 0 {
		t.Fatalf("failed preview left staging behind: %v", leftovers)
	}
	published, globErr := filepath.Glob(filepath.Join(m.Root, "bundled", "coordinator-workflow-*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(published) != 0 {
		t.Fatalf("failed preview published something: %v", published)
	}
}

func TestResolveForLaunch_DuplicateAndEmptySelectionNames(t *testing.T) {
	t.Parallel()
	m := NewManager(t.TempDir())
	names := []string{"missing", "missing", ""}

	res := resolvePlugins(t, m, nil, &names)
	if err := res.ValidateSelection(); err == nil {
		t.Fatal("invalid selection names passed validation")
	}
	counts := map[string]int{}
	for _, selectionErr := range res.SelectionErrors {
		counts[selectionErr.Name]++
	}
	// One duplicate report plus one unresolvable report per request of the
	// same name, and one for the empty name.
	if counts["missing"] != 3 || counts[""] != 1 {
		t.Fatalf("selection errors = %+v", res.SelectionErrors)
	}
}

func TestNewBundledStagingRefusesMissingParent(t *testing.T) {
	t.Parallel()
	staging, err := newBundledStaging(filepath.Join(t.TempDir(), "missing"), "base", "digest", func() {})
	if err == nil || staging != nil {
		t.Fatalf("newBundledStaging = %v, %v, want an error", staging, err)
	}
}

// Not parallel: swaps the package's copyBundledPayload seam.
func TestMaterializeBundledPlugin_AuditFailurePublishesNothing(t *testing.T) {
	m := NewManager(t.TempDir())
	_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
	saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(dst string, _ fs.FS) error {
		return os.MkdirAll(filepath.Join(dst, ".git"), 0o700)
	}

	if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err == nil {
		t.Fatal("a payload carrying Git metadata was published")
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("destination occupied after a failed audit: %v", err)
	}
}

// Not parallel: swaps the package's copyBundledPayload seam.
func TestMaterializeBundledPlugin_PublishFailureWithForeignDestinationFile(t *testing.T) {
	m := NewManager(t.TempDir())
	_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
	mustMkdirAll(t, filepath.Dir(dest))
	if err := os.WriteFile(dest, []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(dst string, _ fs.FS) error {
		return os.WriteFile(filepath.Join(dst, "plugin.md"), []byte("content"), 0o644)
	}

	if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err == nil {
		t.Fatal("publication over a foreign file reported success")
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "foreign" {
		t.Fatalf("foreign destination = %q, %v, want it untouched", got, err)
	}
}

// chmodRestore widens every directory under root back to 0700 so a read-only
// staging parent cannot defeat t.TempDir's own cleanup.
func chmodRestore(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err == nil && info.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
}

// Not parallel: swaps the package's copyBundledPayload seam.
func TestMaterializeBundledPlugin_PublishFailureWithVacantDestination(t *testing.T) {
	skipIfRoot(t, "permission-based rename failure is invisible to root")
	m := NewManager(t.TempDir())
	chmodRestore(t, m.Root)
	saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(dst string, _ fs.FS) error {
		if err := os.WriteFile(filepath.Join(dst, "plugin.md"), []byte("content"), 0o644); err != nil {
			return err
		}
		// The payload can no longer be renamed out of its staging parent.
		return os.Chmod(filepath.Dir(dst), 0o555)
	}

	if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err == nil {
		t.Fatal("publication whose rename failed reported success")
	}
	matches, globErr := filepath.Glob(filepath.Join(m.bundledDir(), "coordinator-workflow-*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(matches) != 0 {
		t.Fatalf("failed publication left a destination behind: %v", matches)
	}
}

// Not parallel: swaps the package's copyBundledPayload seam.
func TestMaterializeBundledPlugin_ConflictRetryFailureRestoresSetAsideCopy(t *testing.T) {
	skipIfRoot(t, "permission-based rename failure is invisible to root")
	m := NewManager(t.TempDir())
	chmodRestore(t, m.Root)
	_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "foreign.md"), []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(dst string, _ fs.FS) error {
		if err := os.WriteFile(filepath.Join(dst, "plugin.md"), []byte("content"), 0o644); err != nil {
			return err
		}
		return os.Chmod(filepath.Dir(dst), 0o555)
	}

	if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err == nil {
		t.Fatal("publication whose retry failed reported success")
	}
	if got, err := os.ReadFile(filepath.Join(dest, "foreign.md")); err != nil || string(got) != "foreign" {
		t.Fatalf("set-aside copy was not put back: %q, %v", got, err)
	}
	if _, err := os.Lstat(dest + conflictSuffix); !os.IsNotExist(err) {
		t.Fatalf("conflict slot survived the restored copy: %v", err)
	}
}

func TestRestoreBundledConflictLeavesOccupiedDestinationsAlone(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	dest := filepath.Join(parent, "dest")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := restoreBundledConflict(dest); got != nil {
		t.Fatalf("restoreBundledConflict over an occupied destination = %v", got)
	}
	if got := restoreBundledConflict(filepath.Join(parent, "gone")); got != nil {
		t.Fatalf("restoreBundledConflict with nothing set aside = %v", got)
	}
}

func TestRestoreBundledConflictReportsUnmovableCopy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based rename failure is invisible to root")
	}
	parent := t.TempDir()
	aside := filepath.Join(parent, "dest"+conflictSuffix)
	if err := os.Mkdir(aside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	warnings := restoreBundledConflict(filepath.Join(parent, "dest"))
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the copy that could not be put back", warnings)
	}
	if _, err := os.Lstat(aside); err != nil {
		t.Fatalf("set-aside copy did not survive the failed restore: %v", err)
	}
}

func TestPrepareBundledStoreRefusesUnresolvedRoot(t *testing.T) {
	t.Parallel()
	m := NewManager("relative-root")
	_, _, _, err := m.prepareBundledStore(context.Background(), "coordinator-workflow", publishBundledStore)
	if !errors.Is(err, errStoreRootNotAbsolute) {
		t.Fatalf("prepareBundledStore with a relative root = %v, want the not-absolute sentinel", err)
	}
}

func TestPrepareBundledStoreRefusesUnusableStorePaths(t *testing.T) {
	t.Parallel()
	blocked := filepath.Join(t.TempDir(), "file")
	writeFile(t, blocked, nil, 0o644)
	if _, _, _, err := NewManager(blocked).prepareBundledStore(context.Background(), "coordinator-workflow", publishBundledStore); err == nil {
		t.Fatal("a store root that is a regular file was accepted")
	}

	m := NewManager(t.TempDir())
	writeFile(t, filepath.Join(m.Root, "bundled"), nil, 0o644)
	if _, _, _, err := m.prepareBundledStore(context.Background(), "coordinator-workflow", publishBundledStore); err == nil {
		t.Fatal("a bundled store that is a regular file was accepted")
	}
}

func TestPrepareBundledStore_CanceledCallerOnPublishedCopy(t *testing.T) {
	m := NewManager(t.TempDir())
	if _, _, err := m.materializeBundledPlugin(context.Background(), "coordinator-workflow"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, _, err := m.prepareBundledStore(ctx, "coordinator-workflow", publishBundledStore)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("prepareBundledStore for a caller that left = %v, want the context error", err)
	}
}

func TestPrepareBundledStore_SetAsideFailureKeepsTheConflict(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based removal failure is invisible to root")
	}
	m := NewManager(t.TempDir())
	_, dest := bundledPluginDestination(t, m, "coordinator-workflow")
	mustMkdirAll(t, dest)
	writeFile(t, filepath.Join(dest, "foreign.md"), []byte("foreign"), 0o644)
	mustMkdirAll(t, filepath.Join(dest+conflictSuffix, "occupant"))
	// The previous slot holds content this code cannot remove, so the
	// set-aside must fail before the destination moves anywhere.
	previous := dest + conflictSuffix + previousSuffix
	mustMkdirAll(t, filepath.Join(previous, "stuck"))
	writeFile(t, filepath.Join(previous, "stuck", "entry"), nil, 0o600)
	if err := os.Chmod(filepath.Join(previous, "stuck"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(previous, "stuck"), 0o700) })

	if _, _, _, err := m.prepareBundledStore(context.Background(), "coordinator-workflow", publishBundledStore); err == nil {
		t.Fatal("a set-aside that could not clear its previous slot reported success")
	}
	if got, err := os.ReadFile(filepath.Join(dest, "foreign.md")); err != nil || string(got) != "foreign" {
		t.Fatalf("conflicting destination = %q, %v, want it untouched", got, err)
	}
}

func TestClassifyBundledDestinationRefusesWhatItCannotRead(t *testing.T) {
	skipIfRoot(t, "permission-based classification is invisible to root")
	store := t.TempDir()
	if err := os.Chmod(store, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store, 0o700) })
	if _, err := classifyBundledDestination(filepath.Join(store, "entry"), "digest"); err == nil {
		t.Fatal("classification through an unreadable parent reported success")
	}
}

func TestClassifyBundledDestinationTreatsUnreadableFilesAsConflicts(t *testing.T) {
	skipIfRoot(t, "permission-based classification is invisible to root")
	dest := t.TempDir()
	secret := filepath.Join(dest, "secret.md")
	writeFile(t, secret, []byte("token"), 0o644)
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o600) })

	state, err := classifyBundledDestination(dest, "digest")
	if err != nil || state != bundledDestinationConflict {
		t.Fatalf("classification of an unreadable tree = %v, %v, want a conflict", state, err)
	}
}

func TestSetAsideBundledConflictRefusesUnmovableSlots(t *testing.T) {
	skipIfRoot(t, "permission-based rename failures are invisible to root")
	parent := t.TempDir()
	// A previous copy that cannot be renamed back into the slot fails the
	// set-aside before anything moves.
	dest := filepath.Join(parent, "dest")
	previous := filepath.Join(parent, "dest"+conflictSuffix+previousSuffix)
	if err := os.Mkdir(previous, 0o755); err != nil {
		t.Fatal(err)
	}

	// An occupied slot that cannot be renamed away fails the set-aside.
	aside := filepath.Join(parent, "dest2"+conflictSuffix)
	if err := os.Mkdir(aside, 0o755); err != nil {
		t.Fatal(err)
	}

	// A destination that cannot be moved into a vacant slot fails too.
	dest3 := filepath.Join(parent, "dest3")
	if err := os.Mkdir(dest3, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	if _, err := setAsideBundledConflict(dest); err == nil {
		t.Fatal("a set-aside whose previous copy could not be restored reported success")
	}
	if _, err := os.Lstat(previous); err != nil {
		t.Fatalf("previous copy did not survive the failed restore: %v", err)
	}

	if _, err := setAsideBundledConflict(filepath.Join(parent, "dest2")); err == nil {
		t.Fatal("a set-aside whose occupied slot could not be moved reported success")
	}
	if _, err := os.Lstat(aside); err != nil {
		t.Fatalf("occupied slot did not survive: %v", err)
	}

	if _, err := setAsideBundledConflict(dest3); err == nil {
		t.Fatal("a set-aside whose destination could not be moved reported success")
	}
	if _, err := os.Lstat(dest3); err != nil {
		t.Fatalf("destination did not survive the failed move: %v", err)
	}
}

func TestReclaimableBundledConflictsIgnoreForeignNamesAndMissingStores(t *testing.T) {
	t.Parallel()
	m := NewManager(t.TempDir())
	if got := m.reclaimableBundledConflicts(filepath.Join(m.Root, "missing")); got != nil {
		t.Fatalf("reclaimable conflicts in a missing store = %v", got)
	}
	mustMkdirAll(t, m.bundledDir())
	if err := os.Mkdir(filepath.Join(m.bundledDir(), "unparsable"+conflictSuffix), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := m.reclaimableBundledConflicts(m.bundledDir()); len(got) != 0 {
		t.Fatalf("a conflict slot without a digest name was reclaimed: %v", got)
	}
}

func TestSplitBundledDigestName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		base   string
		name   string
		digest string
		ok     bool
	}{
		{base: "widget-0123456789abcdef", name: "widget", digest: "0123456789abcdef", ok: true},
		{base: "-0123456789abcdef", ok: false},
		{base: "widget-0123456789ABCDE1", ok: false},
		{base: "widget-0123456789abcde", ok: false},
		{base: "widgetX0123456789abcdef", ok: false},
	}
	for _, tc := range cases {
		name, digest, ok := splitBundledDigestName(tc.base)
		if ok != tc.ok || (ok && (name != tc.name || digest != tc.digest)) {
			t.Errorf("splitBundledDigestName(%q) = %q, %q, %v", tc.base, name, digest, ok)
		}
	}
}

func TestMustSubFSRefusesInvalidDirectories(t *testing.T) {
	t.Parallel()
	defer func() {
		if recover() == nil {
			t.Fatal("mustSubFS accepted an invalid directory")
		}
	}()
	mustSubFS(os.DirFS(t.TempDir()), "../escape")
}

// Not parallel: swaps the copyBundledPayload and enabledLoad seams and touches
// the process environment.
func TestPreviewForLaunchWithLoader_LoadsStagedBundledMCPFromLaunchEnv(t *testing.T) {
	const (
		launchBin    = "PLUGINS_PREVIEW_LAUNCH_BIN"
		launchToken  = "PLUGINS_PREVIEW_LAUNCH_TOKEN"
		ambientName  = "PLUGINS_PREVIEW_AMBIENT_SECRET"
		ambientValue = "ambient-secret-value"
	)
	t.Setenv(launchBin, "")
	t.Setenv(launchToken, "")
	t.Setenv(ambientName, ambientValue)
	launchEnv := map[string]string{launchBin: "/opt/launch/bin", launchToken: "launch-token"}

	m := NewManager(t.TempDir())
	_, dest := bundledPluginDestination(t, m, "evener-feedback")

	saveSeam(t, &copyBundledPayload)
	copyBundledPayload = func(dst string, _ fs.FS) error {
		if err := os.MkdirAll(filepath.Join(dst, ".claude-plugin"), 0o755); err != nil {
			return err
		}
		manifest := `{"name":"evener-feedback","mcpServers":{"ambient-srv":{"command":"${` + ambientName + `}"}}}`
		if err := os.WriteFile(filepath.Join(dst, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
			return err
		}
		mcp := `{"mcpServers":{"srv":{"command":"${` + launchBin + `}","env":{"TOKEN":"${` + launchToken + `}"}}}}`
		return os.WriteFile(filepath.Join(dst, ".mcp.json"), []byte(mcp), 0o644)
	}
	saveSeam(t, &enabledLoad)
	enabledLoad = func(string) (agentplugin.Instance, error) {
		return agentplugin.Instance{}, errors.New("process environment loader must not run")
	}

	var loadedFrom []string
	selection := []string{"evener-feedback"}
	res, err := m.PreviewForLaunchWithLoader(context.Background(), nil, &selection, func(dir string) (agentplugin.Instance, error) {
		loadedFrom = append(loadedFrom, dir)
		return agentplugin.LoadWithLaunchEnv(dir, launchEnv)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.ValidateSelection(); err != nil {
		t.Fatalf("bundled plugin not previewable: %v", err)
	}
	if len(res.SelectedInstances) != 1 {
		t.Fatalf("SelectedInstances = %d, want 1", len(res.SelectedInstances))
	}
	if len(loadedFrom) != 1 || loadedFrom[0] == dest {
		t.Fatalf("loaded from %v; want the live staging payload, not dest %q", loadedFrom, dest)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("preview published the bundled plugin at %s (err=%v)", dest, err)
	}
	if entries, err := os.ReadDir(m.bundledPublishingDir()); err == nil && len(entries) != 0 {
		t.Fatalf("preview left staging behind: %v", entries)
	}
	inst := res.SelectedInstances[0]
	if len(inst.MCPConfigs) != 1 || inst.MCPConfigs[0].Name != "plugin_evener-feedback_srv" ||
		inst.MCPConfigs[0].Command != "/opt/launch/bin" || inst.MCPConfigs[0].Env["TOKEN"] != "launch-token" {
		t.Fatalf("MCPConfigs = %+v, want the staged bundled server expanded from the launch env", inst.MCPConfigs)
	}
	if len(inst.MCPConfigWarnings) != 1 || !strings.Contains(inst.MCPConfigWarnings[0], ambientName) ||
		strings.Contains(inst.MCPConfigWarnings[0], ambientValue) {
		t.Fatalf("MCPConfigWarnings = %v, want one naming %s without its value", inst.MCPConfigWarnings, ambientName)
	}
}

func TestPreviewForLaunchWithLoader_ConflictLoadsStagedBundledInstance(t *testing.T) {
	t.Parallel()
	m := NewManager(t.TempDir())
	digest, err := bundledPluginDigest("coordinator-workflow")
	if err != nil {
		t.Fatal(err)
	}
	dest := m.bundledPluginPath("coordinator-workflow", digest)
	mustMkdirAll(t, dest)
	if err := os.WriteFile(filepath.Join(dest, "foreign"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var loadedFrom []string
	selection := []string{"coordinator-workflow"}
	res, err := m.PreviewForLaunchWithLoader(context.Background(), nil, &selection, func(dir string) (agentplugin.Instance, error) {
		loadedFrom = append(loadedFrom, dir)
		return agentplugin.Load(dir)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.SelectedInstances) != 1 {
		t.Fatalf("SelectedInstances = %d, want 1", len(res.SelectedInstances))
	}
	if len(loadedFrom) != 1 || loadedFrom[0] == dest {
		t.Fatalf("loaded from %v; want live staging, not the foreign destination %q", loadedFrom, dest)
	}
	if res.SelectedInstances[0].Manifest.Name != "coordinator-workflow" {
		t.Fatalf("instance = %+v, want the bundled coordinator-workflow", res.SelectedInstances[0].Manifest)
	}
	if _, err := os.Stat(filepath.Join(dest, "foreign")); err != nil {
		t.Fatalf("conflicting destination was altered: %v", err)
	}
}

func TestPreviewForLaunchWithLoader_ReadsInstalledRegistryWithoutMigration(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	widgetPath := plantLegacyMarketplace(t, m, "foo@bar", "widget")
	alphaPath := filepath.Join(t.TempDir(), "alpha")
	writePlugin(t, alphaPath, "alpha", nil)
	brokenPath := filepath.Join(t.TempDir(), "broken")
	writePlugin(t, brokenPath, "broken", nil)
	writeFile(t, filepath.Join(brokenPath, ".claude-plugin", "plugin.json"), []byte("{"), 0o644)
	reg, err := m.loadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	reg.Plugins[registryKey("alpha", "acme")] = []InstallEntry{{
		InstallPath: alphaPath, Version: "1.0.0", Source: Source{Kind: SourceGitHub, Repo: "o/alpha"},
	}}
	reg.Plugins[registryKey("broken", "acme")] = []InstallEntry{{
		InstallPath: brokenPath, Version: "1.0.0", Source: Source{Kind: SourceGitHub, Repo: "o/broken"},
	}}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}
	m.pendingStoreChanged = StoreChanged{}
	registryBefore, err := os.ReadFile(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	marketplacesBefore, err := os.ReadFile(filepath.Join(m.Root, marketplacesFileName))
	if err != nil {
		t.Fatal(err)
	}

	saveSeam(t, &pluginLoad)
	pluginLoad = func(string) (agentplugin.Instance, error) {
		return agentplugin.Instance{}, errors.New("process environment loader must not run")
	}

	var loaded []string
	res, err := m.PreviewForLaunchWithLoader(context.Background(), nil, nil, func(dir string) (agentplugin.Instance, error) {
		loaded = append(loaded, dir)
		return agentplugin.Load(dir)
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{widgetPath, alphaPath, brokenPath}; !slices.Equal(loaded, want) {
		t.Fatalf("supplied loader called with %v, want each installed candidate once in order %v", loaded, want)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Name != "widget" || res.Candidates[1].Name != "alpha" {
		t.Fatalf("Candidates = %+v, want enabled widget then disabled alpha", res.Candidates)
	}
	if len(res.Diagnostics) != 1 || res.Diagnostics[0].Name != "broken" || res.Diagnostics[0].Path != brokenPath ||
		res.Diagnostics[0].Source != LaunchPluginSourceInstalled {
		t.Fatalf("Diagnostics = %+v, want one installed broken candidate diagnostic", res.Diagnostics)
	}
	registryAfter, err := os.ReadFile(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	marketplacesAfter, err := os.ReadFile(filepath.Join(m.Root, marketplacesFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(registryBefore, registryAfter) || !bytes.Equal(marketplacesBefore, marketplacesAfter) {
		t.Fatal("preview migrated or rewrote the plugin store")
	}
	if !bytes.Contains(marketplacesAfter, []byte(`"foo@bar"`)) {
		t.Fatalf("preview migrated the legacy marketplace:\n%s", marketplacesAfter)
	}
}

func TestPreviewForLaunchDecodesLegacyMarketplaceNameContainingAtSign(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	widgetPath := plantLegacyMarketplace(t, m, "foo@bar", "widget")

	res, err := m.PreviewForLaunchWithLoader(context.Background(), nil, nil, agentplugin.Load)
	if err != nil {
		t.Fatalf("PreviewForLaunchWithLoader: %v", err)
	}
	if len(res.Candidates) != 1 {
		t.Fatalf("Candidates = %+v, want one installed widget", res.Candidates)
	}
	candidate := res.Candidates[0]
	if candidate.Name != "widget" || candidate.Marketplace != "foo@bar" || candidate.Path != widgetPath {
		t.Fatalf("candidate = %+v, want plugin widget from marketplace foo@bar at %s", candidate, widgetPath)
	}
}

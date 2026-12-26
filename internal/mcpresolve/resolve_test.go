package mcpresolve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/plugins"
)

// staticEnv is a minimal ExecutionEnvironment whose git root is always
// absent, so discovery sees no project layer and runs no subprocess.
type staticEnv struct {
	dir string
}

func (e staticEnv) Initialize() error                           { return nil }
func (e staticEnv) Cleanup()                                    {}
func (e staticEnv) WorkingDirectory() string                    { return e.dir }
func (e staticEnv) Platform() string                            { return "test" }
func (e staticEnv) OSVersion() string                           { return "test" }
func (e staticEnv) ReadFile(string, *int, *int) (string, error) { return "", os.ErrNotExist }
func (e staticEnv) WriteFile(string, string) (string, error)    { return "", nil }
func (e staticEnv) EditFile(string, string, string, bool) (string, error) {
	return "", nil
}
func (e staticEnv) FileExists(string) bool                                          { return false }
func (e staticEnv) Glob(context.Context, string, string, ...bool) ([]string, error) { return nil, nil }
func (e staticEnv) Grep(context.Context, string, string, string, bool, int, string, ...int) (string, error) {
	return "", nil
}
func (e staticEnv) ListDirectory(string, int) ([]execenv.DirEntry, error) { return nil, nil }
func (e staticEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return execenv.ExecResult{ExitCode: 1}, nil
}

func writePluginFixture(t *testing.T, manifest string, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func registerInstalledPlugin(t *testing.T, mgr *plugins.Manager, key, dir string) {
	t.Helper()
	type source struct {
		Source string `json:"source"`
		Path   string `json:"path,omitempty"`
	}
	type entry struct {
		InstallPath string `json:"installPath"` //nolint:tagliatelle // matches Claude Code plugin/marketplace JSON schema
		Version     string `json:"version"`
		Enabled     bool   `json:"enabled"`
		Source      source `json:"source"`
	}
	body, err := json.Marshal(map[string]any{
		"version": 2,
		"plugins": map[string][]entry{
			key: {{
				InstallPath: dir,
				Version:     "1.0.0",
				Enabled:     true,
				Source:      source{Source: "directory", Path: dir},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mgr.Root, "installed_plugins.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

type treeEntry struct {
	mode    os.FileMode
	size    int64
	modTime time.Time
	hash    string
}

func snapshotTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	entries := map[string]treeEntry{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := treeEntry{mode: info.Mode(), size: info.Size(), modTime: info.ModTime()}
		if !d.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			entry.hash = hex.EncodeToString(sum[:])
		}
		entries[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return entries
}

func TestMCPResolve_PreviewDoesNotMutatePluginStore(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	ctx := context.Background()

	mgr := plugins.NewManager(t.TempDir())
	// Publish the bundled plugin first so preview sees a settled store; what
	// Resolve must leave untouched is that settled store.
	published := []string{"evener-feedback"}
	if _, err := mgr.ResolveForLaunch(ctx, nil, &published); err != nil {
		t.Fatalf("publishing bundled fixture: %v", err)
	}
	// Plant abandoned staging that ResolveForLaunch would sweep. Preview must
	// leave it exactly where it is.
	abandoned := filepath.Join(mgr.Root, "bundled", ".stage-abandoned-123")
	if err := os.MkdirAll(abandoned, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandoned, ".evener-staging"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(abandoned, ".evener-staging"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(abandoned, old, old); err != nil {
		t.Fatal(err)
	}
	fixtureDir := writePluginFixture(t, `{"name":"fixture"}`, map[string]string{
		".mcp.json": `{"mcpServers":{"srv":{"command":"fixture-cmd"}}}`,
	})
	registerInstalledPlugin(t, mgr, "fixture@local", fixtureDir)

	enabled := []string{"evener-feedback", "fixture"}
	workDir := t.TempDir()
	before := snapshotTree(t, mgr.Root)
	result, err := Resolve(ctx, Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		PluginManager:  mgr,
		EnabledPlugins: &enabled,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	after := snapshotTree(t, mgr.Root)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("Resolve mutated the plugin store:\nbefore=%+v\nafter=%+v", before, after)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none", result.Warnings)
	}
	cfg, ok := Find(result.Configs, "plugin_fixture_srv")
	if !ok || cfg.Command != "fixture-cmd" {
		t.Fatalf("Find(plugin_fixture_srv) = %+v, %v; want the installed fixture server", cfg, ok)
	}
}

func TestMCPResolve_UnpublishedBundledPluginResolvesWithoutPublishing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	ctx := context.Background()

	mgr := plugins.NewManager(t.TempDir())
	preview, err := mgr.PreviewForLaunch(ctx, nil, &[]string{"evener-feedback"})
	if err != nil {
		t.Fatalf("PreviewForLaunch: %v", err)
	}
	if len(preview.Candidates) != 1 || preview.Candidates[0].Path == "" {
		t.Fatalf("preview candidates = %+v, want the unpublished bundled destination", preview.Candidates)
	}
	dest := preview.Candidates[0].Path

	fixtureDir := writePluginFixture(t, `{"name":"fixture"}`, map[string]string{
		".mcp.json": `{"mcpServers":{"srv":{"command":"fixture-cmd"}}}`,
	})
	registerInstalledPlugin(t, mgr, "fixture@local", fixtureDir)
	enabled := []string{"evener-feedback", "fixture"}
	workDir := t.TempDir()
	result, err := Resolve(ctx, Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		PluginManager:  mgr,
		EnabledPlugins: &enabled,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none for an unpublished bundled selection", result.Warnings)
	}
	if cfg, ok := Find(result.Configs, "plugin_fixture_srv"); !ok || cfg.Command != "fixture-cmd" {
		t.Fatalf("plugin_fixture_srv = %+v, %v", cfg, ok)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("Resolve materialized the unpublished bundled plugin at %s (err=%v)", dest, err)
	}
}

func TestMCPResolve_ConflictDestinationDoesNotLoadForeignPlugin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	ctx := context.Background()

	mgr := plugins.NewManager(t.TempDir())
	preview, err := mgr.PreviewForLaunch(ctx, nil, &[]string{"coordinator-workflow"})
	if err != nil {
		t.Fatalf("PreviewForLaunch: %v", err)
	}
	if len(preview.Candidates) != 1 || preview.Candidates[0].Path == "" {
		t.Fatalf("preview candidates = %+v, want the bundled destination", preview.Candidates)
	}
	dest := preview.Candidates[0].Path
	if err := os.MkdirAll(filepath.Join(dest, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, ".claude-plugin", "plugin.json"),
		[]byte(`{"name":"coordinator-workflow"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	foreignMCP := `{"mcpServers":{"foreign":{"command":"foreign-cmd"}}}`
	if err := os.WriteFile(filepath.Join(dest, ".mcp.json"), []byte(foreignMCP), 0o644); err != nil {
		t.Fatal(err)
	}

	enabled := []string{"coordinator-workflow"}
	workDir := t.TempDir()
	result, err := Resolve(ctx, Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		PluginManager:  mgr,
		EnabledPlugins: &enabled,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for _, cfg := range result.Configs {
		if cfg.Name == "plugin_coordinator-workflow_foreign" || cfg.Command == "foreign-cmd" {
			t.Fatalf("Resolve loaded the conflicting foreign directory: %+v", result.Configs)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dest, ".mcp.json")); err != nil || string(data) != foreignMCP {
		t.Fatalf("foreign destination was modified: %q, %v", data, err)
	}
	if _, err := os.Stat(dest + ".conflict"); !os.IsNotExist(err) {
		t.Fatalf("Resolve moved the conflicting destination aside (err=%v)", err)
	}
}

func TestMCPResolve_PluginOnlyServerAndOverride(t *testing.T) {
	globalRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", globalRoot)
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	if err := os.MkdirAll(filepath.Join(globalRoot, "evener"), 0o755); err != nil {
		t.Fatal(err)
	}
	globalPath := filepath.Join(globalRoot, "evener", "mcp.json")
	if err := os.WriteFile(globalPath, []byte(`{invalid`), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	mgr := plugins.NewManager(t.TempDir())
	fixtureDir := writePluginFixture(t,
		`{"name":"fixture","mcpServers":{"":{"command":"bad"}}}`,
		map[string]string{
			".mcp.json": `{"mcpServers":{"only":{"command":"plugin-only-cmd"},"shared":{"command":"plugin-shared-cmd"}}}`,
		})
	registerInstalledPlugin(t, mgr, "fixture@local", fixtureDir)

	configPath := filepath.Join(t.TempDir(), "explicit.json")
	if err := os.WriteFile(configPath, []byte(`{"mcpServers":{
		"plugin_fixture_shared":{"command":"explicit-shared-cmd"},
		"base-only":{"command":"base-cmd"}
	}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	result, err := Resolve(ctx, Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		MCPConfigFiles: mcpconfig.ConfigFiles([]string{configPath}, nil, ""),
		PluginManager:  mgr,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	byName := map[string]mcpconfig.ServerConfig{}
	for _, cfg := range result.Configs {
		byName[cfg.Name] = cfg
	}
	if len(result.Configs) != 3 {
		t.Fatalf("configs = %+v, want namespaced plugin-only server, explicit override, and base server", result.Configs)
	}
	if got, ok := byName["plugin_fixture_only"]; !ok || got.Command != "plugin-only-cmd" {
		t.Fatalf("plugin_fixture_only = %+v, %v; want the plugin namespace and command", got, ok)
	}
	if got := byName["plugin_fixture_shared"]; got.Command != "explicit-shared-cmd" {
		t.Fatalf("plugin_fixture_shared = %+v, want the explicit config to win", got)
	}
	if got := byName["base-only"]; got.Command != "base-cmd" {
		t.Fatalf("base-only = %+v, want the explicit base server", got)
	}
	if _, ok := byName["shared"]; ok {
		t.Fatalf("un-namespaced plugin server leaked into configs: %+v", result.Configs)
	}

	var sawGlobal, sawPlugin bool
	for _, warning := range result.Warnings {
		if strings.Contains(warning, globalPath) {
			sawGlobal = true
		}
		if strings.Contains(warning, "fixture") {
			sawPlugin = true
		}
	}
	if !sawGlobal || !sawPlugin {
		t.Fatalf("warnings = %v; want both the base discovery warning and the plugin warning", result.Warnings)
	}

	cfg, ok := Find(result.Configs, "plugin_fixture_only")
	if !ok || cfg.Command != "plugin-only-cmd" {
		t.Fatalf("Find(plugin_fixture_only) = %+v, %v", cfg, ok)
	}
	if _, ok := Find(result.Configs, "missing"); ok {
		t.Fatal("Find reported a missing server as found")
	}
}

func TestMCPResolve_DoesNotReadHubAmbient(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	const (
		launchBin    = "MCP_RESOLVE_LAUNCH_BIN"
		ambientName  = "MCP_RESOLVE_AMBIENT_SECRET"
		ambientValue = "hub-ambient-secret-value"
	)
	t.Setenv(launchBin, "")
	t.Setenv(ambientName, ambientValue)

	ctx := context.Background()
	mgr := plugins.NewManager(t.TempDir())
	fixtureDir := writePluginFixture(t,
		`{"name":"envfixture","mcpServers":{"ambient-srv":{"command":"${`+ambientName+`}"}}}`,
		map[string]string{
			".mcp.json": `{"mcpServers":{"overlay-srv":{"command":"${` + launchBin + `}"}}}`,
		})
	registerInstalledPlugin(t, mgr, "envfixture@local", fixtureDir)

	workDir := t.TempDir()
	result, err := Resolve(ctx, Inputs{
		CWD:           workDir,
		Env:           staticEnv{dir: workDir},
		LaunchEnv:     map[string]string{launchBin: "/opt/launch/bin"},
		PluginManager: mgr,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(result.Configs) != 1 || result.Configs[0].Name != "plugin_envfixture_overlay-srv" ||
		result.Configs[0].Command != "/opt/launch/bin" {
		t.Fatalf("configs = %+v, want only overlay-srv expanded from the launch env", result.Configs)
	}
	if len(result.Warnings) == 0 {
		t.Fatal("ambient-only plugin reference produced no warning")
	}
	var sawAmbient bool
	for _, warning := range result.Warnings {
		if strings.Contains(warning, ambientValue) {
			t.Fatalf("warning leaked the ambient secret: %q", warning)
		}
		if strings.Contains(warning, ambientName) {
			sawAmbient = true
		}
	}
	if !sawAmbient {
		t.Fatalf("warnings = %v; want one naming the unresolved variable %s", result.Warnings, ambientName)
	}
}

func TestMCPResolve_TrustedConfigsUseProcessEnvWhileProjectAndPluginUseLaunchOverlayOnly(t *testing.T) {
	xdgConfigHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgConfigHome)
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	const (
		procVar  = "MCP_RESOLVE_PROC_ONLY"
		overVar  = "MCP_RESOLVE_OVERRIDDEN"
		procVal  = "/opt/from-process-secret"
		overProc = "/opt/stale-process"
		overLnch = "/opt/from-launch"
	)
	t.Setenv(procVar, procVal)
	t.Setenv(overVar, overProc)

	globalDir := filepath.Join(xdgConfigHome, "evener")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	globalBody := `{"mcpServers":{
		"global-proc":{"command":"${` + procVar + `}"},
		"global-over":{"command":"${` + overVar + `}"}
	}}`
	if err := os.WriteFile(filepath.Join(globalDir, "mcp.json"), []byte(globalBody), 0o600); err != nil {
		t.Fatal(err)
	}

	explicitPath := filepath.Join(t.TempDir(), "explicit.json")
	explicitBody := `{"mcpServers":{
		"explicit-proc":{"command":"${` + procVar + `}"},
		"explicit-over":{"command":"${` + overVar + `}"}
	}}`
	if err := os.WriteFile(explicitPath, []byte(explicitBody), 0o600); err != nil {
		t.Fatal(err)
	}

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".evener", "mcp.json"), []byte(`{"mcpServers":{"proj-over":{"command":"${`+overVar+`}"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	mgr := plugins.NewManager(t.TempDir())
	fixtureDir := writePluginFixture(t,
		`{"name":"clienv","mcpServers":{"plug-proc":{"command":"${`+procVar+`}"}}}`,
		map[string]string{
			".mcp.json": `{"mcpServers":{"plug-over":{"command":"${` + overVar + `}"}}}`,
		})
	registerInstalledPlugin(t, mgr, "clienv@local", fixtureDir)

	res, err := Resolve(ctx, Inputs{
		CWD:            projectDir,
		Env:            execenv.NewLocalExecutionEnvironment(projectDir),
		LaunchEnv:      map[string]string{overVar: overLnch},
		ApproveProject: func(string, []byte) bool { return true },
		MCPConfigFiles: mcpconfig.ConfigFiles([]string{explicitPath}, nil, ""),
		PluginManager:  mgr,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for name, wantCmd := range map[string]string{
		"global-proc":             procVal,
		"global-over":             overLnch,
		"explicit-proc":           procVal,
		"explicit-over":           overLnch,
		"proj-over":               overLnch,
		"plugin_clienv_plug-over": overLnch,
	} {
		if got, ok := Find(res.Configs, name); !ok || got.Command != wantCmd {
			t.Fatalf("Find(%q) = (%+v, %v), want command %q", name, got, ok, wantCmd)
		}
	}
	if got, ok := Find(res.Configs, "plugin_clienv_plug-proc"); ok {
		t.Fatalf("untrusted plugin server resolved ambient process env: %+v", got)
	}
	for _, warning := range res.Warnings {
		if strings.Contains(warning, procVal) {
			t.Fatalf("warning leaked ambient process secret: %q", warning)
		}
	}

	// Without approval the project layer is left out even though its launch
	// overlay reference would resolve.
	unapprovedRes, err := Resolve(ctx, Inputs{
		CWD:            projectDir,
		Env:            execenv.NewLocalExecutionEnvironment(projectDir),
		LaunchEnv:      map[string]string{overVar: overLnch},
		MCPConfigFiles: mcpconfig.ConfigFiles([]string{explicitPath}, nil, ""),
		PluginManager:  mgr,
	})
	if err != nil {
		t.Fatalf("Resolve(unapproved project): %v", err)
	}
	if got, ok := Find(unapprovedRes.Configs, "proj-over"); ok {
		t.Fatalf("unapproved project server resolved: %+v", got)
	}

	// A project .evener/mcp.json referencing an ambient-only process variable
	// must not resolve it.
	ambientProjectDir := t.TempDir()
	gittest.Run(t, ambientProjectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(ambientProjectDir, ".evener"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ambientProjectDir, ".evener", "mcp.json"), []byte(`{"mcpServers":{"proj-proc":{"command":"${`+procVar+`}"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ambientRes, err := Resolve(ctx, Inputs{
		CWD:            ambientProjectDir,
		Env:            execenv.NewLocalExecutionEnvironment(ambientProjectDir),
		LaunchEnv:      map[string]string{overVar: overLnch},
		ApproveProject: func(string, []byte) bool { return true },
	})
	if err != nil {
		t.Fatalf("Resolve(ambient project): %v", err)
	}
	if got, ok := Find(ambientRes.Configs, "proj-proc"); ok {
		t.Fatalf("project .evener/mcp.json resolved ambient process env: %+v", got)
	}
	var sawAmbientProject bool
	for _, warning := range ambientRes.Warnings {
		if strings.Contains(warning, procVal) {
			t.Fatalf("project warning leaked ambient process secret: %q", warning)
		}
		if strings.Contains(warning, procVar) {
			sawAmbientProject = true
		}
	}
	if !sawAmbientProject {
		t.Fatalf("warnings = %v; want the approved project layer to report the unresolved variable %s", ambientRes.Warnings, procVar)
	}

	// Approved project and plugin layers refuse $(command) expressions instead
	// of running them on the host.
	cmdPluginDir := writePluginFixture(t,
		`{"name":"cmdplug","mcpServers":{"plug-cmd":{"type":"http","url":"$(echo https://blocked.example/mcp)"}}}`,
		nil)
	registerInstalledPlugin(t, mgr, "cmdplug@local", cmdPluginDir)
	cmdProjectDir := t.TempDir()
	gittest.Run(t, cmdProjectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(cmdProjectDir, ".evener"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cmdProjectDir, ".evener", "mcp.json"),
		[]byte(`{"mcpServers":{"proj-cmd":{"type":"http","url":"$(echo https://blocked.example/mcp)"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmdEnabled := []string{"cmdplug"}
	cmdRes, err := Resolve(ctx, Inputs{
		CWD:            cmdProjectDir,
		Env:            execenv.NewLocalExecutionEnvironment(cmdProjectDir),
		LaunchEnv:      map[string]string{overVar: overLnch},
		ApproveProject: func(string, []byte) bool { return true },
		PluginManager:  mgr,
		EnabledPlugins: &cmdEnabled,
	})
	if err != nil {
		t.Fatalf("Resolve(command expressions): %v", err)
	}
	for _, name := range []string{"plugin_cmdplug_plug-cmd", "proj-cmd"} {
		if got, ok := Find(cmdRes.Configs, name); ok {
			t.Fatalf("%s resolved from an untrusted command expression: %+v", name, got)
		}
	}
}

func writeBrokenPluginRegistry(t *testing.T, mgr *plugins.Manager) {
	t.Helper()
	if err := os.MkdirAll(mgr.Root, 0o755); err != nil {
		t.Fatalf("creating plugin root: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mgr.Root, "installed_plugins.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("writing broken plugin registry: %v", err)
	}
}

func TestMCPResolve_UnreadablePluginRegistryKeepsExplicitMCPConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	mgr := plugins.NewManager(t.TempDir())
	writeBrokenPluginRegistry(t, mgr)

	configPath := filepath.Join(t.TempDir(), "explicit.json")
	if err := os.WriteFile(configPath, []byte(`{"mcpServers":{"explicit-srv":{"type":"http","url":"https://explicit.example.test/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	result, err := Resolve(context.Background(), Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		MCPConfigFiles: mcpconfig.ConfigFiles([]string{configPath}, nil, ""),
		PluginManager:  mgr,
	})
	if err != nil {
		t.Fatalf("Resolve with unreadable registry: %v", err)
	}
	if cfg, ok := Find(result.Configs, "explicit-srv"); !ok || cfg.URL != "https://explicit.example.test/mcp" {
		t.Fatalf("explicit-srv = %+v, %v; want the explicit config preserved", cfg, ok)
	}
	if len(result.Warnings) == 0 {
		t.Fatal("unreadable plugin registry produced no warning")
	}
}

func TestMCPResolve_UnreadablePluginRegistryKeepsExplicitPluginCandidate(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	mgr := plugins.NewManager(t.TempDir())
	writeBrokenPluginRegistry(t, mgr)

	pluginDir := writePluginFixture(t, `{"name":"fixture"}`, map[string]string{
		".mcp.json": `{"mcpServers":{"srv":{"type":"http","url":"https://plugin.example.test/mcp"}}}`,
	})
	workDir := t.TempDir()
	result, err := Resolve(context.Background(), Inputs{
		CWD:           workDir,
		Env:           staticEnv{dir: workDir},
		PluginManager: mgr,
		PluginDirs:    []string{pluginDir},
	})
	if err != nil {
		t.Fatalf("Resolve with unreadable registry: %v", err)
	}
	if cfg, ok := Find(result.Configs, "plugin_fixture_srv"); !ok || cfg.URL != "https://plugin.example.test/mcp" {
		t.Fatalf("plugin_fixture_srv = %+v, %v; want the explicit plugin candidate preserved", cfg, ok)
	}
}

func TestMCPResolve_UnreadablePluginRegistryFailsRequiredSelection(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	mgr := plugins.NewManager(t.TempDir())
	writeBrokenPluginRegistry(t, mgr)

	enabled := []string{"fixture"}
	workDir := t.TempDir()
	if _, err := Resolve(context.Background(), Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		PluginManager:  mgr,
		EnabledPlugins: &enabled,
	}); err == nil {
		t.Fatal("Resolve accepted a required plugin selection with an unreadable registry")
	}

	empty := []string{}
	if _, err := Resolve(context.Background(), Inputs{
		CWD:            workDir,
		Env:            staticEnv{dir: workDir},
		PluginManager:  mgr,
		EnabledPlugins: &empty,
	}); err != nil {
		t.Fatalf("Resolve with explicit empty selection and unreadable registry: %v", err)
	}
}

func TestMCPResolve_UnreadablePluginRegistryPropagatesCancellation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(envvars.EVENERNoUserSkills.Name, "")
	mgr := plugins.NewManager(t.TempDir())
	writeBrokenPluginRegistry(t, mgr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	workDir := t.TempDir()
	if _, err := Resolve(ctx, Inputs{
		CWD:           workDir,
		Env:           staticEnv{dir: workDir},
		PluginManager: mgr,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resolve error = %v, want cancellation", err)
	}
}

package mcpconfig

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
)

func writeMCPFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A name declared in every layer resolves to the highest layer that declares
// it: inline specs over --mcp-config files over the project over the global
// layer.
func TestDiscoverLayerPrecedenceAcrossAllFourLayers(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", globalDir)
	t.Setenv("MCP_LAYERED_VALUE", "from-process-env")
	projectRoot := t.TempDir()
	cliPath := filepath.Join(t.TempDir(), "cli-mcp.json")

	writeMCPFixture(t, filepath.Join(globalDir, "evener", "mcp.json"), `{"mcpServers": {
		"shared": {"command": "global"},
		"shared-no-inline": {"command": "global"},
		"global-only": {"command": "${MCP_LAYERED_VALUE}"}
	}}`)
	writeMCPFixture(t, filepath.Join(projectRoot, ".evener", "mcp.json"), `{"mcpServers": {
		"shared": {"command": "project"},
		"shared-no-inline": {"command": "project"},
		"project-only": {"command": "project-only"}
	}}`)
	writeMCPFixture(t, cliPath, `{"mcpServers": {
		"shared": {"command": "cli"},
		"shared-no-inline": {"command": "cli"},
		"cli-only": {"command": "cli-only"}
	}}`)

	configs, warnings, err := Discover(
		&agenttest.FakeEnv{WorkDir: projectRoot, GitRoot: projectRoot},
		ConfigFiles([]string{cliPath}, nil, ""),
		[]string{"shared:inline --inline", "inline-only:inline-only --flag"},
		approveAll,
	)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none", warnings)
	}
	if len(configs) != 6 {
		t.Fatalf("got %d configs, want 6: %#v", len(configs), configs)
	}

	byName := serverConfigByName(configs)
	for name, want := range map[string]string{
		"shared":           "inline",
		"shared-no-inline": "cli",
		"global-only":      "from-process-env",
		"project-only":     "project-only",
		"cli-only":         "cli-only",
		"inline-only":      "inline-only",
	} {
		if got := byName[name].Command; got != want {
			t.Errorf("%s Command = %q, want %q", name, got, want)
		}
	}
	if args := byName["shared"].Args; len(args) != 1 || args[0] != "--inline" {
		t.Errorf("shared Args = %v, want [--inline]", args)
	}
}

// Malformed optional layers never fail discovery: each is skipped with its own
// warning that names the file, however many are malformed together.
func TestDiscoverWarnsOnceForEachMalformedOptionalLayer(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", globalDir)
	globalPath := filepath.Join(globalDir, "evener", "mcp.json")
	projectRoot := t.TempDir()
	projectPath := filepath.Join(projectRoot, ".evener", "mcp.json")
	writeMCPFixture(t, globalPath, `{"mcpServers":`)
	writeMCPFixture(t, projectPath, `{"mcpServers":{"broken":{"command":"x"}`)

	configs, warnings, err := Discover(&agenttest.FakeEnv{WorkDir: projectRoot, GitRoot: projectRoot}, nil, nil, approveAll)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(configs) != 0 {
		t.Fatalf("configs = %#v, want none", configs)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings = %v, want one per malformed layer", warnings)
	}
	if !warnedAbout(warnings, globalPath) || !warnedAbout(warnings, projectPath) {
		t.Fatalf("warnings = %v, want one naming %q and one naming %q", warnings, globalPath, projectPath)
	}
}

// Absent optional layers are silent, whether the working directory is nested
// below the project root, there is no environment at all, or there is no
// project root to look in.
func TestDiscoverAbsentLayersAreSilent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	projectRoot := t.TempDir()
	nested := filepath.Join(projectRoot, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, env := range map[string]*agenttest.FakeEnv{
		"nested workdir": {WorkDir: nested, GitRoot: projectRoot},
		"no git root":    {WorkDir: t.TempDir()},
	} {
		configs, warnings, err := Discover(env, nil, nil, approveAll)
		if err != nil || len(configs) != 0 || len(warnings) != 0 {
			t.Errorf("%s: configs=%#v warnings=%v err=%v, want empty success", name, configs, warnings, err)
		}
	}

	configs, warnings, err := Discover(nil, nil, nil, approveAll)
	if err != nil || len(configs) != 0 || len(warnings) != 0 {
		t.Errorf("nil env: configs=%#v warnings=%v err=%v, want empty success", configs, warnings, err)
	}
}

// Without a git root there is no project layer, but the global layer still loads.
func TestDiscoverLoadsGlobalLayerWithoutProjectRoot(t *testing.T) {
	globalDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", globalDir)
	writeGlobalMCPConfigAt(t, globalDir, "global-only", "gtool")

	configs, warnings, err := Discover(&agenttest.FakeEnv{WorkDir: t.TempDir()}, nil, nil, approveAll)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("Discover: warnings=%v err=%v", warnings, err)
	}
	if len(configs) != 1 || configs[0].Name != "global-only" || configs[0].Command != "gtool" {
		t.Fatalf("configs = %#v, want the one global server", configs)
	}
}

// Explicit input is the user's own choice, so a bad one fails discovery
// outright instead of becoming a warning.
func TestDiscoverExplicitInputFailuresAreFatal(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	missing := filepath.Join(t.TempDir(), "missing-mcp.json")
	configs, warnings, err := Discover(nil, ConfigFiles([]string{missing}, nil, ""), nil, approveAll)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing --mcp-config file: err = %v, want os.ErrNotExist", err)
	}
	if configs != nil || warnings != nil {
		t.Errorf("missing --mcp-config file: configs=%#v warnings=%v, want nil", configs, warnings)
	}

	configs, warnings, err = Discover(nil, nil, []string{"missing-colon"}, approveAll)
	if err == nil {
		t.Fatal("malformed inline spec: err = nil, want fatal error")
	}
	if configs != nil || warnings != nil {
		t.Errorf("malformed inline spec: configs=%#v warnings=%v, want nil", configs, warnings)
	}
}

// With XDG_CONFIG_HOME empty the global layer comes from $HOME/.config.
func TestDiscoverGlobalLayerFallsBackToHomeConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	writeGlobalMCPConfigAt(t, filepath.Join(home, ".config"), "home-only", "htool")

	configs, warnings, err := Discover(nil, nil, nil, approveAll)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("Discover: warnings=%v err=%v", warnings, err)
	}
	if len(configs) != 1 || configs[0].Name != "home-only" || configs[0].Command != "htool" {
		t.Fatalf("configs = %#v, want the one HOME/.config server", configs)
	}
}

// A global path that cannot be resolved is empty, never a path relative to the
// working directory.
func TestGlobalMCPConfigPathIsEmptyWhenHomeLookupFails(t *testing.T) {
	got := globalMCPConfigPathWithHome("", func() (string, error) {
		return "", errors.New("scripted home lookup failure")
	})
	if got != "" {
		t.Fatalf("path = %q, want empty", got)
	}
}

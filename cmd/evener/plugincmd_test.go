package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/plugins"
)

func TestPluginMarketplaceList_Empty(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "list"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin marketplace list: %v\n%s", err, errb.String())
	}
	if errb.Len() != 0 {
		t.Fatalf("marketplace list on an empty store wrote to stderr: %q", errb.String())
	}
}

func TestPluginUnknownSubcommand(t *testing.T) {
	var out, errb bytes.Buffer
	err := runPlugin([]string{"bogus"}, nil, &out, &errb)
	if err == nil {
		t.Fatal("unknown plugin subcommand should error")
	}
}

func TestParseMarketplaceSourceArg(t *testing.T) {
	cases := map[string]plugins.SourceKind{
		"anthropics/claude-plugins-official": plugins.SourceGitHub,
		"https://gitlab.com/x/y.git":         plugins.SourceURL,
		"/some/local/path":                   plugins.SourceDirectory,
	}
	for arg, wantKind := range cases {
		src, err := parseMarketplaceSourceArg(arg)
		if err != nil || src.Kind != wantKind {
			t.Errorf("parseMarketplaceSourceArg(%q) = %+v, %v; want kind %s", arg, src, err, wantKind)
		}
	}
}

func TestPluginMarketplaceAdd_RequiresConfirmation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	err := runPlugin([]string{"marketplace", "add", "https://example.com/repo.git"}, nil, &out, &errb)
	if err == nil {
		t.Fatal("add without --yes should require confirmation")
	}
	mk, listErr := plugins.NewManager("").ListMarketplaces(context.Background())
	if listErr != nil {
		t.Fatalf("ListMarketplaces: %v", listErr)
	}
	for name, ref := range mk {
		if ref.Source.URL == "https://example.com/repo.git" {
			t.Fatalf("an unconfirmed add registered marketplace %q", name)
		}
	}
}

// writeCLIMarketplace writes a directory marketplace with the given catalog
// name and no plugins.
func writeCLIMarketplace(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	metaDir := filepath.Join(dir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"` + name + `","owner":{"name":"o"},"plugins":[]}`
	if err := os.WriteFile(filepath.Join(metaDir, "marketplace.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// `evener plugin marketplace add` shares AddMarketplace's contract, so a
// second add of an already-registered catalog name must fail rather than
// re-point the existing key at a different directory (#1047).
func TestPluginMarketplaceAdd_RefusesATakenName(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")
	swapPluginManager(t, m)
	ctx := context.Background()
	first := writeCLIMarketplace(t, "acme")
	if _, err := m.AddMarketplace(ctx, "", plugins.Source{Kind: plugins.SourceDirectory, Path: first}); err != nil {
		t.Fatalf("seed AddMarketplace: %v", err)
	}

	second := writeCLIMarketplace(t, "acme")
	var out, errb bytes.Buffer
	err := runPlugin([]string{"marketplace", "add", "--yes", second}, nil, &out, &errb)
	if !errors.Is(err, plugins.ErrMarketplaceExists) {
		t.Fatalf("marketplace add of a taken name = %v, want ErrMarketplaceExists", err)
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ref := list["acme"]; ref.InstallLocation != first {
		t.Fatalf("listing after refused add = %+v, want the first directory %q", ref, first)
	}
}

// --replace is the explicit re-source request: a CLI user can still point an
// already-registered marketplace at a new source, while a plain add refuses.
func TestPluginMarketplaceAdd_ReplaceResourcesATakenName(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")
	swapPluginManager(t, m)
	ctx := context.Background()
	first := writeCLIMarketplace(t, "acme")
	if _, err := m.AddMarketplace(ctx, "", plugins.Source{Kind: plugins.SourceDirectory, Path: first}); err != nil {
		t.Fatalf("seed AddMarketplace: %v", err)
	}

	second := writeCLIMarketplace(t, "acme")
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "add", "--replace", "--yes", second}, nil, &out, &errb); err != nil {
		t.Fatalf("marketplace add --replace: %v\n%s", err, errb.String())
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ref := list["acme"]; ref.InstallLocation != second {
		t.Fatalf("listing after --replace = %+v, want the second directory %q", ref, second)
	}
}

// marketplaceAddCapture records the source the add command hands the manager.
// The embedded interface supplies the methods this path never calls.
type marketplaceAddCapture struct {
	pluginManager
	src   plugins.Source
	calls int
}

func (m *marketplaceAddCapture) SeedDefaultMarketplaces(context.Context) (bool, error) {
	return false, nil
}

func (m *marketplaceAddCapture) AddMarketplace(_ context.Context, _ string, src plugins.Source) (plugins.MarketplaceRef, error) {
	m.calls++
	m.src = src
	return plugins.MarketplaceRef{InstallLocation: "/tmp/marketplace"}, nil
}

func captureAdd(t *testing.T) *marketplaceAddCapture {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &marketplaceAddCapture{}
	swapPluginManager(t, m)
	return m
}

func TestPluginMarketplaceAdd_RefFlag(t *testing.T) {
	cases := []struct {
		name string
		arg  string
		want plugins.Source
	}{
		{
			name: "github shorthand",
			arg:  "acme/plugins",
			want: plugins.Source{Kind: plugins.SourceGitHub, Repo: "acme/plugins", Ref: "release/next"},
		},
		{
			name: "git url",
			arg:  "https://example.com/plugins.git",
			want: plugins.Source{Kind: plugins.SourceURL, URL: "https://example.com/plugins.git", Ref: "release/next"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := captureAdd(t)

			var out, errb bytes.Buffer
			if err := runPlugin([]string{"marketplace", "add", "--ref", "release/next", "--yes", tc.arg}, nil, &out, &errb); err != nil {
				t.Fatalf("marketplace add --ref: %v\n%s", err, errb.String())
			}
			if m.calls != 1 {
				t.Fatalf("AddMarketplace called %d times, want 1", m.calls)
			}
			if m.src != tc.want {
				t.Errorf("AddMarketplace source = %+v, want %+v", m.src, tc.want)
			}
		})
	}
}

func TestPluginMarketplaceAdd_RefFlagRejectsDirectorySource(t *testing.T) {
	m := captureAdd(t)

	var out, errb bytes.Buffer
	err := runPlugin([]string{"marketplace", "add", "--ref", "main", "--yes", t.TempDir()}, nil, &out, &errb)
	if err == nil {
		t.Fatal("marketplace add --ref with a local directory should fail")
	}
	if m.calls != 0 {
		t.Fatalf("AddMarketplace called %d times for a rejected directory source, want 0", m.calls)
	}
}

func TestPluginMarketplaceAdd_RefAfterSourceIsRejected(t *testing.T) {
	m := captureAdd(t)

	var out, errb bytes.Buffer
	err := runPlugin([]string{"marketplace", "add", "--yes", "acme/plugins", "--ref", "main"}, nil, &out, &errb)
	if err == nil {
		t.Fatal("a --ref after the source should be rejected rather than silently ignored")
	}
	if m.calls != 0 {
		t.Fatalf("AddMarketplace called %d times with a trailing --ref, want 0", m.calls)
	}
}

func TestPluginMarketplaceAdd_RefFlagRejectsAQualifiedRef(t *testing.T) {
	m := captureAdd(t)

	var out, errb bytes.Buffer
	err := runPlugin([]string{"marketplace", "add", "--ref", "refs/heads/main", "--yes", "acme/plugins"}, nil, &out, &errb)
	if err == nil {
		t.Fatal("marketplace add --ref with a fully qualified ref should fail")
	}
	if m.calls != 0 {
		t.Fatalf("AddMarketplace called %d times for a rejected qualified ref, want 0", m.calls)
	}
}

func TestSourceDescription_ShowsThePin(t *testing.T) {
	cases := []struct {
		name string
		src  plugins.Source
		want string
	}{
		{
			name: "github ref",
			src:  plugins.Source{Kind: plugins.SourceGitHub, Repo: "acme/plugins", Ref: "release/next"},
			want: "github: acme/plugins@release/next",
		},
		{
			name: "url sha",
			src:  plugins.Source{Kind: plugins.SourceURL, URL: "https://example.com/plugins.git", Sha: "abc1234"},
			want: "url: https://example.com/plugins.git@abc1234",
		},
		{
			name: "git-subdir ref",
			src:  plugins.Source{Kind: plugins.SourceGitSubdir, URL: "https://example.com/plugins.git", Path: "sub", Ref: "v2"},
			want: "git-subdir: https://example.com/plugins.git/sub@v2",
		},
		{
			name: "unknown kind names the kind",
			src:  plugins.Source{Kind: plugins.SourceKind("odd")},
			want: "unknown: odd",
		},
		{
			name: "directory has no pin",
			src:  plugins.Source{Kind: plugins.SourceDirectory, Path: "/srv/plugins"},
			want: "directory: /srv/plugins",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sourceDescription(tc.src); got != tc.want {
				t.Errorf("sourceDescription(%+v) = %q, want %q", tc.src, got, tc.want)
			}
		})
	}
}

func TestPluginMarketplaceRemove(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")

	// Create a valid marketplace directory with manifest
	tmpDir := t.TempDir()
	pluginDir := filepath.Join(tmpDir, ".claude-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := plugins.Catalog{Name: "test-marketplace"}
	data, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(pluginDir, "marketplace.json"), data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Add a marketplace first
	ctx := context.Background()
	_, err := m.AddMarketplace(ctx, "test-marketplace", plugins.Source{Kind: plugins.SourceDirectory, Path: tmpDir})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}

	// Remove it via CLI
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "remove", "test-marketplace"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin marketplace remove: %v\n%s", err, errb.String())
	}

	// Verify it's gone
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	if _, ok := mk["test-marketplace"]; ok {
		t.Fatal("marketplace should be removed")
	}
}

// TestPluginMarketplaceRemove_CloneRemovalFailureReportsRemovedWithLitter
// verifies the CLI's applied-with-litter outcome: RemoveMarketplace's
// unregister save has already landed
// (plugins.ErrMarketplaceUnregisteredCloneRemains) by the time its
// clone-removal cleanup fails, so the CLI must describe the removed registry
// entry and remaining clone files while still exiting non-zero.
func TestPluginMarketplaceRemove_CloneRemovalFailureReportsRemovedWithLitter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on a Unix directory permission to force a real removal failure")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permission this test relies on")
	}
	root := t.TempDir()
	mgr := plugins.NewManager(root)
	swapPluginManager(t, mgr)

	clone := filepath.Join(root, "marketplaces", "acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "marker"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Write permission on the clone directory itself is what lets RemoveAll
	// unlink the file inside it; without it, the removal fails partway and
	// the clone is left as litter.
	if err := os.Chmod(clone, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(clone, 0o755) })
	body, err := json.Marshal(map[string]any{"acme": map[string]any{
		"source":          map[string]any{"source": "url", "url": "https://example.invalid/acme.git"},
		"installLocation": clone,
		"lastUpdated":     "2031-04-01T00:00:00Z",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "known_marketplaces.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	err = runPlugin([]string{"marketplace", "remove", "acme"}, nil, &out, &errb)
	if err == nil {
		t.Fatal("runPlugin marketplace remove = nil, want an error reporting the leftover clone")
	}
	if !errors.Is(err, plugins.ErrMarketplaceUnregisteredCloneRemains) {
		t.Fatalf("err = %v, want errors.Is(err, plugins.ErrMarketplaceUnregisteredCloneRemains)", err)
	}
	if strings.Contains(err.Error(), clone) {
		t.Fatalf("err = %v, want no absolute path in the CLI-facing error", err)
	}

	// The warning/error result is only half the outcome's account: the
	// applied-with-litter marker also promises the clone itself still sits on
	// disk, so the registry removal must leave the directory behind as litter.
	info, statErr := os.Stat(clone)
	if statErr != nil {
		t.Fatalf("stat clone: %v, want the clone still on disk as litter", statErr)
	}
	if !info.IsDir() {
		t.Fatalf("clone mode = %v, want a directory left behind as litter", info.Mode())
	}

	mk, listErr := mgr.ListMarketplaces(context.Background())
	if listErr != nil {
		t.Fatalf("ListMarketplaces: %v", listErr)
	}
	if _, ok := mk["acme"]; ok {
		t.Fatal("marketplace still registered despite the reported removal")
	}
}

// TestPluginMarketplaceBrowse_ListsPluginsAndNotesSkipped covers the missing
// CLI capability the user explicitly asked for ("explore plugins in
// marketplaces"): web and TUI already have Browse, the CLI didn't. It also
// proves the browse output surfaces the Fix 1 skip-and-warn behavior (a
// npm-source plugin dropped from the catalog) rather than hiding it.
func TestPluginMarketplaceBrowse_ListsPluginsAndNotesSkipped(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")

	tmpDir := t.TempDir()
	metaDir := filepath.Join(tmpDir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mj := `{"name":"browse-mkt","owner":{"name":"o"},"plugins":[` +
		`{"name":"widget","description":"a fine widget","source":"./plugins/widget"},` +
		`{"name":"bad-npm","description":"unsupported","source":{"source":"npm","package":"x"}}` +
		`]}`
	if err := os.WriteFile(filepath.Join(metaDir, "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx := context.Background()
	if _, err := m.AddMarketplace(ctx, "browse-mkt", plugins.Source{Kind: plugins.SourceDirectory, Path: tmpDir}); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}

	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "browse", "browse-mkt"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin marketplace browse: %v\n%s", err, errb.String())
	}
	output := out.String()
	if !strings.Contains(output, "widget") || !strings.Contains(output, "a fine widget") {
		t.Errorf("browse output missing plugin info: %q", output)
	}
	if !strings.Contains(output, "bad-npm") {
		t.Errorf("browse output should note the skipped unsupported-source plugin, got: %q", output)
	}
}

func TestPluginMarketplaceBrowse_JSON(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")

	tmpDir := t.TempDir()
	metaDir := filepath.Join(tmpDir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mj := `{"name":"browse-json","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`
	if err := os.WriteFile(filepath.Join(metaDir, "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx := context.Background()
	if _, err := m.AddMarketplace(ctx, "browse-json", plugins.Source{Kind: plugins.SourceDirectory, Path: tmpDir}); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}

	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "browse", "--json", "browse-json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin marketplace browse --json: %v\n%s", err, errb.String())
	}
	var cat plugins.Catalog
	if err := json.Unmarshal(out.Bytes(), &cat); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].Name != "widget" {
		t.Fatalf("catalog = %+v, want one plugin named widget", cat)
	}
}

func TestPluginMarketplaceBrowse_RequiresName(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "browse"}, nil, &out, &errb); err == nil {
		t.Fatal("browse without a marketplace name should error")
	}
}

func TestPluginMarketplaceList_WithJSON(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")

	// Create a valid marketplace directory with manifest
	tmpDir := t.TempDir()
	pluginDir := filepath.Join(tmpDir, ".claude-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	manifest := plugins.Catalog{Name: "test-mp"}
	data, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(pluginDir, "marketplace.json"), data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Add a test marketplace
	ctx := context.Background()
	_, err := m.AddMarketplace(ctx, "test-mp", plugins.Source{Kind: plugins.SourceDirectory, Path: tmpDir})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}

	// List as JSON
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"marketplace", "list", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin marketplace list --json: %v\n%s", err, errb.String())
	}

	output := out.String()
	if !strings.Contains(output, "test-mp") {
		t.Errorf("JSON output should contain marketplace name, got: %q", output)
	}
	if !strings.Contains(output, "{") {
		t.Errorf("JSON output should be valid JSON, got: %q", output)
	}
}

func TestPluginHelp(t *testing.T) {
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"help"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin help: %v", err)
	}
	requireOnlyStderr(t, &out, &errb)
}

// TestPluginList_JSONEmpty pins the exact `[]` encoding for an empty store,
// mirroring TestPluginGc_JSON: Manager.List() returning a nil slice would
// json.Encode as `null`, which is a worse API for scripts to consume than an
// empty array (null needs a nil check before ranging in most languages; `[]`
// does not).
func TestPluginList_JSONEmpty(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"list", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("plugin list --json: %v\n%s", err, errb.String())
	}
	if got := strings.TrimSpace(out.String()); got != "[]" {
		t.Fatalf("plugin list --json with nothing installed = %q, want []", got)
	}
}

type task3EffectiveListManager struct {
	pluginManager
	resolver *plugins.Manager
}

func (m *task3EffectiveListManager) SeedDefaultMarketplaces(context.Context) (bool, error) {
	return false, nil
}

func (m *task3EffectiveListManager) ResolveForLaunch(ctx context.Context, dirs []string, selected *[]string) (plugins.LaunchPluginResolution, error) {
	return m.resolver.ResolveForLaunch(ctx, dirs, selected)
}

func writeTask3Plugin(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"` + name + `","version":"1.0.0","description":"` + name + ` description"}`
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPluginListEffective_ResolverOutputAndDisabledExclusion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	registryRoot := t.TempDir()
	registry := plugins.NewManager(registryRoot)
	marketplaceDir := t.TempDir()
	writeTask3Plugin(t, filepath.Join(marketplaceDir, "plugins", "enabled-plugin"), "enabled-plugin")
	writeTask3Plugin(t, filepath.Join(marketplaceDir, "plugins", "disabled-plugin"), "disabled-plugin")
	marketplace := `{"name":"task3-market","owner":{"name":"test"},"plugins":[` +
		`{"name":"enabled-plugin","source":"./plugins/enabled-plugin"},` +
		`{"name":"disabled-plugin","source":"./plugins/disabled-plugin"}]}`
	if err := os.MkdirAll(filepath.Join(marketplaceDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marketplaceDir, ".claude-plugin", "marketplace.json"), []byte(marketplace), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.AddMarketplace(context.Background(), "task3-market", plugins.Source{Kind: plugins.SourceDirectory, Path: marketplaceDir}); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if _, err := registry.Install(context.Background(), "enabled-plugin", "task3-market"); err != nil {
		t.Fatalf("Install enabled: %v", err)
	}
	if _, err := registry.Install(context.Background(), "disabled-plugin", "task3-market"); err != nil {
		t.Fatalf("Install disabled: %v", err)
	}
	if err := registry.SetEnabled(context.Background(), "disabled-plugin", "task3-market", false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	explicitDir := t.TempDir()
	writeTask3Plugin(t, explicitDir, "explicit-plugin")

	manager := &task3EffectiveListManager{pluginManager: registry, resolver: registry}
	swapPluginManager(t, manager)
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"list", "--effective", "--json", "--plugin-dir", explicitDir}, nil, &out, &errb); err != nil {
		t.Fatalf("effective list: %v\nstderr: %s", err, errb.String())
	}
	var effective effectivePluginListJSON
	if err := json.Unmarshal(out.Bytes(), &effective); err != nil {
		t.Fatalf("effective JSON: %v\n%s", err, out.String())
	}
	if len(effective.Plugins) != 2 {
		t.Fatalf("effective plugins = %+v, want explicit and enabled registry candidates", effective.Plugins)
	}
	var explicit, installed *effectivePluginJSON
	for i := range effective.Plugins {
		candidate := &effective.Plugins[i]
		switch candidate.Name {
		case "explicit-plugin":
			explicit = candidate
		case "enabled-plugin":
			installed = candidate
		case "disabled-plugin":
			t.Fatal("disabled registry plugin appeared in effective listing")
		}
	}
	if explicit == nil || explicit.Source != plugins.LaunchPluginSourceDirectory || explicit.Path != explicitDir {
		t.Fatalf("explicit candidate = %+v", explicit)
	}
	if installed == nil || installed.Source != plugins.LaunchPluginSourceInstalled || installed.Marketplace != "task3-market" || installed.Path == "" {
		t.Fatalf("installed candidate = %+v", installed)
	}
	if !strings.Contains(out.String(), `"skillCount"`) || !strings.Contains(out.String(), `"mcpCount"`) {
		t.Fatalf("effective JSON omitted count fields: %s", out.String())
	}

	out.Reset()
	errout := bytes.Buffer{}
	if err := runPlugin([]string{"list", "--json"}, nil, &out, &errout); err != nil {
		t.Fatalf("ordinary list: %v\nstderr: %s", err, errout.String())
	}
	var ordinary []plugins.ListItem
	if err := json.Unmarshal(out.Bytes(), &ordinary); err != nil {
		t.Fatalf("ordinary list JSON: %v\n%s", err, out.String())
	}
	if len(ordinary) != 2 || strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Fatalf("ordinary list = %s, decoded %+v", out.String(), ordinary)
	}
}

func TestSplitPluginRef(t *testing.T) {
	p, m, err := splitPluginRef("widget@acme")
	if err != nil || p != "widget" || m != "acme" {
		t.Fatalf("splitPluginRef = %q,%q,%v", p, m, err)
	}
	if _, _, err := splitPluginRef("noatsign"); err == nil {
		t.Fatal("expected error for missing @")
	}
}

// installDirectoryPluginForTest registers a directory-source marketplace with
// one plugin (a relative "./plugins/<name>" source) and installs it, giving
// tests a real registry entry to act on (auto-upgrade toggling, check-now)
// without depending on git.
func installDirectoryPluginForTest(t *testing.T, name, marketplace string) {
	t.Helper()
	mktDir := t.TempDir()
	metaDir := filepath.Join(mktDir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mj := `{"name":"` + marketplace + `","owner":{"name":"o"},"plugins":[{"name":"` + name + `","source":"./plugins/` + name + `"}]}`
	if err := os.WriteFile(filepath.Join(metaDir, "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	pluginMetaDir := filepath.Join(mktDir, "plugins", name, ".claude-plugin")
	if err := os.MkdirAll(pluginMetaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginMetaDir, "plugin.json"), []byte(`{"name":"`+name+`","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	m := plugins.NewManager("")
	ctx := context.Background()
	if _, err := m.AddMarketplace(ctx, marketplace, plugins.Source{Kind: plugins.SourceDirectory, Path: mktDir}); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if _, err := m.Install(ctx, name, marketplace); err != nil {
		t.Fatalf("Install: %v", err)
	}
}

func listPluginsJSON(t *testing.T) []plugins.ListItem {
	t.Helper()
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"list", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin list --json: %v\n%s", err, errb.String())
	}
	var items []plugins.ListItem
	if err := json.Unmarshal(out.Bytes(), &items); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	return items
}

// TestPluginAutoUpgrade_RoundTripsInList covers the missing CLI capability
// the user explicitly asked for ("auto-upgrade plugins"): web's
// setAutoUpgrade and the TUI's 'a' key could already toggle it, the CLI
// could only display the flag in `list`'s AUTO-UPGRADE column, not set it.
func TestPluginAutoUpgrade_RoundTripsInList(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	installDirectoryPluginForTest(t, "widget", "local")

	var out, errb bytes.Buffer
	if err := runPlugin([]string{"auto-upgrade", "widget@local"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin auto-upgrade: %v\n%s", err, errb.String())
	}
	items := listPluginsJSON(t)
	if len(items) != 1 || !items[0].AutoUpgrade {
		t.Fatalf("list --json = %+v, want AutoUpgrade=true after enabling", items)
	}

	out.Reset()
	errb.Reset()
	if err := runPlugin([]string{"auto-upgrade", "--off", "widget@local"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin auto-upgrade --off: %v\n%s", err, errb.String())
	}
	items = listPluginsJSON(t)
	if len(items) != 1 || items[0].AutoUpgrade {
		t.Fatalf("list --json = %+v, want AutoUpgrade=false after --off", items)
	}
}

func TestPluginAutoUpgrade_RequiresRef(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"auto-upgrade"}, nil, &out, &errb); err == nil {
		t.Fatal("auto-upgrade without a plugin ref should error")
	}
}

// TestPluginCheckNow_FreshStoreReportsNothing covers the missing "manual
// check now" surface (design spec §9.1): the hub daemon and its
// evener/plugin/checkNow RPC exist, but nothing reachable from the CLI
// triggered it.
func TestPluginCheckNow_FreshStoreReportsNothing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"check-now"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin check-now: %v\n%s", err, errb.String())
	}
	if strings.Contains(out.String(), "@") || errb.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q; want no plugin@marketplace upgraded and no warning", out.String(), errb.String())
	}
}

func TestPluginCheckNow_JSON(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"check-now", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin check-now --json: %v\n%s", err, errb.String())
	}
	var resp struct {
		Updated []string `json:"updated"`
		Error   string   `json:"error,omitempty"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if len(resp.Updated) != 0 || resp.Error != "" {
		t.Fatalf("resp = %+v, want empty on a fresh store", resp)
	}
}

// TestPluginCheckNow_SkipsDirectorySourcePlugin proves check-now actually
// wires up Manager.UpdateAutoUpgrade rather than being a no-op stub: an
// auto-upgrade-enabled but directory-sourced plugin is inherently current (no
// sha to move), so the pass must run without error and report zero upgrades.
func TestPluginCheckNow_SkipsDirectorySourcePlugin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	installDirectoryPluginForTest(t, "widget", "local")
	m := plugins.NewManager("")
	if err := m.SetAutoUpgrade(context.Background(), "widget", "local", true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}

	var out, errb bytes.Buffer
	if err := runPlugin([]string{"check-now", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin check-now: %v\n%s", err, errb.String())
	}
	var resp checkNowResult
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if len(resp.Updated) != 0 || resp.Error != "" {
		t.Fatalf("resp = %+v, want a directory-source plugin to report no upgrades", resp)
	}
}

func TestPluginInstall_RequiresConfirmation(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	err := runPlugin([]string{"install", "widget@acme"}, nil, &out, &errb)
	if err == nil {
		t.Fatal("install without --yes should require confirmation")
	}
}

// installCapture records whether the install command reached the manager's
// Install; the embedded interface supplies the methods this path never calls.
type installCapture struct {
	pluginManager
	calls int
}

func (m *installCapture) SeedDefaultMarketplaces(context.Context) (bool, error) {
	return false, nil
}

func (m *installCapture) Install(context.Context, string, string) (plugins.InstallEntry, error) {
	m.calls++
	return plugins.InstallEntry{Version: "1", InstallPath: "/tmp/plugin"}, nil
}

// TestPluginInstall_YesAfterSpecIsRejected pins the contract issue #5473 hit:
// the flag parser stops at the first positional, so a --yes placed after the
// <plugin>@<marketplace> spec is never read as a flag. The command used to
// swallow it silently and then demand the confirmation the user had just
// supplied on the same line. A trailing argument is now rejected with the
// accepted form — the same contract marketplace add keeps
// (TestPluginMarketplaceAdd_RefAfterSourceIsRejected) — and the --yes-first
// form still satisfies the confirmation and reaches Install.
func TestPluginInstall_YesAfterSpecIsRejected(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := &installCapture{}
	swapPluginManager(t, m)

	var out, errb bytes.Buffer
	err := runPlugin([]string{"install", "widget@acme", "--yes"}, nil, &out, &errb)
	if !errors.Is(err, errUnexpectedArguments) {
		t.Fatalf("install <spec> --yes: err = %v\nstderr: %s", err, errb.String())
	}
	if m.calls != 0 {
		t.Fatalf("Install called %d times with a trailing --yes, want 0", m.calls)
	}

	if err := runPlugin([]string{"install", "--yes", "widget@acme"}, nil, &out, &errb); err != nil {
		t.Fatalf("install --yes <spec>: %v\nstderr: %s", err, errb.String())
	}
	if m.calls != 1 {
		t.Fatalf("Install called %d times for the --yes-first form, want 1", m.calls)
	}
}

// swapPluginManager installs m as the command package's plugin manager for
// the test's lifetime, restoring the previous one on cleanup.
func swapPluginManager(t *testing.T, m pluginManager) {
	t.Helper()
	oldManager := newPluginManager
	newPluginManager = func() pluginManager { return m }
	t.Cleanup(func() { newPluginManager = oldManager })
}

// pluginCallCapture counts every manager method the plugin commands can
// reach, so a rejection test can assert the command never touched the store;
// the embedded interface supplies the methods the tested paths never call.
type pluginCallCapture struct {
	pluginManager
	calls int
}

func (m *pluginCallCapture) SeedDefaultMarketplaces(context.Context) (bool, error) {
	return false, nil
}

func (m *pluginCallCapture) Install(context.Context, string, string) (plugins.InstallEntry, error) {
	m.calls++
	return plugins.InstallEntry{}, nil
}

func (m *pluginCallCapture) Remove(context.Context, string, string) error {
	m.calls++
	return nil
}

func (m *pluginCallCapture) SetEnabled(context.Context, string, string, bool) error {
	m.calls++
	return nil
}

func (m *pluginCallCapture) UpdateAll(context.Context) ([]plugins.InstallEntry, error) {
	m.calls++
	return nil, nil
}

func (m *pluginCallCapture) Upgrade(context.Context, string, string) (plugins.InstallEntry, error) {
	m.calls++
	return plugins.InstallEntry{}, nil
}

func (m *pluginCallCapture) SetAutoUpgrade(context.Context, string, string, bool) error {
	m.calls++
	return nil
}

func (m *pluginCallCapture) Gc(context.Context) ([]string, error) {
	m.calls++
	return nil, nil
}

func (m *pluginCallCapture) RemoveMarketplace(context.Context, string) error {
	m.calls++
	return nil
}

func (m *pluginCallCapture) RefreshMarketplace(context.Context, string) error {
	m.calls++
	return nil
}

func (m *pluginCallCapture) Browse(context.Context, string) (plugins.Catalog, error) {
	m.calls++
	return plugins.Catalog{}, nil
}

func (m *pluginCallCapture) UpdateAutoUpgrade(context.Context) ([]plugins.UpgradedPlugin, error) {
	m.calls++
	return nil, nil
}

// TestPluginCommandsRejectTrailingArguments pins the arity contract issue
// #5479 found: Go's flag package stops parsing at the first positional, and
// a command that guards only against a missing argument silently drops
// whatever follows it and reports success — `plugin remove <spec> stray`
// removed the plugin and ignored `stray`. Every command that takes one
// positional (or none, for gc and --all) must reject the surplus loudly and
// never reach the manager.
func TestPluginCommandsRejectTrailingArguments(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "remove", args: []string{"remove", "widget@acme", "stray"}},
		{name: "enable", args: []string{"enable", "widget@acme", "stray"}},
		{name: "disable", args: []string{"disable", "widget@acme", "stray"}},
		{name: "upgrade", args: []string{"upgrade", "widget@acme", "stray"}},
		{name: "upgrade --all", args: []string{"upgrade", "--all", "stray"}},
		{name: "auto-upgrade", args: []string{"auto-upgrade", "widget@acme", "stray"}},
		{name: "gc", args: []string{"gc", "stray"}},
		{name: "marketplace remove", args: []string{"marketplace", "remove", "acme", "stray"}},
		{name: "marketplace refresh", args: []string{"marketplace", "refresh", "acme", "stray"}},
		{name: "marketplace browse", args: []string{"marketplace", "browse", "acme", "stray"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			m := &pluginCallCapture{}
			swapPluginManager(t, m)

			var out, errb bytes.Buffer
			err := runPlugin(tc.args, nil, &out, &errb)
			if !errors.Is(err, errUnexpectedArguments) {
				t.Fatalf("runPlugin(%v) err = %v\nstderr: %s", tc.args, err, errb.String())
			}
			if m.calls != 0 {
				t.Fatalf("a manager method was called %d times despite the trailing argument, want 0", m.calls)
			}
		})
	}
}

// TestPluginCommandsOptionsFirstFormsWork pins the other half of the arity
// contract: the options-first forms the rejection errors teach are exactly
// the ones the parser accepts, so a user following the error's advice
// succeeds on the next try.
func TestPluginCommandsOptionsFirstFormsWork(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "auto-upgrade --off", args: []string{"auto-upgrade", "--off", "widget@acme"}},
		{name: "marketplace browse --json", args: []string{"marketplace", "browse", "--json", "acme"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			m := &pluginCallCapture{}
			swapPluginManager(t, m)

			var out, errb bytes.Buffer
			if err := runPlugin(tc.args, nil, &out, &errb); err != nil {
				t.Fatalf("runPlugin(%v): %v\nstderr: %s", tc.args, err, errb.String())
			}
			if m.calls != 1 {
				t.Fatalf("a manager method was called %d times for the options-first form, want 1", m.calls)
			}
		})
	}
}

func TestPluginDoctor_JSON(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"doctor", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin doctor --json: %v\n%s", err, errb.String())
	}
	var findings []plugins.DoctorFinding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if len(findings) == 0 {
		t.Fatal("expected at least the environment findings on a fresh store")
	}
}

func TestPluginDoctor_Human(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"doctor"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin doctor: %v\n%s", err, errb.String())
	}
	if !strings.Contains(out.String(), "OK") {
		t.Errorf("doctor human output should show the OK/WARN/FAIL summary:\n%s", out.String())
	}
}

// TestPluginDoctor_DoesNotSeedMarketplaces guards against Doctor being a
// diagnostic-that-mutates: `evener plugin doctor` must never seed the default
// marketplaces (or otherwise write to the store), unlike every other plugin
// verb. Reproduces the Important finding where runPlugin unconditionally
// seeded before dispatching, so "doctor" wrote known_marketplaces.json + a
// .lock file on a fresh store.
func TestPluginDoctor_DoesNotSeedMarketplaces(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	var out, errb bytes.Buffer
	if err := runPlugin([]string{"doctor"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin doctor: %v\n%s", err, errb.String())
	}

	root := plugins.NewManager("").Root
	if _, err := os.Stat(filepath.Join(root, "known_marketplaces.json")); !os.IsNotExist(err) {
		t.Errorf("doctor should not write known_marketplaces.json (stat err = %v)", err)
	}
}

func TestPluginGc_NothingToRemove(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"gc"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin gc: %v\n%s", err, errb.String())
	}
	if strings.Count(out.String(), "\n") != 1 || errb.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q; want a one-line report listing no removed directories", out.String(), errb.String())
	}
}

// TestPluginGc_JSON pins the exact `[]` encoding for "nothing to remove":
// Gc() returning a nil slice would json.Encode as `null`, which is a worse
// API for scripts to consume than an empty array (null needs a nil check
// before ranging in most languages; `[]` does not).
func TestPluginGc_JSON(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"gc", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("runPlugin gc --json: %v\n%s", err, errb.String())
	}
	if got := strings.TrimSpace(out.String()); got != "[]" {
		t.Fatalf("gc --json with nothing to remove = %q, want []", got)
	}
}

func TestPluginGc_JSONPreservesPublishedRevisionAndRemovesClone(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	m := plugins.NewManager("")
	revision := filepath.Join(m.Root, "cache", "acme", "widget", "historical")
	clone := filepath.Join(m.Root, "marketplaces", "leftover")
	for _, dir := range []string{revision, clone} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("selected companion")
	companion := filepath.Join(revision, "companion.bin")
	if err := os.WriteFile(companion, data, 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if err := runPlugin([]string{"gc", "--json"}, nil, &out, &errb); err != nil {
		t.Fatalf("plugin gc --json: %v", err)
	}
	var removed []string
	if err := json.Unmarshal(out.Bytes(), &removed); err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != clone {
		t.Fatalf("removed = %v, want clone %s only", removed, clone)
	}
	if got, err := os.ReadFile(companion); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("published companion after CLI GC = %q, %v", got, err)
	}
	if _, err := os.Stat(clone); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clone remains after CLI GC: %v", err)
	}
}

// Nothing may create the user config root before the legacy-data guard has
// looked at it, and every plugin verb works under that root: first-run seeding
// writes known_marketplaces.json into it, and the registry and store paths
// hang off it. A guard that runs second reads its own target as already
// migrated and leaves a user's <config>/serf — configuration and credentials —
// stranded. Saying how the command works reaches none of that, so usage
// answers without the guard and without a root.
func TestPluginCommandChecksForLegacyDataBeforeTouchingTheStore(t *testing.T) {
	tests := []struct {
		name string
		args []string
		// wantErr is nil for the answers that never reach the store.
		wantErr error
	}{
		{name: "list reaches the store", args: []string{"list"}, wantErr: cmdutil.ErrLegacySerfData},
		{name: "--help does not", args: []string{"--help"}},
		{name: "no arguments does not", args: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			config := filepath.Join(home, ".config")
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", config)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			if err := os.MkdirAll(filepath.Join(config, "serf"), 0o700); err != nil {
				t.Fatal(err)
			}

			var stdout, stderr bytes.Buffer
			err := runPlugin(test.args, nil, &stdout, &stderr)
			switch {
			case test.wantErr != nil:
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("plugin %v error = %v, want %v", test.args, err, test.wantErr)
				}
			case err != nil:
				t.Fatalf("plugin %v error = %v, want the usage text", test.args, err)
			case stderr.Len() == 0 || stdout.Len() != 0:
				t.Fatalf("plugin %v stdout = %q, stderr = %q; want the usage text on stderr only", test.args, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(config, "evener")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the config root was created: stat err = %v", err)
			}
		})
	}
}

// doctor is a read-only diagnostic: it reports on the store rather than
// building one, so it takes only the read-only half of the startup guard.
// Creating the config tree for a diagnostic would both mutate what it reports
// on and fail outright on a read-only config home — while a legacy tree still
// has to stop it, for the same reason it stops every other verb.
func TestPluginDoctorTakesOnlyTheReadOnlyHalfOfTheGuard(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(t *testing.T, config string)
		wantErr error
	}{
		{
			name:    "a writable config home stays untouched",
			arrange: func(*testing.T, string) {},
		},
		{
			name: "a read-only config home is not a failure",
			arrange: func(t *testing.T, config string) {
				if os.Geteuid() == 0 {
					t.Skip("root writes a read-only directory, so there is no read-only home to plant")
				}
				if err := os.Chmod(config, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(config, 0o700) })
			},
		},
		{
			name: "legacy data still stops it",
			arrange: func(t *testing.T, config string) {
				if err := os.MkdirAll(filepath.Join(config, "serf"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: cmdutil.ErrLegacySerfData,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			config := filepath.Join(home, ".config")
			if err := os.MkdirAll(config, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", config)
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			test.arrange(t, config)

			var stdout, stderr bytes.Buffer
			err := runPlugin([]string{"doctor"}, nil, &stdout, &stderr)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("plugin doctor error = %v, want %v", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("plugin doctor error = %v, want a diagnostic that needs nothing created", err)
			}
			if _, err := os.Stat(filepath.Join(config, "evener")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("doctor created the config root: stat err = %v", err)
			}
		})
	}
}

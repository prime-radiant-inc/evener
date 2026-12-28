package plugins

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentplugin "primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/internal/testfs"
)

// makeInstallableMarketplace builds a git marketplace whose one plugin's source
// is a bare-string "./plugins/widget" living in the same repo.
func makeInstallableMarketplace(t *testing.T) (mktRepo, name string) {
	t.Helper()
	return makeMarketplaceRepoWithPlugin(t, "acme", "widget"), "acme"
}

func TestInstall_MaterializesAndRegisters(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})

	entry, err := m.Install(context.Background(), "widget", name)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !entry.Enabled {
		t.Error("installed entry not enabled")
	}
	if _, err := os.Stat(filepath.Join(entry.InstallPath, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("materialized plugin.json missing: %v", err)
	}

	reg, _ := LoadRegistry(m.registryPath())
	if _, ok := reg.Plugins["widget@acme"]; !ok {
		t.Fatalf("registry missing widget@acme: %+v", reg.Plugins)
	}
}

// A plugin name comes out of an untrusted marketplace.json, and Install is
// where the store first commits to one: a registry key is <plugin>@<marketplace>,
// parsed at the LAST '@', so a catalog entry named wid@get in acme keys
// wid@get@acme and every later lookup reads it back as plugin "wid@get" from
// marketplace "acme". Only a marketplace name carrying '@' moves the
// separator the parse depends on, so only that name is refused.
func TestInstall_AcceptsAPluginNameThatCarriesAnAt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir-acme")
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"wid@get","source":"./plugins/widget"}]}`
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(dir, "plugins", "widget"), "widget", nil)

	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})

	if _, err := m.Install(ctx, "wid@get", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	reg, err := LoadRegistry(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Plugins["wid@get@acme"]; !ok {
		t.Fatalf("registry missing wid@get@acme: %+v", reg.Plugins)
	}
	items, err := m.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Plugin != "wid@get" || items[0].Marketplace != "acme" {
		t.Fatalf("List() = %+v, want one wid@get from acme", items)
	}
}

// The store's scratch directories are the marketplaces directory's own
// children, so a plugin can carry one of their names without colliding with
// anything: its cache directory is cache/<marketplace>/.old, and the staging
// an install fetches into has a fresh owned container in the private
// publishing area. A catalog is free to name a plugin that, and refusing it
// would leave that plugin uninstallable.
func TestInstall_AcceptsAPluginNamedForAScratchDirectory(t *testing.T) {
	skipWithoutGit(t)
	// The catalog's own name for the plugin is what keys the install; the
	// plugin's manifest names itself kebab-case, as every manifest must.
	mktRepo := filepath.Join(t.TempDir(), "mkt-acme")
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"` + asideCloneName + `","source":"./plugins/widget"}]}`
	if err := os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(mktRepo, "plugins", "widget"), "widget", nil)
	makeGitRepo(t, mktRepo, "README.md", "mkt")

	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})

	entry, err := m.Install(ctx, asideCloneName, "acme")
	if err != nil {
		t.Fatalf("installing a plugin named %q: %v", asideCloneName, err)
	}
	if _, err := os.Stat(filepath.Join(entry.InstallPath, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("materialized plugin.json missing: %v", err)
	}
	// Under the plugin's own cache directory, not the marketplace clone's
	// scratch directory.
	if want := filepath.Join(m.cacheDir(), "acme", asideCloneName); !strings.HasPrefix(entry.InstallPath, want+string(filepath.Separator)) {
		t.Fatalf("install path = %q, want it under %q", entry.InstallPath, want)
	}
	reg, err := LoadRegistry(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Plugins[registryKey(asideCloneName, "acme")]; !ok {
		t.Fatalf("registry missing %s: %+v", registryKey(asideCloneName, "acme"), reg.Plugins)
	}
}

// TestInstall_LazyFetchesSeededPointer guards against a self-deadlock: Install
// already holds m.lockPath() when it reaches catalogPlugin -> ensureFetched, so
// ensureFetched must NOT try to acquire that same lock itself (flock(2) is
// per-open-file-description, not per-process/reentrant — a second acquisition
// attempt from the same process spins until its own timeout and fails).
func TestInstall_LazyFetchesSeededPointer(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	// seed a pointer (empty InstallLocation) directly, as SeedDefaultMarketplaces would.
	if err := m.saveMarketplaces(Marketplaces{name: {Source: Source{Kind: SourceURL, URL: mktRepo}}}); err != nil {
		t.Fatal(err)
	}

	entry, err := m.Install(context.Background(), "widget", name)
	if err != nil {
		t.Fatalf("Install on seeded-but-unfetched marketplace: %v", err)
	}
	if !entry.Enabled {
		t.Error("installed entry not enabled")
	}
	mk, _ := m.ListMarketplaces(context.Background())
	if mk[name].InstallLocation == "" {
		t.Fatal("InstallLocation not backfilled after lazy fetch via Install")
	}
}

func TestInstall_FromGitSubdirMarketplace(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "monorepo")
	if err := os.MkdirAll(filepath.Join(repo, "mkt", ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "mkt", ".claude-plugin", "marketplace.json"),
		[]byte(`{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(repo, "mkt", "plugins", "widget"), "widget", nil)
	makeGitRepo(t, repo, "README.md", "root")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceGitSubdir, URL: repo, Path: "mkt"})
	entry, err := m.Install(context.Background(), "widget", "acme")
	if err != nil {
		t.Fatalf("Install from git-subdir marketplace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(entry.InstallPath, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("materialized plugin.json missing: %v", err)
	}
}

func TestInstall_ManifestLessPlugin_MCPServerRegisters(t *testing.T) {
	skipWithoutGit(t)
	// A plugin repo with NO .claude-plugin (or .codex-plugin) manifest at all
	// — the private-journal-mcp shape: a bare package, no plugin.json.
	pluginRepo := filepath.Join(t.TempDir(), "pluginrepo")
	makeGitRepo(t, pluginRepo, "README.md", "bare mcp server, no manifest")

	mktRepo := filepath.Join(t.TempDir(), "mkt")
	os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755)
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{
	  "name":"bare-mcp",
	  "source":{"source":"url","url":"` + pluginRepo + `"},
	  "mcpServers": {"bare": {"command":"echo","args":["hi"]}}
	}]}`
	os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644)
	makeGitRepo(t, mktRepo, "README.md", "x")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(context.Background(), "bare-mcp", "acme")
	if err != nil {
		t.Fatalf("Install of a manifest-less plugin with an mcpServers entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(entry.InstallPath, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("synthesized plugin.json missing: %v", err)
	}
	inst, err := agentplugin.Load(entry.InstallPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(inst.MCPConfigs) != 1 || inst.MCPConfigs[0].Name != "plugin_bare-mcp_bare" {
		t.Fatalf("MCPConfigs = %+v, want one entry named plugin_bare-mcp_bare", inst.MCPConfigs)
	}
}

// TestInstall_ManifestLessPlugin_NoUsableFields_Installs mirrors
// private-journal-mcp@superpowers-marketplace: a bare repo with no plugin
// scaffolding whose marketplace entry declares no components either. Claude
// Code installs that shape (the plugin contributes only what conventional
// dirs auto-discover — here nothing), so evener must install it too,
// synthesizing a minimal name/description manifest.
func TestInstall_ManifestLessPlugin_NoUsableFields_Installs(t *testing.T) {
	skipWithoutGit(t)
	pluginRepo := filepath.Join(t.TempDir(), "pluginrepo")
	makeGitRepo(t, pluginRepo, "README.md", "bare, undeclared")

	mktRepo := filepath.Join(t.TempDir(), "mkt")
	os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755)
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{
	  "name":"bare-nothing",
	  "source":{"source":"url","url":"` + pluginRepo + `"}
	}]}`
	os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644)
	makeGitRepo(t, mktRepo, "README.md", "x")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(context.Background(), "bare-nothing", "acme")
	if err != nil {
		t.Fatalf("Install of a manifest-less, component-less plugin: %v", err)
	}
	if _, err := os.Stat(filepath.Join(entry.InstallPath, ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("synthesized plugin.json missing: %v", err)
	}
	inst, err := agentplugin.Load(entry.InstallPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if inst.Manifest.Name != "bare-nothing" {
		t.Errorf("Manifest.Name = %q, want bare-nothing", inst.Manifest.Name)
	}
	if len(inst.MCPConfigs) != 0 || len(inst.Commands) != 0 || len(inst.Agents) != 0 || len(inst.Skills) != 0 {
		t.Errorf("expected zero components, got %+v", inst)
	}
	reg, _ := LoadRegistry(m.registryPath())
	if _, ok := reg.Plugins["bare-nothing@acme"]; !ok {
		t.Fatal("a successful install must leave a registry entry")
	}
}

func TestInstall_ManifestLessPluginValidatedBeforePublication(t *testing.T) {
	skipWithoutGit(t)
	pluginRepo := filepath.Join(t.TempDir(), "plugin")
	makeGitRepo(t, pluginRepo, "resource.txt", "companion") // deliberately has no manifest
	marketRepo := filepath.Join(t.TempDir(), "market")
	writeURLCatalog(t, marketRepo, "widget", pluginRepo, "")
	makeGitRepo(t, marketRepo, "README.md", "market")
	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: marketRepo}); err != nil {
		t.Fatal(err)
	}
	oldRename := installRename
	t.Cleanup(func() { installRename = oldRename }) // package-wide seam; keep this test serial.
	renamed := false
	installRename = func(from, to string) error {
		renamed = true
		if _, err := os.Stat(filepath.Join(from, ".claude-plugin", "plugin.json")); err != nil {
			t.Fatalf("manifest missing in owned staging before publication: %v", err)
		}
		if err := validatePluginDir(from); err != nil {
			t.Fatalf("staging did not validate before publication: %v", err)
		}
		return oldRename(from, to)
	}
	entry, err := m.Install(context.Background(), "widget", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if !renamed {
		t.Fatal("publication rename was not attempted")
	}
	if err := validatePluginDir(entry.InstallPath); err != nil {
		t.Fatalf("published plugin failed validation: %v", err)
	}
}

// installBareNPMRepo installs a manifest-less plugin repo laid out from files
// (path -> contents) whose marketplace entry declares no components, and
// returns the entry and manager.
func installBareNPMRepo(t *testing.T, pluginName string, files map[string]string) (InstallEntry, *Manager) {
	t.Helper()
	pluginRepo := filepath.Join(t.TempDir(), "pluginrepo")
	for rel, content := range files {
		p := filepath.Join(pluginRepo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	makeGitRepo(t, pluginRepo, "README.md", "bare npm mcp server")

	mktRepo := filepath.Join(t.TempDir(), "mkt")
	os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755)
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{
	  "name":"` + pluginName + `",
	  "source":{"source":"url","url":"` + pluginRepo + `"}
	}]}`
	os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644)
	makeGitRepo(t, mktRepo, "README.md", "x")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(context.Background(), pluginName, "acme")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	return entry, m
}

// TestInstall_BareNPMRepo_AutoWiresMCP is the end-to-end shape of the
// feature: installing a manifest-less npm MCP-server repo whose bin target
// exists yields a plugin whose Load() surfaces a working MCP server config.
func TestInstall_BareNPMRepo_AutoWiresMCP(t *testing.T) {
	skipWithoutGit(t)
	entry, _ := installBareNPMRepo(t, "journal-mcp", map[string]string{
		"package.json":  `{"name":"journal-mcp","version":"1.0.0","bin":{"journal-mcp":"./dist/index.js"}}`,
		"dist/index.js": "#!/usr/bin/env node\n",
	})
	if entry.Note != "" {
		t.Errorf("Note = %q, want none on the wired path", entry.Note)
	}
	inst, err := agentplugin.Load(entry.InstallPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(inst.MCPConfigs) != 1 || inst.MCPConfigs[0].Name != "plugin_journal-mcp_journal-mcp" {
		t.Fatalf("MCPConfigs = %+v, want the auto-wired server", inst.MCPConfigs)
	}
	if inst.MCPConfigs[0].Command != "node" {
		t.Errorf("Command = %q, want node", inst.MCPConfigs[0].Command)
	}
}

// TestInstall_BareNPMRepo_UnbuiltBin_NotePersisted: the real cached
// private-journal-mcp shape (bin points at dist/ that the git clone does not
// ship). Install succeeds with zero components; the reason lands in the
// entry's Note and persists through the registry.
func TestInstall_BareNPMRepo_UnbuiltBin_NotePersisted(t *testing.T) {
	skipWithoutGit(t)
	entry, m := installBareNPMRepo(t, "journal-mcp", map[string]string{
		"package.json": `{"name":"journal-mcp","version":"1.0.0","bin":{"journal-mcp":"./dist/index.js"}}`,
		"src/index.ts": "// unbuilt",
	})
	if !strings.Contains(entry.Note, "./dist/index.js") {
		t.Errorf("Note = %q, want it to name the unbuilt bin target", entry.Note)
	}
	inst, err := agentplugin.Load(entry.InstallPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(inst.MCPConfigs) != 0 {
		t.Errorf("MCPConfigs = %+v, want none", inst.MCPConfigs)
	}
	reg, _ := LoadRegistry(m.registryPath())
	if got := reg.Plugins["journal-mcp@acme"][0].Note; got != entry.Note {
		t.Errorf("registry Note = %q, want %q", got, entry.Note)
	}
}

// TestInstall_PluginWithOwnManifest_EntryIgnored is the required regression:
// a plugin that ships its own plugin.json is completely unchanged by Part 2,
// even when its marketplace entry ALSO declares components.
func TestInstall_PluginWithOwnManifest_EntryIgnored(t *testing.T) {
	skipWithoutGit(t)
	pluginRepo := filepath.Join(t.TempDir(), "pluginrepo")
	writePlugin(t, pluginRepo, "widget", nil) // has its own plugin.json, no mcpServers
	makeGitRepo(t, pluginRepo, "extra.txt", "v1")

	mktRepo := filepath.Join(t.TempDir(), "mkt")
	os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755)
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[{
	  "name":"widget",
	  "source":{"source":"url","url":"` + pluginRepo + `"},
	  "mcpServers": {"should-be-ignored": {"command":"echo"}}
	}]}`
	os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644)
	makeGitRepo(t, mktRepo, "README.md", "x")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(context.Background(), "widget", "acme")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	inst, err := agentplugin.Load(entry.InstallPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(inst.MCPConfigs) != 0 {
		t.Fatalf("MCPConfigs = %+v, want none — entry's mcpServers must be ignored when plugin.json exists", inst.MCPConfigs)
	}
}

// Install's registry save is one of four saveRegistry callers (Install,
// Upgrade, mutateEntry's SetEnabled/SetAutoUpgrade, Remove) that returned
// installSaveRegistry's own *fs.PathError - naming this machine's absolute
// plugin-store path - straight to the RPC caller. The scrub belongs in
// saveRegistry itself (the shared boundary every one of them calls), not
// four separate wraps, so this test exercises the boundary through the one
// caller and the mechanism covers the other three by construction.
func TestInstall_SaveRegistryFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})

	path := m.registryPath()
	origSave := installSaveRegistry
	t.Cleanup(func() { installSaveRegistry = origSave })
	installSaveRegistry = func(string, Registry) error {
		return &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")}
	}

	_, err := m.Install(context.Background(), "widget", name)
	if err == nil {
		t.Fatal("Install = nil, want the failed registry save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), registryFileName) {
		t.Fatalf("err = %v, want it to name %s", err, registryFileName)
	}
}

// A setting change that cannot be saved is reported, and the stored entry keeps
// its old value.
func TestSetEnabledAndAutoUpgrade_ReportAFailedSave(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	before := InstallEntry{Enabled: true, Source: Source{Kind: SourceURL, URL: "https://example.com/widget"}}
	if err := m.saveRegistry(Registry{Plugins: map[string][]InstallEntry{registryKey("widget", "acme"): {before}}}); err != nil {
		t.Fatal(err)
	}
	origSave := installSaveRegistry
	t.Cleanup(func() { installSaveRegistry = origSave })
	installSaveRegistry = func(string, Registry) error { return errors.New("disk full") }

	if err := m.SetEnabled(context.Background(), "widget", "acme", false); err == nil {
		t.Error("SetEnabled = nil, want the failed save reported")
	}
	if err := m.SetAutoUpgrade(context.Background(), "widget", "acme", true); err == nil {
		t.Error("SetAutoUpgrade = nil, want the failed save reported")
	}
	reg, err := LoadRegistry(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := reg.Plugins[registryKey("widget", "acme")][0]; got.Enabled != before.Enabled || got.AutoUpgrade != before.AutoUpgrade {
		t.Fatalf("stored entry = %+v, want it unchanged", got)
	}
}

// A plugin or marketplace name becomes a directory under the store, so Install
// and Upgrade refuse any name that is not one plain path component, before
// anything is looked up, fetched or created.
func TestInstallAndUpgrade_RefuseANameThatIsNotOnePathComponent(t *testing.T) {
	names := []string{"../bad", "a/b", `a\b`, "..", ".", "/etc", ""}
	operations := map[string]func(m *Manager, plugin, marketplace string) error{
		"Install": func(m *Manager, plugin, marketplace string) error {
			_, err := m.Install(context.Background(), plugin, marketplace)
			return err
		},
		"Upgrade": func(m *Manager, plugin, marketplace string) error {
			_, err := m.Upgrade(context.Background(), plugin, marketplace)
			return err
		},
	}
	for operation, run := range operations {
		for _, name := range names {
			for _, kind := range []string{"plugin", "marketplace"} {
				t.Run(operation+"/"+kind+"/"+name, func(t *testing.T) {
					m := NewManager(filepath.Join(t.TempDir(), "store"))
					m.Stderr = io.Discard
					plugin, marketplace := "widget", "acme"
					if kind == "plugin" {
						plugin = name
					} else {
						marketplace = name
					}

					if err := run(m, plugin, marketplace); !errors.Is(err, ErrInvalidName) {
						t.Fatalf("%s(%q, %q) = %v, want ErrInvalidName", operation, plugin, marketplace, err)
					}
					for _, created := range []string{m.cacheDir(), m.publishingDir("acme", "widget")} {
						if _, err := os.Lstat(created); !errors.Is(err, fs.ErrNotExist) {
							t.Fatalf("a refused name still created %s: %v", created, err)
						}
					}
				})
			}
		}
	}
}

// An install that fails before anything was installed leaves nothing behind:
// no registry file, nothing published, no staging under the store.
func TestInstall_AFailedFirstInstallLeavesNothingRegisteredOrPublished(t *testing.T) {
	skipWithoutGit(t)
	for _, test := range []struct {
		name    string
		wantErr error
		setup   func(t *testing.T, m *Manager) (plugin, marketplace string)
	}{
		{"marketplace not registered", ErrMarketplaceNotFound, func(t *testing.T, m *Manager) (string, string) {
			return "widget", "nowhere"
		}},
		{"plugin not in the catalog", ErrPluginNotFound, func(t *testing.T, m *Manager) (string, string) {
			mktRepo, name := makeInstallableMarketplace(t)
			mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
			return "gadget", name
		}},
		{"directory plugin with no manifest", nil, func(t *testing.T, m *Manager) (string, string) {
			// A directory marketplace is used in place, so evener will not
			// write the manifest the plugin lacks into the user's folder.
			dir := makeDirectoryMarketplace(t, "acme", "widget")
			if err := os.Remove(filepath.Join(dir, "plugins", "widget", ".claude-plugin", "plugin.json")); err != nil {
				t.Fatal(err)
			}
			mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceDirectory, Path: dir})
			return "widget", "acme"
		}},
		{"source repository does not exist", nil, func(t *testing.T, m *Manager) (string, string) {
			mktRepo := filepath.Join(t.TempDir(), "market")
			writeURLCatalog(t, mktRepo, "widget", filepath.Join(t.TempDir(), "missing"), "")
			makeGitRepo(t, mktRepo, "README.md", "market")
			mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
			return "widget", "acme"
		}},
		{"marketplaces file that cannot be read", nil, func(t *testing.T, m *Manager) (string, string) {
			if err := os.MkdirAll(m.marketplacesFile(), 0o755); err != nil {
				t.Fatal(err)
			}
			return "widget", "acme"
		}},
		{"a file where the marketplace's cache directory belongs", nil, func(t *testing.T, m *Manager) (string, string) {
			mktRepo, name := makeInstallableMarketplace(t)
			mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
			testfs.WriteFile(t, filepath.Join(m.cacheDir(), name), "in the way")
			return "widget", name
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			m.Stderr = io.Discard
			plugin, marketplace := test.setup(t, m)

			_, err := m.Install(context.Background(), plugin, marketplace)
			if err == nil {
				t.Fatal("Install succeeded")
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("Install = %v, want it to wrap %v", err, test.wantErr)
			}
			if _, statErr := os.Stat(m.registryPath()); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("a failed install wrote the registry: %v", statErr)
			}
			published, globErr := filepath.Glob(filepath.Join(m.cacheDir(), "*", "*"))
			if globErr != nil || len(published) != 0 {
				t.Fatalf("a failed install published %v (%v)", published, globErr)
			}
			staging, globErr := filepath.Glob(filepath.Join(m.publishingDir(marketplace, plugin), ".staging-*"))
			if globErr != nil || len(staging) != 0 {
				t.Fatalf("a failed install left staging %v (%v)", staging, globErr)
			}
		})
	}
}

// Remove's registry save is attempted before the cache dir's own removal, so
// once that save has landed a failure removing the now-orphaned cache dir is
// litter the caller cannot undo. RemoveMarketplace already reports the same
// save-then-delete failure this way; Remove adopting it is #1643. The error
// must not carry os.RemoveAll's own absolute path, must wrap
// ErrPluginUninstalledCacheRemains so a caller can tell this applied-with-litter
// outcome from a plain refusal, and the session must still report the registry
// change so the hub broadcasts the applied removal.
func TestRemove_CacheRemovalFailureReportsAppliedLitter(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	ctx := context.Background()
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(ctx, "widget", name)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	cachePath := entry.InstallPath
	if !strings.HasPrefix(cachePath, m.cacheDir()+string(os.PathSeparator)) {
		t.Fatalf("install path %q is not under the cache %q", cachePath, m.cacheDir())
	}

	// Installed after the marketplace add, so this session counts only the
	// removal's own registry write.
	reports := recordStoreChanges(m)

	origRemove := installRemoveAll
	t.Cleanup(func() { installRemoveAll = origRemove })
	installRemoveAll = func(p string) error {
		if p == cachePath {
			return &fs.PathError{Op: "remove", Path: cachePath, Err: errors.New("permission denied")}
		}
		return origRemove(p)
	}

	err = m.Remove(ctx, "widget", name)
	if err == nil {
		t.Fatal("Remove = nil, want the failed cache removal reported")
	}
	if !errors.Is(err, ErrPluginUninstalledCacheRemains) {
		t.Fatalf("err = %v, want errors.Is(err, ErrPluginUninstalledCacheRemains): a caller must be able to tell this applied-with-litter outcome from a plain refusal", err)
	}
	if strings.Contains(err.Error(), cachePath) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	// The registry save landed: the plugin is gone from the registry and the
	// lock session reported the change, so the hub broadcasts the applied
	// removal even though the cleanup failed.
	reg, loadErr := LoadRegistry(m.registryPath())
	if loadErr != nil {
		t.Fatalf("LoadRegistry: %v", loadErr)
	}
	if _, ok := reg.Plugins["widget@"+name]; ok {
		t.Fatalf("entry still present after remove: %+v", reg.Plugins)
	}
	if len(*reports) != 1 || !(*reports)[0].Plugins || (*reports)[0].Marketplaces {
		t.Fatalf("OnStoreChanged reports = %+v, want one {Plugins:true Marketplaces:false}", *reports)
	}
	// The litter: the cache dir is still on disk.
	if _, statErr := os.Stat(cachePath); statErr != nil {
		t.Fatalf("cache dir gone despite the reported removal failure: %v", statErr)
	}
}

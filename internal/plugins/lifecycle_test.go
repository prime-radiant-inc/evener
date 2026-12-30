package plugins

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/testperm"
)

func TestRemoveEnableDisable(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: mktRepo})
	entry, _ := m.Install(context.Background(), "widget", name)

	if err := m.SetEnabled(context.Background(), "widget", name, false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	reg, _ := LoadRegistry(m.registryPath())
	if reg.Plugins["widget@acme"][0].Enabled {
		t.Fatal("entry still enabled after disable")
	}

	if err := m.SetAutoUpgrade(context.Background(), "widget", name, true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}
	reg, _ = LoadRegistry(m.registryPath())
	if !reg.Plugins["widget@acme"][0].AutoUpgrade {
		t.Fatal("autoUpgrade not set")
	}

	if err := m.Remove(context.Background(), "widget", name); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	reg, _ = LoadRegistry(m.registryPath())
	if _, ok := reg.Plugins["widget@acme"]; ok {
		t.Fatal("entry still present after remove")
	}
	// cache dir gone (installPath was under the cache root)
	if strings.HasPrefix(entry.InstallPath, m.cacheDir()) {
		if _, err := os.Stat(entry.InstallPath); !os.IsNotExist(err) {
			t.Fatal("cache dir not deleted on remove")
		}
	}
}

func TestRemove_DirectorySourceKeepsContents(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"),
		[]byte(`{"name":"local","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(dir, "plugins", "widget"), "widget", nil)

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceDirectory, Path: dir})
	entry, err := m.Install(context.Background(), "widget", "local")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	// The plugin must be referenced in place (under the marketplace dir, not the cache).
	if !strings.HasPrefix(entry.InstallPath, dir) {
		t.Fatalf("expected in-place install under %s, got %s", dir, entry.InstallPath)
	}
	if err := m.Remove(context.Background(), "widget", "local"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	// Remove must NOT delete the directory-source plugin's own files.
	if _, err := os.Stat(filepath.Join(dir, "plugins", "widget", ".claude-plugin", "plugin.json")); err != nil {
		t.Fatalf("Remove deleted the in-place directory-source plugin: %v", err)
	}
}

// A plugin that is not installed is reported as not installed, whichever
// operation asked, and nothing is written for it.
func TestPluginOperations_ReportAPluginThatIsNotInstalled(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(ctx context.Context, m *Manager) error
	}{
		{"SetEnabled", func(ctx context.Context, m *Manager) error { return m.SetEnabled(ctx, "ghost", "acme", true) }},
		{"SetAutoUpgrade", func(ctx context.Context, m *Manager) error { return m.SetAutoUpgrade(ctx, "ghost", "acme", true) }},
		{"Remove", func(ctx context.Context, m *Manager) error { return m.Remove(ctx, "ghost", "acme") }},
		{"Upgrade", func(ctx context.Context, m *Manager) error {
			_, err := m.Upgrade(ctx, "ghost", "acme")
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			saveTestRegistry(t, m, map[string][]InstallEntry{
				"widget@acme": {{InstallPath: t.TempDir(), Enabled: true}},
			})
			before, err := os.ReadFile(m.registryPath())
			if err != nil {
				t.Fatal(err)
			}

			if err := test.run(context.Background(), m); !errors.Is(err, ErrNotInstalled) {
				t.Fatalf("error = %v, want ErrNotInstalled", err)
			}
			if after, err := os.ReadFile(m.registryPath()); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("the registry changed: %q -> %q (%v)", before, after, err)
			}
		})
	}
}

// A registry file that cannot be parsed fails every operation that reads it,
// and none of them writes over it: the user's record of what is installed is
// left for them to repair.
func TestPluginOperations_RefuseARegistryTheyCannotRead(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(ctx context.Context, m *Manager) error
	}{
		{"List", func(ctx context.Context, m *Manager) error { _, err := m.List(ctx); return err }},
		{"UpdateAll", func(ctx context.Context, m *Manager) error { _, err := m.UpdateAll(ctx); return err }},
		{"UpdateAutoUpgrade", func(ctx context.Context, m *Manager) error { _, err := m.UpdateAutoUpgrade(ctx); return err }},
		{"Upgrade", func(ctx context.Context, m *Manager) error { _, err := m.Upgrade(ctx, "widget", "acme"); return err }},
		{"SetEnabled", func(ctx context.Context, m *Manager) error { return m.SetEnabled(ctx, "widget", "acme", true) }},
		{"SetAutoUpgrade", func(ctx context.Context, m *Manager) error { return m.SetAutoUpgrade(ctx, "widget", "acme", true) }},
		{"Remove", func(ctx context.Context, m *Manager) error { return m.Remove(ctx, "widget", "acme") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			m.Stderr = io.Discard
			if err := os.MkdirAll(m.Root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(m.registryPath(), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := test.run(context.Background(), m); err == nil {
				t.Fatal("the operation succeeded over a registry it cannot read")
			}
			if got, err := os.ReadFile(m.registryPath()); err != nil || string(got) != "{" {
				t.Fatalf("the unreadable registry was changed: %q, %v", got, err)
			}
		})
	}
}

// A plugin whose entry lists no installs is not installed: it is left out of
// the listing, and removing it drops the empty key without error.
func TestPluginOperations_TreatAnEntryWithNoInstallsAsNotListed(t *testing.T) {
	m := NewManager(t.TempDir())
	saveTestRegistry(t, m, map[string][]InstallEntry{"empty@acme": {}})

	items, err := m.List(context.Background())
	if err != nil || len(items) != 0 {
		t.Fatalf("List = %+v, %v; want nothing listed", items, err)
	}
	if err := m.Remove(context.Background(), "empty", "acme"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	reg, err := LoadRegistry(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Plugins["empty@acme"]; ok {
		t.Fatalf("the empty entry survived Remove: %+v", reg.Plugins)
	}
}

// Remove writes the registry before it touches the cache, so a registry that
// cannot be saved refuses the removal whole: the plugin stays listed and its
// published files stay where they are.
func TestRemove_ARegistryItCannotSaveLeavesThePluginInstalled(t *testing.T) {
	skipWithoutGit(t)
	testperm.RequireUnwritableDirEnforced(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	ctx := context.Background()
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(ctx, "widget", name)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	published := snapshotMigrationTree(t, entry.InstallPath)
	before, err := os.ReadFile(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(m.Root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(m.Root, 0o700) })

	if err := m.Remove(ctx, "widget", name); err == nil {
		t.Fatal("Remove succeeded though the registry could not be saved")
	}
	if after, err := os.ReadFile(m.registryPath()); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the registry changed: %q -> %q (%v)", before, after, err)
	}
	assertMigrationTree(t, published)
}

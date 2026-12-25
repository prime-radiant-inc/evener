package plugins

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestList_FlagsBroken(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m := NewManager(t.TempDir())
	m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: mktRepo})
	entry, _ := m.Install(context.Background(), "widget", name)

	items, err := m.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].Plugin != "widget" || items[0].Broken {
		t.Fatalf("List = %+v, want one healthy widget", items)
	}

	// Corrupt the installed plugin on disk → List must flag it broken.
	os.RemoveAll(entry.InstallPath)
	items, _ = m.List(context.Background())
	if !items[0].Broken {
		t.Fatal("List did not flag a missing install dir as broken")
	}
}

// List answers in one order, plugin name first and marketplace name second,
// whatever order the registry is read in.
func TestList_OrdersByPluginThenMarketplace(t *testing.T) {
	m := NewManager(t.TempDir())
	keys := []string{"zeta@acme", "alpha@zed", "alpha@acme", "mid@acme", "mid@beta", "beta@acme", "omega@acme", "alpha@mid"}
	plugins := map[string][]InstallEntry{}
	for _, key := range keys {
		plugins[key] = []InstallEntry{{}}
	}
	saveTestRegistry(t, m, plugins)

	items, err := m.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var got []string
	for _, item := range items {
		got = append(got, registryKey(item.Plugin, item.Marketplace))
	}
	want := []string{"alpha@acme", "alpha@mid", "alpha@zed", "beta@acme", "mid@acme", "mid@beta", "omega@acme", "zeta@acme"}
	if !slices.Equal(got, want) {
		t.Fatalf("List order = %v, want %v", got, want)
	}
}

// UpdateAll asks every plugin that can upgrade, a relative one (upgraded from
// its marketplace clone) as well as a git-backed one.
func TestUpdateAll_UpgradesGitBackedAndRelative(t *testing.T) {
	skipWithoutGit(t)
	pluginRepo := filepath.Join(t.TempDir(), "pluginrepo")
	writePlugin(t, pluginRepo, "gitwidget", nil)
	makeGitRepo(t, pluginRepo, "extra.txt", "v1")

	mktRepo := filepath.Join(t.TempDir(), "mkt")
	if err := os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[` +
		`{"name":"gitwidget","source":{"source":"url","url":"` + pluginRepo + `"}},` +
		`{"name":"relwidget","source":"./plugins/relwidget"}]}`
	if err := os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(mktRepo, "plugins", "relwidget"), "relwidget", nil)
	makeGitRepo(t, mktRepo, "README.md", "x")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(context.Background(), "gitwidget", "acme"); err != nil {
		t.Fatalf("Install gitwidget: %v", err)
	}
	if _, err := m.Install(context.Background(), "relwidget", "acme"); err != nil {
		t.Fatalf("Install relwidget: %v", err)
	}

	// advance the git plugin HEAD
	if err := os.WriteFile(filepath.Join(pluginRepo, "extra.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", pluginRepo, "commit", "-aqm", "v2")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	updated, err := m.UpdateAll(context.Background())
	if err != nil {
		t.Fatalf("UpdateAll: %v", err)
	}
	if len(updated) != 2 {
		t.Fatalf("UpdateAll upgraded %d plugins, want both the git-backed and the relative one: %+v", len(updated), updated)
	}
}

// UpdateAll reports the plugins whose upgrade failed together, and still
// upgrades every plugin after them: "broken" sorts before "healthy", so the
// failure comes first.
func TestUpdateAll_AggregatesFailuresButKeepsGoing(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, brokenRepo, healthyRepo := makeGitBackedMarketplaceTwoPlugins(t, "broken", "healthy")
	m := NewManager(t.TempDir())
	ctx := context.Background()
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "broken", "acme"); err != nil {
		t.Fatalf("Install broken: %v", err)
	}
	healthy, err := m.Install(ctx, "healthy", "acme")
	if err != nil {
		t.Fatalf("Install healthy: %v", err)
	}
	advanceGitRepo(t, healthyRepo, "extra.txt", "v2")
	if err := os.RemoveAll(brokenRepo); err != nil {
		t.Fatal(err)
	}

	updated, err := m.UpdateAll(ctx)
	if err == nil || !strings.Contains(err.Error(), "broken@acme") {
		t.Fatalf("UpdateAll error = %v, want one naming broken@acme", err)
	}
	if len(updated) != 1 || updated[0].InstallPath == healthy.InstallPath || updated[0].GitCommitSha == healthy.GitCommitSha {
		t.Fatalf("updated = %+v, want healthy@acme upgraded to a new revision", updated)
	}
}

func TestUpdateAll_SkipsEmptyEntry(t *testing.T) {
	m := NewManager(t.TempDir())
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{"ghost@mkt": {}}}
	if err := SaveRegistry(m.registryPath(), reg); err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpdateAll(context.Background()); err != nil {
		t.Fatalf("UpdateAll on empty entry should be a no-op, got: %v", err)
	}
}

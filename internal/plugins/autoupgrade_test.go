package plugins

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

// advanceGitRepo commits a change to file in dir, advancing HEAD.
func advanceGitRepo(t *testing.T, dir, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "commit", "-aqm", "advance")
}

// makeGitBackedMarketplace builds a marketplace repo whose one named plugin is
// a separate git repo (so it has a sha and can be upgraded independently of
// the marketplace). Returns the marketplace repo path and the plugin's own
// repo path.
func makeGitBackedMarketplace(t *testing.T, plugin string) (mktRepo, pluginRepo string) {
	t.Helper()
	pluginRepo = filepath.Join(t.TempDir(), plugin+"repo")
	writePlugin(t, pluginRepo, plugin, nil)
	makeGitRepo(t, pluginRepo, "extra.txt", "v1")

	mktRepo = filepath.Join(t.TempDir(), "mkt")
	writeURLCatalog(t, mktRepo, plugin, pluginRepo, "")
	makeGitRepo(t, mktRepo, "README.md", "x")
	return mktRepo, pluginRepo
}

// makeGitBackedMarketplaceTwoPlugins is makeGitBackedMarketplace but with two
// independently git-backed plugins in one marketplace, so a test can break
// one while leaving the other upgradeable.
func makeGitBackedMarketplaceTwoPlugins(t *testing.T, pluginA, pluginB string) (mktRepo, pluginARepo, pluginBRepo string) {
	t.Helper()
	pluginARepo = filepath.Join(t.TempDir(), pluginA+"repo")
	writePlugin(t, pluginARepo, pluginA, nil)
	makeGitRepo(t, pluginARepo, "extra.txt", "v1")

	pluginBRepo = filepath.Join(t.TempDir(), pluginB+"repo")
	writePlugin(t, pluginBRepo, pluginB, nil)
	makeGitRepo(t, pluginBRepo, "extra.txt", "v1")

	mktRepo = filepath.Join(t.TempDir(), "mkt")
	if err := os.MkdirAll(filepath.Join(mktRepo, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[` +
		`{"name":"` + pluginA + `","source":{"source":"url","url":"` + pluginARepo + `"}},` +
		`{"name":"` + pluginB + `","source":{"source":"url","url":"` + pluginBRepo + `"}}` +
		`]}`
	if err := os.WriteFile(filepath.Join(mktRepo, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, mktRepo, "README.md", "x")
	return mktRepo, pluginARepo, pluginBRepo
}

func TestUpdateAutoUpgrade_OnlyTouchesAutoUpgradeEnabled(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, pluginRepo := makeGitBackedMarketplace(t, "widget")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	first, err := m.Install(context.Background(), "widget", "acme")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	// autoUpgrade defaults to false at install; confirm the daemon leaves it alone.
	advanceGitRepo(t, pluginRepo, "extra.txt", "v2")

	updated, err := m.UpdateAutoUpgrade(context.Background())
	if err != nil {
		t.Fatalf("UpdateAutoUpgrade: %v", err)
	}
	if len(updated) != 0 {
		t.Fatalf("UpdateAutoUpgrade touched a non-autoUpgrade plugin: %+v", updated)
	}
	reg, _ := LoadRegistry(m.registryPath())
	if reg.Plugins["widget@acme"][0].InstallPath != first.InstallPath {
		t.Fatal("registry moved despite autoUpgrade being disabled")
	}

	// Now opt in — the next pass must upgrade it.
	if err := m.SetAutoUpgrade(context.Background(), "widget", "acme", true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}
	updated, err = m.UpdateAutoUpgrade(context.Background())
	if err != nil {
		t.Fatalf("UpdateAutoUpgrade after opt-in: %v", err)
	}
	if len(updated) != 1 || updated[0].Plugin != "widget" || updated[0].Marketplace != "acme" {
		t.Fatalf("UpdateAutoUpgrade = %+v, want one upgraded widget@acme", updated)
	}
	if updated[0].Entry.InstallPath == first.InstallPath {
		t.Fatal("upgrade did not move to a new sha-dir")
	}
	if _, err := os.Stat(first.InstallPath); err != nil {
		t.Fatal("old sha-dir was deleted; UpdateAutoUpgrade must not GC")
	}

	// Opt back out — a plugin that WAS auto-upgrade-enabled must stop being
	// touched the moment the flag flips back off, not just when it was never
	// enabled in the first place.
	if err := m.SetAutoUpgrade(context.Background(), "widget", "acme", false); err != nil {
		t.Fatalf("SetAutoUpgrade(false): %v", err)
	}
	advanceGitRepo(t, pluginRepo, "extra.txt", "v3")
	beforeOptOut := updated[0].Entry.InstallPath
	updated, err = m.UpdateAutoUpgrade(context.Background())
	if err != nil {
		t.Fatalf("UpdateAutoUpgrade after opt-out: %v", err)
	}
	if len(updated) != 0 {
		t.Fatalf("UpdateAutoUpgrade touched a plugin after it opted back out: %+v", updated)
	}
	reg, _ = LoadRegistry(m.registryPath())
	if reg.Plugins["widget@acme"][0].InstallPath != beforeOptOut {
		t.Fatal("registry moved despite autoUpgrade having been turned back off")
	}
}

// A plugin that opted in but is used in place from a directory can never
// move, so the sweep skips it before looking for an upgrade: without its
// marketplace, without error, without a report, and without touching the
// registry.
func TestUpdateAutoUpgrade_SkipsAnOptedInPluginUsedInPlace(t *testing.T) {
	m := NewManager(t.TempDir())
	dir := t.TempDir()
	saveTestRegistry(t, m, map[string][]InstallEntry{
		"widget@acme": {{InstallPath: dir, Enabled: true, AutoUpgrade: true, Source: Source{Kind: SourceDirectory, Path: dir}}},
	})
	before, err := os.ReadFile(m.registryPath())
	if err != nil {
		t.Fatal(err)
	}

	updated, err := m.UpdateAutoUpgrade(context.Background())
	if err != nil {
		t.Fatalf("UpdateAutoUpgrade: %v", err)
	}
	if len(updated) != 0 {
		t.Fatalf("UpdateAutoUpgrade reported %+v for a plugin used in place", updated)
	}
	if after, err := os.ReadFile(m.registryPath()); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the registry changed: %q -> %q (%v)", before, after, err)
	}
}

func TestUpdateAutoUpgrade_NoOpNotReportedAsUpdated(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, _ := makeGitBackedMarketplace(t, "widget")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(context.Background(), "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.SetAutoUpgrade(context.Background(), "widget", "acme", true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}

	// No upstream change: sha is unchanged, so Upgrade is a no-op and must not
	// be reported as an update (the daemon uses this list to decide whether to
	// broadcast evener/plugin/updated).
	updated, err := m.UpdateAutoUpgrade(context.Background())
	if err != nil {
		t.Fatalf("UpdateAutoUpgrade: %v", err)
	}
	if len(updated) != 0 {
		t.Fatalf("UpdateAutoUpgrade reported a no-op as updated: %+v", updated)
	}
}

// The sweep upgrades a relative-source plugin from its refreshed marketplace
// when its folder changed.
func TestUpdateAutoUpgrade_UpgradesARelativeSourceWhoseFolderChanged(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t) // "widget" is a "./plugins/widget" relative source

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(context.Background(), "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.SetAutoUpgrade(context.Background(), "widget", name, true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}
	if updated, err := m.UpdateAutoUpgrade(context.Background()); err != nil || len(updated) != 0 {
		t.Fatalf("UpdateAutoUpgrade with the folder unchanged = %+v (%v), want no upgrade", updated, err)
	}

	if err := os.WriteFile(filepath.Join(mktRepo, "plugins", "widget", "extra.txt"), []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, mktRepo, "add", ".")
	gittest.Run(t, mktRepo, "commit", "-qm", "change widget")
	if err := m.RefreshMarketplace(context.Background(), name); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	updated, err := m.UpdateAutoUpgrade(context.Background())
	if err != nil || len(updated) != 1 || updated[0].Plugin != "widget" {
		t.Fatalf("UpdateAutoUpgrade after the folder changed = %+v (%v), want widget upgraded", updated, err)
	}
}

// TestUpdateAutoUpgrade_AggregatesFailuresButKeepsGoing registers a broken
// auto-upgrade plugin AND a healthy one, sorting before it ("broken" <
// "healthy"), so the sweep hits the failure first. Asserting only "an error
// came back" would also pass if the sweep aborted on the first failure
// instead of continuing — the healthy plugin's actual upgrade is what proves
// the per-plugin `continue` really continues.
func TestUpdateAutoUpgrade_AggregatesFailuresButKeepsGoing(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, brokenRepo, healthyRepo := makeGitBackedMarketplaceTwoPlugins(t, "broken", "healthy")

	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(context.Background(), "broken", "acme"); err != nil {
		t.Fatalf("Install broken: %v", err)
	}
	if err := m.SetAutoUpgrade(context.Background(), "broken", "acme", true); err != nil {
		t.Fatalf("SetAutoUpgrade broken: %v", err)
	}
	advanceGitRepo(t, brokenRepo, "extra.txt", "v2")

	healthy, err := m.Install(context.Background(), "healthy", "acme")
	if err != nil {
		t.Fatalf("Install healthy: %v", err)
	}
	if err := m.SetAutoUpgrade(context.Background(), "healthy", "acme", true); err != nil {
		t.Fatalf("SetAutoUpgrade healthy: %v", err)
	}
	advanceGitRepo(t, healthyRepo, "extra.txt", "v2")

	// Break "broken"'s upstream repo so its upgrade fails; UpdateAutoUpgrade
	// must still report the error AND go on to upgrade "healthy".
	if err := os.RemoveAll(brokenRepo); err != nil {
		t.Fatal(err)
	}

	updated, err := m.UpdateAutoUpgrade(context.Background())
	if err == nil {
		t.Fatal("expected an aggregated error when broken's upstream repo vanished")
	}
	if !strings.Contains(err.Error(), "broken@acme") {
		t.Fatalf("error = %v, want it to mention broken@acme", err)
	}
	if len(updated) != 1 || updated[0].Plugin != "healthy" || updated[0].Marketplace != "acme" {
		t.Fatalf("updated = %+v, want exactly healthy@acme upgraded despite broken's failure", updated)
	}
	if updated[0].Entry.InstallPath == healthy.InstallPath {
		t.Fatal("healthy plugin was not actually upgraded to a new sha-dir")
	}
}

// Two sweeps can run at once over one store, and an upgrade is reported only
// by the sweep that made it. A sweep lists the installed plugins, then takes
// the store lock for each one, so another sweep's upgrade can land in between:
// the lock seam runs it at exactly that point, after sweep B has listed the
// plugin and before B holds the lock to upgrade it.
func TestUpdateAutoUpgrade_ConcurrentSweepDoesNotDuplicateReport(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, pluginRepo := makeGitBackedMarketplace(t, "widget")

	root := t.TempDir()
	m1 := NewManager(root)
	m2 := NewManager(root)
	ctx := context.Background()

	if _, err := m1.AddMarketplace(ctx, "", Source{Kind: SourceURL, URL: mktRepo}); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	first, err := m1.Install(ctx, "widget", "acme")
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m1.SetAutoUpgrade(ctx, "widget", "acme", true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}
	advanceGitRepo(t, pluginRepo, "extra.txt", "v2")

	var upgraded InstallEntry
	locks := 0
	orig := installAcquireLock
	t.Cleanup(func() { installAcquireLock = orig }) // package-wide seam: keep this test serial.
	installAcquireLock = func(ctx context.Context, path string, timeout time.Duration) (func(), error) {
		// The first lock is the store migration's, before B lists anything;
		// the second is B's own for the plugin it listed.
		if locks++; locks == 2 {
			installAcquireLock = orig
			var err error
			if upgraded, err = m1.Upgrade(ctx, "widget", "acme"); err != nil {
				t.Errorf("sweep A's upgrade: %v", err)
			}
		}
		return orig(ctx, path, timeout)
	}

	updated, err := m2.UpdateAutoUpgrade(ctx)
	if err != nil {
		t.Fatalf("UpdateAutoUpgrade (sweep B): %v", err)
	}
	if locks != 2 || upgraded.InstallPath == "" || upgraded.InstallPath == first.InstallPath {
		t.Fatalf("setup: sweep A did not upgrade between B's listing and B's lock: locks=%d entry=%+v", locks, upgraded)
	}
	if len(updated) != 0 {
		t.Fatalf("sweep B reported %+v as updated; sweep A made that upgrade", updated)
	}

	reg, err := LoadRegistry(m1.registryPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := reg.Plugins["widget@acme"][0].GitCommitSha; got != upgraded.GitCommitSha {
		t.Fatalf("registry sha = %q, want sweep A's %q", got, upgraded.GitCommitSha)
	}
}

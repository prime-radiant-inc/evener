package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

// makeMarketplaceRepo builds a git repo containing a .claude-plugin/marketplace.json
// naming one plugin, and returns its path.
func makeMarketplaceRepo(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mkt-"+name)
	mj := `{"name":"` + name + `","owner":{"name":"o"},"plugins":[` +
		`{"name":"widget","description":"a widget","source":"./plugins/widget"}]}`
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, dir, "README.md", "mkt") // also commits marketplace.json via `git add .`
	return dir
}

// skipWithoutGit skips the test when git is unavailable on PATH.
func skipWithoutGit(t *testing.T) {
	t.Helper()
	if !gitAvailable() {
		t.Skip("git not available")
	}
}

// newManagerCtx returns a Manager over a fresh temp dir plus a background context.
func newManagerCtx(t *testing.T) (*Manager, context.Context) {
	t.Helper()
	return NewManager(t.TempDir()), context.Background()
}

// mustAddMarketplace registers a marketplace or fails the test with the
// package-standard AddMarketplace fatal.
func mustAddMarketplace(ctx context.Context, t *testing.T, m *Manager, name string, src Source) {
	t.Helper()
	if _, err := m.AddMarketplace(ctx, name, src); err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
}

func TestAddListRemoveMarketplace(t *testing.T) {
	skipWithoutGit(t)
	src := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())

	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: src})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if ref.InstallLocation == "" {
		t.Fatal("empty InstallLocation")
	}

	list, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	if _, ok := list["acme"]; !ok {
		t.Fatalf("marketplace 'acme' not listed: %v", list)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	list, _ = m.ListMarketplaces(context.Background())
	if _, ok := list["acme"]; ok {
		t.Fatal("marketplace still present after remove")
	}
	if _, err := os.Stat(m.marketplaceDir("acme")); !os.IsNotExist(err) {
		t.Fatal("clone dir not deleted after remove")
	}
}

// An add naming an already-registered marketplace must refuse, not replace the
// entry in place: installed <plugin>@<marketplace> keys would keep their names
// while pointing at a different catalog, and the add form would toast success
// on an overwrite (#1047).
func TestAddMarketplace_RefusesATakenExplicitName(t *testing.T) {
	m, ctx := newManagerCtx(t)
	first := makeDirectoryMarketplace(t, "acme", "widget")
	second := makeDirectoryMarketplace(t, "acme", "gadget")
	mustAddMarketplace(ctx, t, m, "acme", Source{Kind: SourceDirectory, Path: first})

	_, err := m.AddMarketplace(ctx, "acme", Source{Kind: SourceDirectory, Path: second})
	if !errors.Is(err, ErrMarketplaceExists) {
		t.Fatalf("error = %v, want ErrMarketplaceExists", err)
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ref := list["acme"]; ref.InstallLocation != first {
		t.Fatalf("listing after refused add = %+v, want the first directory %q", ref, first)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("the refused source was disturbed: %v", err)
	}
}

// A name the catalog supplies is only known after the fetch, so the refusal
// happens before the clone is installed rather than before the fetch.
func TestAddMarketplace_RefusesATakenCatalogName(t *testing.T) {
	m, ctx := newManagerCtx(t)
	first := makeDirectoryMarketplace(t, "acme", "widget")
	second := makeDirectoryMarketplace(t, "acme", "gadget")
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: first})

	_, err := m.AddMarketplace(ctx, "", Source{Kind: SourceDirectory, Path: second})
	if !errors.Is(err, ErrMarketplaceExists) {
		t.Fatalf("error = %v, want ErrMarketplaceExists", err)
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ref := list["acme"]; ref.InstallLocation != first {
		t.Fatalf("listing after refused add = %+v, want the first directory %q", ref, first)
	}
}

// The catalog-name refusal is tested again with a git source, where the fetch
// writes a staging clone before the name is known: the refusal must remove
// that staging clone and leave the first registration's clone alone.
func TestAddMarketplace_RefusesATakenCatalogNameBeforeInstallingTheClone(t *testing.T) {
	skipWithoutGit(t)
	first := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	second := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: first})

	_, err := m.AddMarketplace(ctx, "", Source{Kind: SourceURL, URL: second})
	if !errors.Is(err, ErrMarketplaceExists) {
		t.Fatalf("error = %v, want ErrMarketplaceExists", err)
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ref := list["acme"]; ref.Source.URL != first {
		t.Fatalf("listing after refused add = %+v, want the first source %q", ref, first)
	}
	if _, err := os.Stat(m.marketplaceDir(stagingCloneName)); !os.IsNotExist(err) {
		t.Fatalf("a refused add left its staging clone behind: %v", err)
	}
	cat, err := m.Browse(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].Name != "widget" {
		t.Fatalf("catalog after refused add = %+v, want the first source's widget", cat.Plugins)
	}
}

// ReplaceMarketplace is the explicit re-source path; it must actually install
// the new source and record it, not merely fail like the refusing add path.
func TestReplaceMarketplace_ResourcesATakenName(t *testing.T) {
	m, ctx := newManagerCtx(t)
	first := makeDirectoryMarketplace(t, "acme", "widget")
	second := makeDirectoryMarketplace(t, "acme", "gadget")
	mustAddMarketplace(ctx, t, m, "acme", Source{Kind: SourceDirectory, Path: first})

	ref, err := m.ReplaceMarketplace(ctx, "acme", Source{Kind: SourceDirectory, Path: second})
	if err != nil {
		t.Fatalf("ReplaceMarketplace: %v", err)
	}
	if ref.InstallLocation != second {
		t.Fatalf("InstallLocation = %q, want the new directory %q", ref.InstallLocation, second)
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := list["acme"].Source.Path; got != second {
		t.Fatalf("recorded source = %q, want %q", got, second)
	}
}

// A git-backed marketplace replaced by a directory source has no clone left
// to serve or refresh, so the explicit replace must sweep it instead of
// orphaning a directory nothing else removes (#1047).
func TestReplaceMarketplace_ToDirectoryDropsTheOldClone(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repo})
	clone := m.marketplaceDir("acme")
	if _, err := os.Stat(clone); err != nil {
		t.Fatalf("the git source's clone is missing: %v", err)
	}
	dir := makeDirectoryMarketplace(t, "acme", "gadget")

	ref, err := m.ReplaceMarketplace(ctx, "acme", Source{Kind: SourceDirectory, Path: dir})
	if err != nil {
		t.Fatalf("ReplaceMarketplace: %v", err)
	}
	if ref.InstallLocation != dir {
		t.Fatalf("InstallLocation = %q, want the new directory %q", ref.InstallLocation, dir)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("the old git clone outlived a directory re-source: %v", err)
	}
	cat, err := m.Browse(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].Name != "gadget" {
		t.Fatalf("catalog after replace = %+v, want gadget", cat.Plugins)
	}
}

// A replacement swaps the clone aside and deletes it. Another marketplace may
// still record a legacy directory source inside that clone, which the swap
// would destroy; the replacement must refuse before touching it.
func TestReplaceMarketplace_RefusesToOverwriteAnotherMarketplacesSource(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(clone, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("beta source"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := makeMarketplaceRepo(t, "acme")
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.ReplaceMarketplace(context.Background(), "acme", Source{Kind: SourceURL, URL: repo}); err == nil {
		t.Fatal("expected the replacement to refuse a clone another marketplace sources")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the replacement overwrote another marketplace's source: %v", err)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ref := mk["beta"]; ref.Source.Path != clone {
		t.Fatalf("beta's source after the refused replacement = %+v, want %q", ref.Source, clone)
	}
}

func TestAddMarketplace_GitSubdirBrowse(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "monorepo")
	if err := os.MkdirAll(filepath.Join(repo, "mkt", ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "mkt", ".claude-plugin", "marketplace.json"),
		[]byte(`{"name":"acme","owner":{"name":"o"},"plugins":[{"name":"widget","source":"./plugins/widget"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, repo, "README.md", "root") // commits everything incl. mkt/

	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceGitSubdir, URL: repo, Path: "mkt"}); err != nil {
		t.Fatalf("AddMarketplace git-subdir: %v", err)
	}
	cat, err := m.Browse(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Browse git-subdir marketplace: %v", err)
	}
	if cat.Name != "acme" || len(cat.Plugins) != 1 {
		t.Fatalf("catalog = %+v", cat)
	}
}

func TestAddMarketplace_RejectsTraversalName(t *testing.T) {
	skipWithoutGit(t)
	repo := filepath.Join(t.TempDir(), "evilmkt")
	if err := os.MkdirAll(filepath.Join(repo, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// marketplace.json whose name escapes the store
	if err := os.WriteFile(filepath.Join(repo, ".claude-plugin", "marketplace.json"),
		[]byte(`{"name":"../../evil","owner":{"name":"o"},"plugins":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, repo, "README.md", "x")

	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo}); err == nil {
		t.Fatal("AddMarketplace accepted a traversing marketplace name")
	}
}

// The add path takes its name from the marketplace.json it just read when the
// caller gave none, so an untrusted catalog gets to name itself. A marketplace
// registered as .staging would have its clone swept by the next add as that
// add's own scratch directory, and one carrying an '@' would key its installs
// where no lookup splitting at the last '@' can find them.
func TestAddMarketplace_RefusesTheScratchNamesAndAt(t *testing.T) {
	refused := []struct{ name, want string }{
		{stagingCloneName, "scratch"},
		{asideCloneName, "scratch"},
		{"acme@corp", "'@'"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			dir := makeDirectoryMarketplace(t, tc.name, "widget")
			m := NewManager(t.TempDir())

			_, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceDirectory, Path: dir})
			if !errors.Is(err, ErrInvalidName) {
				t.Fatalf("adding a marketplace named %q = %v, want ErrInvalidName", tc.name, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name the rule (%q)", err, tc.want)
			}
			if got := readStoreFileIfAny(m.marketplacesFile()); got != "" {
				t.Fatalf("%s was written by a refused add:\n%s", marketplacesFileName, got)
			}
			if _, err := os.Stat(m.marketplaceDir(tc.name)); err == nil {
				t.Fatalf("a directory appeared under %q", tc.name)
			}
		})
	}
}

func TestRemoveMarketplace_DirectorySourceKeepsContents(t *testing.T) {
	skipWithoutGit(t)
	dir := makeMarketplaceRepo(t, "local")
	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceDirectory, Path: dir}); err != nil {
		t.Fatalf("AddMarketplace directory: %v", err)
	}
	if err := m.RemoveMarketplace(context.Background(), "local"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "marketplace.json")); err != nil {
		t.Fatalf("directory source contents deleted on remove: %v", err)
	}
}

func TestRefreshMarketplace_ClonesUnfetchedSeed(t *testing.T) {
	skipWithoutGit(t)
	mktRepo := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: mktRepo}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("refresh unfetched seed: %v", err)
	}
	mk, _ := m.ListMarketplaces(context.Background())
	if mk["acme"].InstallLocation == "" {
		t.Fatal("refresh did not clone the unfetched seed")
	}
}

// TestRefreshMarketplace_RecoversWedgedCloneByStagedReclone pins the
// self-heal path: when git pull fails in the persistent clone (here wedged
// exactly the way a SIGKILLed git wedges it — a stale .git/index.lock),
// refresh falls back to a staged reclone and recovers instead of failing
// forever until the marketplace is removed and re-added.
func TestRefreshMarketplace_RecoversWedgedCloneByStagedReclone(t *testing.T) {
	skipWithoutGit(t)
	src := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: src})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	// Upstream gains a commit, so a refresh must move the index (and would
	// visibly pull new content).
	advanceGitRepo(t, src, "README.md", "new upstream content")
	// Wedge the clone: a stale lock makes every pull fail.
	if err := os.WriteFile(filepath.Join(ref.InstallLocation, ".git", "index.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("refresh did not self-heal a wedged clone: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ref.InstallLocation, "README.md")); err != nil || string(b) != "new upstream content" {
		t.Fatalf("recovered clone lacks fresh upstream content: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(ref.InstallLocation, ".git", "index.lock")); !os.IsNotExist(err) {
		t.Fatalf("stale index.lock survived the reclone: %v", err)
	}
	for _, leftover := range []string{".staging", ".old"} {
		if _, err := os.Stat(m.marketplaceDir(leftover)); !os.IsNotExist(err) {
			t.Fatalf("reclone left %s behind: %v", leftover, err)
		}
	}
}

// TestRefreshMarketplace_FailedRecloneLeavesCloneUntouched pins the safety
// constraint of the staged reclone: if the fresh clone cannot be downloaded,
// the existing (possibly wedged) clone is left exactly as it was — never
// wiped — and the error reports both failures loudly.
func TestRefreshMarketplace_FailedRecloneLeavesCloneUntouched(t *testing.T) {
	m := NewManager(t.TempDir())
	installLoc := m.marketplaceDir("acme")
	if err := os.MkdirAll(installLoc, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(installLoc, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("still here"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := time.Unix(1000, 0).UTC()
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"},
		InstallLocation: installLoc,
		LastUpdated:     before,
	}}); err != nil {
		t.Fatal(err)
	}
	origPull, origClone := marketplaceGitPull, marketplaceGitClone
	t.Cleanup(func() { marketplaceGitPull, marketplaceGitClone = origPull, origClone })
	marketplaceGitPull = func(context.Context, string) error { return errors.New("pull wedged") }
	marketplaceGitClone = func(context.Context, string, string, string, string) error { return errors.New("network down") }

	err := m.RefreshMarketplace(context.Background(), "acme")
	if err == nil {
		t.Fatal("refresh succeeded; want loud error when pull and reclone both fail")
	}
	if !strings.Contains(err.Error(), "pull wedged") || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("err = %v, want both the pull and reclone failures reported", err)
	}
	b, readErr := os.ReadFile(sentinel)
	if readErr != nil || string(b) != "still here" {
		t.Fatalf("old clone touched by failed reclone: %q, %v", b, readErr)
	}
	if _, err := os.Stat(m.marketplaceDir(".staging")); !os.IsNotExist(err) {
		t.Fatalf("failed reclone left .staging behind: %v", err)
	}
	mk, _ := m.ListMarketplaces(context.Background())
	if !mk["acme"].LastUpdated.Equal(before) {
		t.Fatalf("LastUpdated advanced on failed refresh: %v", mk["acme"].LastUpdated)
	}
}

// makeMarketplaceRepoWithPlugin builds a git repo whose marketplace.json is
// named name and lists one installable plugin at ./plugins/<plugin>.
func makeMarketplaceRepoWithPlugin(t *testing.T, name, plugin string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mkt-"+name+"-"+plugin)
	mj := `{"name":"` + name + `","owner":{"name":"o"},"plugins":[{"name":"` + plugin + `","source":"./plugins/` + plugin + `"}]}`
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(dir, "plugins", plugin), plugin, nil)
	makeGitRepo(t, dir, "README.md", "mkt")
	return dir
}

// makeDirectoryMarketplace builds a directory-source marketplace (no git)
// named name with one installable plugin.
func makeDirectoryMarketplace(t *testing.T, name, plugin string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "dir-"+name)
	mj := `{"name":"` + name + `","owner":{"name":"o"},"plugins":[{"name":"` + plugin + `","source":"./plugins/` + plugin + `"}]}`
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	writePlugin(t, filepath.Join(dir, "plugins", plugin), plugin, nil)
	return dir
}

func TestEditMarketplace_RenameMovesCloneAndRekeysRegistry(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	entry, err := m.Install(ctx, "widget", name)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	// LastUpdated is a fetch-freshness stamp and a rename fetches nothing; the
	// fixed clock makes any bump unmistakable.
	before, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m.Now = func() time.Time { return time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC) }

	ref, err := m.EditMarketplace(ctx, name, "acme2", nil)
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if !ref.LastUpdated.Equal(before[name].LastUpdated) {
		t.Fatalf("a pure rename advanced LastUpdated: %v → %v", before[name].LastUpdated, ref.LastUpdated)
	}
	if ref.InstallLocation != m.marketplaceDir("acme2") {
		t.Fatalf("InstallLocation = %q, want %q", ref.InstallLocation, m.marketplaceDir("acme2"))
	}
	if _, err := os.Stat(m.marketplaceDir("acme2")); err != nil {
		t.Fatalf("renamed clone missing: %v", err)
	}
	if _, err := os.Stat(m.marketplaceDir(name)); !os.IsNotExist(err) {
		t.Fatal("old clone directory survived the rename")
	}
	list, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := list["acme2"]; !ok {
		t.Fatalf("acme2 not registered: %v", list)
	}
	if _, ok := list[name]; ok {
		t.Fatal("the old name is still registered")
	}
	reg, err := m.loadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	entries, ok := reg.Plugins[registryKey("widget", "acme2")]
	if !ok || len(entries) != 1 {
		t.Fatalf("registry not re-keyed: %v", reg.Plugins)
	}
	if _, still := reg.Plugins[registryKey("widget", name)]; still {
		t.Fatal("the old registry key survived")
	}
	if entries[0].InstallPath != entry.InstallPath {
		t.Fatalf("InstallPath changed: %q, want %q", entries[0].InstallPath, entry.InstallPath)
	}
	if _, err := os.Stat(entries[0].InstallPath); err != nil {
		t.Fatalf("the re-keyed install path does not exist: %v", err)
	}
	items, err := m.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Plugin != "widget" || items[0].Marketplace != "acme2" {
		t.Fatalf("List = %+v", items)
	}
	cat, err := m.Browse(ctx, "acme2")
	if err != nil || len(cat.Plugins) != 1 {
		t.Fatalf("Browse acme2 = %+v, %v", cat, err)
	}
}

func TestEditMarketplace_RenameMovesACloneTheEntryDoesNotRecord(t *testing.T) {
	m, ctx := newManagerCtx(t)
	// The shape a fetch killed mid-clone leaves: a git source recorded without
	// an install location, and a directory at the canonical path anyway,
	// because the fetch cleared and refilled it before it was killed.
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
	}}); err != nil {
		t.Fatal(err)
	}
	partial := m.marketplaceDir("acme")
	if err := os.MkdirAll(partial, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "keepme"), []byte("the partial clone's"), 0o644); err != nil {
		t.Fatal(err)
	}

	ref, err := m.EditMarketplace(ctx, "acme", "acme2", nil)
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("a directory survived under the old name %s: %v", partial, err)
	}
	if _, err := os.Stat(filepath.Join(m.marketplaceDir("acme2"), "keepme")); err != nil {
		t.Fatalf("the clone did not move with the rename: %v", err)
	}
	if ref.InstallLocation != "" {
		t.Fatalf("InstallLocation = %q, want an unfetched entry to stay unfetched", ref.InstallLocation)
	}
	list, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	recorded, ok := list["acme2"]
	if !ok {
		t.Fatalf("acme2 is not recorded: %v", list)
	}
	if recorded.InstallLocation != "" {
		t.Fatalf("recorded InstallLocation = %q, want an unfetched entry to stay unfetched", recorded.InstallLocation)
	}
}

// A recorded install location is where the marketplace's clone is, and a
// rename moves the clone it names. With no clone to move — the user deleted
// it — the entry comes away unfetched, so the next fetch clones under the new
// name, rather than recording a path nothing is at.
func TestEditMarketplace_RenameUnfetchesAnEntryWhoseCloneIsGone(t *testing.T) {
	m, ctx := newManagerCtx(t)
	clone := plantCatalog(t, m.marketplaceDir("acme"))
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
		InstallLocation: clone,
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(clone); err != nil {
		t.Fatal(err)
	}

	ref, err := m.EditMarketplace(ctx, "acme", "acme2", nil)
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if ref.InstallLocation != "" {
		t.Fatalf("InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}

	origClone := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = origClone })
	marketplaceGitClone = func(_ context.Context, _, dest, _, _ string) error {
		plantCatalog(t, dest)
		return nil
	}
	if err := m.RefreshMarketplace(ctx, "acme2"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("acme2"), ".claude-plugin", "marketplace.json"))
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	if want := m.marketplaceDir("acme2"); mk["acme2"].InstallLocation != want {
		t.Fatalf("InstallLocation after the refresh = %q, want the clone at %q", mk["acme2"].InstallLocation, want)
	}
}

// A clone that fails partway leaves whatever it downloaded at the canonical
// path, because the fetch clears that directory before it starts. Nothing
// records the directory — the entry comes away unfetched — so the failed fetch
// has to take it away itself, the same discipline AddMarketplace applies to its
// staging directory. Both never-fetched fetch paths owe it: Browse's lazy clone
// and a refresh of a seeded pointer.
func TestFailedFetch_LeavesNoPartialClone(t *testing.T) {
	ctx := context.Background()
	origClone := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = origClone })

	// A clone that fails the way a broken download does: it puts a directory
	// and a file there, then reports the failure.
	marketplaceGitClone = func(_ context.Context, _, dest, _, _ string) error {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dest, "partial"), []byte("half a clone"), 0o644); err != nil {
			return err
		}
		return errors.New("network down")
	}

	seeded := Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}}}
	tests := []struct {
		name  string
		fetch func(m *Manager) error
	}{
		{"browse", func(m *Manager) error { _, err := m.Browse(ctx, "acme"); return err }},
		{"refresh", func(m *Manager) error { return m.RefreshMarketplace(ctx, "acme") }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			if err := m.saveMarketplaces(seeded); err != nil {
				t.Fatal(err)
			}

			if err := test.fetch(m); err == nil {
				t.Fatal("a failed clone was reported as success")
			}
			mustNotExist(t, m.marketplaceDir("acme"))
			mk, err := m.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			if got := mk["acme"]; got != seeded["acme"] {
				t.Fatalf("entry = %+v, want it unchanged at %+v", got, seeded["acme"])
			}
		})
	}
}

// A marketplace takes its name from the caller or, failing that, from its
// catalog; one that has neither is refused and nothing is recorded.
func TestAddMarketplace_ACatalogWithNoNameNeedsOneFromTheCaller(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"), `{"owner":{"name":"o"},"plugins":[]}`)
	src := Source{Kind: SourceDirectory, Path: dir}
	m, ctx := newManagerCtx(t)

	if _, err := m.AddMarketplace(ctx, "", src); err == nil {
		t.Fatal("a marketplace with no name from either side was added")
	}
	if mk, err := m.ListMarketplaces(ctx); err != nil || len(mk) != 0 {
		t.Fatalf("ListMarketplaces = %v, %v; want nothing recorded", mk, err)
	}
	if _, err := m.AddMarketplace(ctx, "given", src); err != nil {
		t.Fatalf("AddMarketplace with a given name: %v", err)
	}
	if mk, err := m.ListMarketplaces(ctx); err != nil || len(mk) != 1 || mk["given"].Source.Path != dir {
		t.Fatalf("ListMarketplaces = %v, %v; want the marketplace under its given name", mk, err)
	}
}

// A marketplace whose clone fails to arrive registers nothing and leaves no
// staging clone, for every kind of git source.
func TestAddMarketplace_AFailedFetchRegistersNothingAndLeavesNoStaging(t *testing.T) {
	skipWithoutGit(t)
	missing := filepath.Join(t.TempDir(), "missing")
	for name, src := range map[string]Source{
		"url":        {Kind: SourceURL, URL: missing},
		"git-subdir": {Kind: SourceGitSubdir, URL: missing, Path: "catalog"},
	} {
		t.Run(name, func(t *testing.T) {
			m, ctx := newManagerCtx(t)
			if _, err := m.AddMarketplace(ctx, "acme", src); err == nil {
				t.Fatal("a marketplace that could not be fetched was added")
			}
			if mk, err := m.ListMarketplaces(ctx); err != nil || len(mk) != 0 {
				t.Fatalf("ListMarketplaces = %v, %v; want nothing recorded", mk, err)
			}
			mustNotExist(t, m.marketplaceDir(stagingCloneName))
			mustNotExist(t, m.marketplaceDir("acme"))
		})
	}
}

// A fetched clone that cannot be moved into its place registers nothing and
// leaves neither the clone nor the staging directory behind.
func TestAddMarketplace_AClonePlacementThatFailsRegistersNothing(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "acme")
	m, ctx := newManagerCtx(t)
	m.Stderr = io.Discard
	origRename := marketplaceRename
	t.Cleanup(func() { marketplaceRename = origRename }) // package-wide seam: keep this test serial.
	marketplaceRename = func(string, string) error { return errors.New("rename refused") }

	if _, err := m.AddMarketplace(ctx, "", Source{Kind: SourceURL, URL: repo}); err == nil {
		t.Fatal("a marketplace whose clone could not be placed was added")
	}
	if mk, err := m.ListMarketplaces(ctx); err != nil || len(mk) != 0 {
		t.Fatalf("ListMarketplaces = %v, %v; want nothing recorded", mk, err)
	}
	mustNotExist(t, m.marketplaceDir(stagingCloneName))
	mustNotExist(t, m.marketplaceDir("acme"))
}

// A marketplaces file that exists but cannot be read is a failure, never an
// empty store that the next save would write over.
func TestMarketplaceOperations_RefuseAMarketplacesFileTheyCannotRead(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	for _, test := range []struct {
		name string
		run  func(ctx context.Context, m *Manager) error
	}{
		{"ListMarketplaces", func(ctx context.Context, m *Manager) error { _, err := m.ListMarketplaces(ctx); return err }},
		{"AddMarketplace", func(ctx context.Context, m *Manager) error {
			_, err := m.AddMarketplace(ctx, "", Source{Kind: SourceDirectory, Path: dir})
			return err
		}},
		{"RemoveMarketplace", func(ctx context.Context, m *Manager) error { return m.RemoveMarketplace(ctx, "acme") }},
		{"RefreshMarketplace", func(ctx context.Context, m *Manager) error { return m.RefreshMarketplace(ctx, "acme") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			m, ctx := newManagerCtx(t)
			m.Stderr = io.Discard
			// A directory where the file belongs: reading it fails, and the
			// failure is not "absent".
			if err := os.MkdirAll(m.marketplacesFile(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := test.run(ctx, m); err == nil {
				t.Fatal("the operation succeeded over a marketplaces file it could not read")
			}
			if info, err := os.Stat(m.marketplacesFile()); err != nil || !info.IsDir() {
				t.Fatalf("the unreadable marketplaces file was replaced: %v, %v", info, err)
			}
		})
	}
}

// A marketplaces file holding JSON null is an empty store like any other: it
// lists as empty and takes a new marketplace.
func TestMarketplaces_AFileHoldingNullIsAnEmptyStore(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	m, ctx := newManagerCtx(t)
	if err := os.MkdirAll(m.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.marketplacesFile(), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(ctx)
	if err != nil || mk == nil || len(mk) != 0 {
		t.Fatalf("ListMarketplaces = %#v, %v; want an empty, non-nil store", mk, err)
	}
	if _, err := m.AddMarketplace(ctx, "", Source{Kind: SourceDirectory, Path: dir}); err != nil {
		t.Fatalf("AddMarketplace into the null store: %v", err)
	}
	if mk, err := m.ListMarketplaces(ctx); err != nil || len(mk) != 1 {
		t.Fatalf("ListMarketplaces = %v, %v; want the added marketplace", mk, err)
	}
}

// Refreshing a marketplace that is not registered says so.
func TestRefreshMarketplace_ReportsAnUnregisteredMarketplace(t *testing.T) {
	m, ctx := newManagerCtx(t)
	if err := m.RefreshMarketplace(ctx, "nowhere"); !errors.Is(err, ErrMarketplaceNotFound) {
		t.Fatalf("RefreshMarketplace = %v, want ErrMarketplaceNotFound", err)
	}
}

func TestEditMarketplace_DirectorySourceRenameKeepsThePath(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	ref, err := m.EditMarketplace(ctx, "acme", "beta", nil)
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if ref.InstallLocation != dir {
		t.Fatalf("a directory source is referenced in place; InstallLocation = %q", ref.InstallLocation)
	}
	reg, _ := m.loadRegistry()
	entries, ok := reg.Plugins[registryKey("widget", "beta")]
	if !ok || len(entries) != 1 {
		t.Fatalf("registry not re-keyed: %v", reg.Plugins)
	}
	if _, err := os.Stat(entries[0].InstallPath); err != nil {
		t.Fatalf("install path after rename: %v", err)
	}
}

func TestEditMarketplace_ResourceSwapsTheClone(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	stamp := time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return stamp }
	ref, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if ref.Source.URL != repoB {
		t.Fatalf("Source = %+v, want repoB", ref.Source)
	}
	if !ref.LastUpdated.Equal(stamp) {
		t.Fatalf("a re-source did not advance LastUpdated: %v, want %v", ref.LastUpdated, stamp)
	}
	cat, err := m.Browse(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].Name != "gadget" {
		t.Fatalf("catalog after re-source = %+v, want gadget", cat.Plugins)
	}
	// The old clone outlives the swap only as long as a failure could still
	// need it back; a committed edit sweeps it with the staging dir.
	for _, leftover := range []string{".staging", ".old"} {
		if _, err := os.Stat(m.marketplaceDir(leftover)); !os.IsNotExist(err) {
			t.Fatalf("%s directory survived a successful re-source", leftover)
		}
	}
}

// That sweep of the aside copy is best-effort, so a failed one strands a
// directory under the fixed .old name the NEXT swap has to move the current
// clone to — and a rename onto a non-empty directory fails, which would leave
// the marketplace unable to re-source until someone deleted it by hand. The
// name is the swap's own scratch, so whatever sits there is residue.
func TestEditMarketplace_ResourceClearsAStaleAsideDirectory(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	stale := m.marketplaceDir(asideCloneName)
	if err := os.MkdirAll(filepath.Join(stale, "residue"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB}); err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	cat, err := m.Browse(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].Name != "gadget" {
		t.Fatalf("catalog after re-source = %+v, want gadget", cat.Plugins)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("%s survived the re-source: %v", asideCloneName, err)
	}
}

// A re-source's swap renames the old clone aside before it installs the fresh
// one. When the install rename fails and the swap's own attempt to put the old
// clone back fails too, the swap hands the aside path back with its error so
// the edit's undo can try the restore again. Here that first restore is
// refused and the retry succeeds, so the old clone must end up back at the
// install location rather than stranded under .old with nothing recording it.
func TestEditMarketplace_RetriesTheAsideRestoreAfterADoubleFault(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	before := readStoreFile(t, m.marketplacesFile())

	dest := m.marketplaceDir("acme")
	aside := m.marketplaceDir(asideCloneName)
	orig := marketplaceRename
	t.Cleanup(func() { marketplaceRename = orig })
	restores := 0
	marketplaceRename = func(from, to string) error {
		switch {
		case to == dest && from != aside:
			// Installing the freshly-fetched clone fails after the aside move.
			return errors.New("permission denied")
		case from == aside:
			// The swap's own restore is refused; the caller's retry succeeds.
			restores++
			if restores == 1 {
				return errors.New("permission denied")
			}
		}
		return orig(from, to)
	}

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	marketplaceRename = orig
	if err == nil {
		t.Fatal("expected the re-source's swap to fail")
	}
	// The undo put the old clone back, so the store is not left between names:
	// the failure must read as a plain edit failure, not a failed rollback.
	if errors.Is(err, errRenameRollbackIncomplete) {
		t.Fatalf("err = %v, want no rollback-incomplete marker once the undo restored the clone", err)
	}
	if strings.Contains(err.Error(), dest) || strings.Contains(err.Error(), aside) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	// The failed swap must not strand the old clone: the undo retried the
	// restore, so the recorded source's clone is back and .old is gone.
	if _, statErr := os.Stat(filepath.Join(dest, "plugins", "widget")); statErr != nil {
		t.Fatalf("the old clone was not restored to %s: %v", dest, statErr)
	}
	if _, statErr := os.Stat(aside); !os.IsNotExist(statErr) {
		t.Fatalf("%s survived the failed swap: %v", aside, statErr)
	}
	if after := readStoreFile(t, m.marketplacesFile()); after != before {
		t.Fatalf("known_marketplaces.json changed after a failed re-source:\n%s", after)
	}
}

func TestEditMarketplace_RenameAndResourceTogether(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	ref, err := m.EditMarketplace(ctx, "acme", "beta", &Source{Kind: SourceURL, URL: repoB})
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if ref.InstallLocation != m.marketplaceDir("beta") || ref.Source.URL != repoB {
		t.Fatalf("ref = %+v", ref)
	}
	list, _ := m.ListMarketplaces(context.Background())
	if _, ok := list["beta"]; !ok || len(list) != 1 {
		t.Fatalf("list = %v", list)
	}
	cat, err := m.Browse(ctx, "beta")
	if err != nil || len(cat.Plugins) != 1 || cat.Plugins[0].Name != "gadget" {
		t.Fatalf("Browse beta = %+v, %v", cat, err)
	}
	reg, _ := m.loadRegistry()
	entries, ok := reg.Plugins[registryKey("widget", "beta")]
	if !ok || len(entries) != 1 {
		t.Fatalf("registry = %v", reg.Plugins)
	}
	if _, err := os.Stat(entries[0].InstallPath); err != nil {
		t.Fatalf("the installed plugin is unaffected by a re-source, but its path is gone: %v", err)
	}
}

// A re-source from git to a directory is the one edit that deletes a directory
// after the files are saved — the clone the directory source makes redundant.
// Renaming in the same call moves that clone first, so the removal has to name
// the new name; naming the old one would leave the clone behind, and naming the
// directory source would destroy the marketplace itself.
func TestEditMarketplace_ResourceToDirectoryDropsTheRenamedClone(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	dir := makeDirectoryMarketplace(t, "beta", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}

	ref, err := m.EditMarketplace(ctx, name, "beta", &Source{Kind: SourceDirectory, Path: dir})
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if ref.InstallLocation != dir {
		t.Fatalf("InstallLocation = %q, want the directory source %q", ref.InstallLocation, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "marketplace.json")); err != nil {
		t.Fatalf("the directory source itself was removed: %v", err)
	}
	for _, gone := range []string{name, "beta"} {
		if _, err := os.Stat(m.marketplaceDir(gone)); !os.IsNotExist(err) {
			t.Fatalf("clone directory %s outlived the re-source: %v", m.marketplaceDir(gone), err)
		}
	}
	reg, _ := m.loadRegistry()
	entries, ok := reg.Plugins[registryKey("widget", "beta")]
	if !ok || len(entries) != 1 {
		t.Fatalf("registry not re-keyed: %v", reg.Plugins)
	}
	if _, err := os.Stat(entries[0].InstallPath); err != nil {
		t.Fatalf("the installed plugin lives under the cache, not the clone, but its path is gone: %v", err)
	}
	cat, err := m.Browse(ctx, "beta")
	if err != nil || len(cat.Plugins) != 1 || cat.Plugins[0].Name != "gadget" {
		t.Fatalf("Browse beta = %+v, %v", cat, err)
	}
}

// strandCloneAfterDirectoryResource re-sources the named git marketplace to a
// directory source with the after-save removal of its now-redundant clone made
// to fail, so the clone is left under <marketplaces>/<name> exactly as a failed
// best-effort removal strands it. It returns that stranded path.
func strandCloneAfterDirectoryResource(t *testing.T, m *Manager, name, dir string) string {
	t.Helper()
	clone := m.marketplaceDir(name)
	origRemoveAll := marketplaceRemoveAll
	t.Cleanup(func() { marketplaceRemoveAll = origRemoveAll })
	marketplaceRemoveAll = func(path string) error {
		if path == clone {
			return errors.New("injected removal failure")
		}
		return origRemoveAll(path)
	}
	if _, err := m.EditMarketplace(context.Background(), name, "", &Source{Kind: SourceDirectory, Path: dir}); err != nil {
		t.Fatalf("EditMarketplace to directory: %v", err)
	}
	marketplaceRemoveAll = origRemoveAll
	if _, err := os.Stat(clone); err != nil {
		t.Fatalf("the injected removal failure did not strand the clone at %s: %v", clone, err)
	}
	return clone
}

// A directory source's install location is its own path, never the store's
// clone directory, so a directory under <marketplaces>/<name> can only be a
// stale clone — here the one a git->directory re-source failed to remove.
// RemoveMarketplace must sweep it whatever the recorded kind, or it outlives the
// marketplace and blocks the name for a later rename.
func TestRemoveMarketplace_SweepsAStrandedCloneUnderADirectorySource(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	dir := makeDirectoryMarketplace(t, "local", "gadget")
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	clone := strandCloneAfterDirectoryResource(t, m, name, dir)

	if err := m.RemoveMarketplace(context.Background(), name); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("the stranded clone %s outlived the marketplace: %v", clone, err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "marketplace.json")); err != nil {
		t.Fatalf("the directory source itself was removed: %v", err)
	}
}

// The same stale clone blocks a rename: leaving it under the old name means
// refuseLeftoversUnder reports it as a removed marketplace's residue, so the
// freed name cannot be reused until someone deletes it by hand. Renaming a
// directory-sourced marketplace moves no clone of its own, but it must clear a
// stale one under the old name — and not park it under the new name instead.
func TestEditMarketplace_RenameSweepsAStrandedCloneUnderADirectorySource(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	dir := makeDirectoryMarketplace(t, "local", "gadget")
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	clone := strandCloneAfterDirectoryResource(t, m, name, dir)

	ref, err := m.EditMarketplace(context.Background(), name, "beta", nil)
	if err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if ref.Source.Kind != SourceDirectory || ref.InstallLocation != dir {
		t.Fatalf("rename changed the directory source: %+v", ref)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("the stranded clone %s outlived the rename: %v", clone, err)
	}
	if _, err := os.Stat(m.marketplaceDir("beta")); !os.IsNotExist(err) {
		t.Fatalf("the stale clone was parked under the new name: %v", err)
	}
	// The old name is free again, not refused as a removed marketplace's residue.
	if _, err := m.EditMarketplace(context.Background(), "beta", name, nil); err != nil {
		t.Fatalf("renaming back onto the freed name: %v", err)
	}
}

// seedLegacyInStoreDirectorySource writes a directory-source record whose path
// is the marketplace's own canonical clone directory — a store the current
// refuseSourceInStore would never write, but a pre-rule or hand-seeded store
// can hold. It returns a sentinel inside that directory so a caller can tell
// whether the live source survived.
func seedLegacyInStoreDirectorySource(t *testing.T, m *Manager, name string) string {
	t.Helper()
	clone := m.marketplaceDir(name)
	if err := os.MkdirAll(filepath.Join(clone, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(clone, ".claude-plugin", "marketplace.json")
	if err := os.WriteFile(sentinel, []byte(`{"name":"`+name+`","owner":{"name":"o"},"plugins":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{name: {
		Source:          Source{Kind: SourceDirectory, Path: clone},
		InstallLocation: clone,
	}}); err != nil {
		t.Fatal(err)
	}
	return sentinel
}

// The store refuses a directory source inside itself today, so a directory at
// <marketplaces>/<name> is normally residue. A record written before that rule
// (or seeded by hand) can still name the clone path as its source, and then the
// directory is the live source: RemoveMarketplace must not delete it.
func TestRemoveMarketplace_SparesADirectorySourceThatIsTheClonePath(t *testing.T) {
	m := NewManager(t.TempDir())
	sentinel := seedLegacyInStoreDirectorySource(t, m, "acme")

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the live directory source was deleted by removal: %v", err)
	}
}

// The same legacy record on the rename path: the clone path is the live source,
// so a rename must leave it in place rather than sweeping it as stale residue.
func TestEditMarketplace_RenameSparesADirectorySourceThatIsTheClonePath(t *testing.T) {
	m := NewManager(t.TempDir())
	sentinel := seedLegacyInStoreDirectorySource(t, m, "acme")

	ref, err := m.EditMarketplace(context.Background(), "acme", "beta", nil)
	if err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if ref.Source.Kind != SourceDirectory || ref.InstallLocation == "" {
		t.Fatalf("rename lost the directory source: %+v", ref)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the live directory source was deleted by the rename: %v", err)
	}
}

// seedSweepStore creates the clone directory for name and writes the given
// marketplaces file, so a test can express exactly which record (if any) names
// the clone path, or an ancestor of it, as a directory source.
func seedSweepStore(t *testing.T, m *Manager, name string, mk Marketplaces) string {
	t.Helper()
	clone := m.marketplaceDir(name)
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(clone, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("clone contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	return sentinel
}

// An ancestor directory source contains the clone but is not deleted by
// RemoveAll, so it must not protect the sweep: the stale clone still has to go,
// or the name stays blocked and cannot be reused.
func TestRemoveMarketplace_SweepsWhenADirectorySourceIsAnAncestor(t *testing.T) {
	m := NewManager(t.TempDir())
	ancestor := m.marketplacesDir()
	clone := m.marketplaceDir("acme")
	seedSweepStore(t, m, "acme", Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: ancestor},
		InstallLocation: ancestor,
	}})

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("an ancestor source over-protected the stale clone %s: %v", clone, err)
	}
}

// The rename path shares the guard: an ancestor source must not leave the stale
// clone in place there either.
func TestEditMarketplace_RenameSweepsWhenADirectorySourceIsAnAncestor(t *testing.T) {
	m := NewManager(t.TempDir())
	ancestor := m.marketplacesDir()
	clone := m.marketplaceDir("acme")
	seedSweepStore(t, m, "acme", Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: ancestor},
		InstallLocation: ancestor,
	}})

	if _, err := m.EditMarketplace(context.Background(), "acme", "beta", nil); err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("an ancestor source over-protected the stale clone %s: %v", clone, err)
	}
}

// A source recorded beneath the clone is deleted with it even when it is a
// symlink resolving outside: RemoveAll removes the link, leaving the registered
// marketplace pointing at a missing path. The guard must protect the recorded
// path itself, not only its resolved target.
func TestRemoveMarketplace_SparesASourceSymlinkedOutOfTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(clone, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: link},
		InstallLocation: link,
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the symlinked source beneath the clone was swept: %v", err)
	}
}

func TestEditMarketplace_RenameSparesASourceSymlinkedOutOfTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(clone, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: link},
		InstallLocation: link,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "beta", nil); err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the symlinked source beneath the clone was swept by the rename: %v", err)
	}
}

// The guard checks every registered marketplace's directory source, not only
// the one being swept: a hand-seeded store can record one marketplace against
// another's clone path, and removing one must not delete the other's source.
func TestRemoveMarketplace_SparesAnotherMarketplacesSourceAtTheClonePath(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("another marketplace's source at the clone path was deleted: %v", err)
	}
}

func TestEditMarketplace_RenameSparesAnotherMarketplacesSourceAtTheClonePath(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceDirectory, Path: t.TempDir()}, InstallLocation: t.TempDir()},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", nil); err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("another marketplace's source at the clone path was deleted by the rename: %v", err)
	}
}

// A git marketplace's rename moves its clone with the name, so when another
// marketplace records a directory source at that path, the move would strip the
// source out from under a live record. Refuse rather than do that, and leave the
// store untouched.
func TestEditMarketplace_RenameRefusesToMoveAnotherMarketplacesSource(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", nil); err == nil {
		t.Fatal("rename moved a clone that another marketplace records as its source")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the other marketplace's source was displaced despite the refusal: %v", err)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mk["acme"]; !ok {
		t.Fatalf("failed rename lost the marketplace: %v", mk)
	}
}

// seedPhysicalSourceBehindSymlinkedStore makes the store's marketplaces
// directory a symlink and seeds name with a directory source recorded by its
// physical path — the layout a store on a symlinked root can hold. It returns
// the physical source path and a sentinel inside it.
func seedPhysicalSourceBehindSymlinkedStore(t *testing.T, m *Manager, elsewhere, name string) (physical, sentinel string) {
	t.Helper()
	physical = filepath.Join(elsewhere, name)
	if err := os.MkdirAll(physical, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel = filepath.Join(physical, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{name: {
		Source:          Source{Kind: SourceDirectory, Path: physical},
		InstallLocation: physical,
	}}); err != nil {
		t.Fatal(err)
	}
	return physical, sentinel
}

// The clone path is routinely compared as recorded, but the store's marketplaces
// directory can itself be a symlink, and a record can name the physical path.
// The guard must resolve the clone too, or the sweep walks the symlink and
// deletes the live source behind it.
func TestRemoveMarketplace_SparesAPhysicalSourceUnderASymlinkedStore(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, marketplacesDirName)); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root)
	_, sentinel := seedPhysicalSourceBehindSymlinkedStore(t, m, elsewhere, "acme")

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the physical source behind the symlinked store was deleted: %v", err)
	}
}

func TestEditMarketplace_RenameSparesAPhysicalSourceUnderASymlinkedStore(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, marketplacesDirName)); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root)
	_, sentinel := seedPhysicalSourceBehindSymlinkedStore(t, m, elsewhere, "acme")

	if _, err := m.EditMarketplace(context.Background(), "acme", "beta", nil); err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the physical source behind the symlinked store was deleted by the rename: %v", err)
	}
}

// A source can be reached through a symlink chain that dips into the clone and
// back out: a link inside the clone points elsewhere, and the recorded source
// path is a link outside the clone pointing at that link. The final resolved
// target is outside the clone, but deleting the clone removes the hop and breaks
// the source, so the guard has to walk the links, not just resolve them.
func TestRemoveMarketplace_SparesASourceWhoseLinkPassesThroughTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(clone, "hop")
	if err := os.Symlink(t.TempDir(), hop); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "entry")
	if err := os.Symlink(hop, entry); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: entry},
		InstallLocation: entry,
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Lstat(hop); err != nil {
		t.Fatalf("the link hop inside the clone was swept: %v", err)
	}
}

func TestEditMarketplace_RenameSparesASourceWhoseLinkPassesThroughTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(clone, "hop")
	if err := os.Symlink(t.TempDir(), hop); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "entry")
	if err := os.Symlink(hop, entry); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: entry},
		InstallLocation: entry,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "beta", nil); err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if _, err := os.Lstat(hop); err != nil {
		t.Fatalf("the link hop inside the clone was swept by the rename: %v", err)
	}
}

// The link into the clone can itself be the target of a second link outside it.
// The walk has to follow each link's own target, not only the recorded path's
// components, or the second hop is never inspected and the clone is swept.
func TestRemoveMarketplace_SparesASourceThroughAChainedLinkIntoTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(clone, "hop")
	if err := os.Symlink(t.TempDir(), hop); err != nil {
		t.Fatal(err)
	}
	mid := filepath.Join(t.TempDir(), "mid")
	if err := os.Symlink(hop, mid); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "entry")
	if err := os.Symlink(mid, entry); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: entry},
		InstallLocation: entry,
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Lstat(hop); err != nil {
		t.Fatalf("the link hop inside the clone was swept through a chained link: %v", err)
	}
}

func TestEditMarketplace_RenameSparesASourceThroughAChainedLinkIntoTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	hop := filepath.Join(clone, "hop")
	if err := os.Symlink(t.TempDir(), hop); err != nil {
		t.Fatal(err)
	}
	mid := filepath.Join(t.TempDir(), "mid")
	if err := os.Symlink(hop, mid); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(t.TempDir(), "entry")
	if err := os.Symlink(mid, entry); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: entry},
		InstallLocation: entry,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "beta", nil); err != nil {
		t.Fatalf("EditMarketplace rename: %v", err)
	}
	if _, err := os.Lstat(hop); err != nil {
		t.Fatalf("the link hop inside the clone was swept through a chained link by the rename: %v", err)
	}
}

// The sweep is a no-op when the marketplace has no clone, so an unreadable
// directory source recorded by some other marketplace must not fail the whole
// removal: the guard short-circuits on the absent clone before inspecting them.
func TestRemoveMarketplace_SucceedsWithoutACloneDespiteAnUnreadableSource(t *testing.T) {
	m := NewManager(t.TempDir())
	unreadable := filepath.Join(t.TempDir(), "beta-source")
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}},
		"beta": {Source: Source{Kind: SourceDirectory, Path: unreadable}, InstallLocation: unreadable},
	}); err != nil {
		t.Fatal(err)
	}
	origLstat := marketplaceLstat
	t.Cleanup(func() { marketplaceLstat = origLstat })
	marketplaceLstat = func(path string) (os.FileInfo, error) {
		if path == unreadable {
			return nil, fmt.Errorf("injected lstat failure for %s: %w", path, os.ErrPermission)
		}
		return origLstat(path)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("removing a clone-less marketplace failed on another record's unreadable source: %v", err)
	}
}

// When the clone path itself is a symlink, the sweep removes the link, not its
// target. A source recorded at the target is therefore not deleted and must not
// be protected, or the stale clone link would survive and hold the name.
func TestRemoveMarketplace_SweepsACloneSymlinkWithoutProtectingItsTarget(t *testing.T) {
	m := NewManager(t.TempDir())
	target := t.TempDir()
	sentinel := filepath.Join(target, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("target"), 0o644); err != nil {
		t.Fatal(err)
	}
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, clone); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: target},
		InstallLocation: target,
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Lstat(clone); !os.IsNotExist(err) {
		t.Fatalf("the clone symlink survived (its target over-protected): %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the source at the link target was deleted: %v", err)
	}
}

// A clone link whose target cannot be read — here a self-loop — is still an
// entry the sweep must clear. pathPresent stats through the link, so using it
// here would error, over-protect, and leave the link holding the name.
func TestRemoveMarketplace_ClearsAnUnreadableCloneSymlink(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone, clone); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Lstat(clone); !os.IsNotExist(err) {
		t.Fatalf("the unreadable clone symlink survived removal: %v", err)
	}
}

// The directory-source rename sweeps a stale clone rather than moving it, so it
// must use the entry's own presence: an unreadable link it could not stat
// through must not turn a rename that never touches the clone into a failure.
func TestEditMarketplace_DirectoryRenameClearsAnUnreadableCloneSymlink(t *testing.T) {
	m := NewManager(t.TempDir())
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone, clone); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: dir},
		InstallLocation: dir,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "beta", nil); err != nil {
		t.Fatalf("a directory rename failed on an unreadable clone symlink: %v", err)
	}
	if _, err := os.Lstat(clone); !os.IsNotExist(err) {
		t.Fatalf("the stale clone symlink survived the rename: %v", err)
	}
}

// sweepFixture carries the paths a sweep-guard row asserts on. name is the
// marketplace the operation runs against; clone is its <marketplaces>/<name>
// directory; dir is a directory source; sentinel is a live file the sweep must
// keep; link and hop are symlinks whose survival proves the guard walked them.
type sweepFixture struct {
	name     string
	clone    string
	dir      string
	target   string
	sentinel string
	link     string
	hop      string
}

// sweepGuardCase is one operation against one store layout. RemoveMarketplace
// and EditMarketplace's rename path are twins in the sweep guard, so every
// layout is exercised through each operation as its own row with its own
// expected outcome: a seed on either path fails only its own row.
type sweepGuardCase struct {
	name  string
	setup func(t *testing.T) (*Manager, sweepFixture)
	op    string
	to    string
	check func(t *testing.T, m *Manager, f sweepFixture, ref MarketplaceRef)
}

// sweepStrandedCloneStore builds a git marketplace re-sourced to a directory
// with its clone left stranded under <marketplaces>/<name>, as a failed
// best-effort removal does.
func sweepStrandedCloneStore(t *testing.T) (*Manager, sweepFixture) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	dir := makeDirectoryMarketplace(t, "local", "gadget")
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	clone := strandCloneAfterDirectoryResource(t, m, name, dir)
	return m, sweepFixture{name: name, clone: clone, dir: dir}
}

// sweepLegacyClonePathSourceStore writes a directory-source record whose path
// is the marketplace's own canonical clone directory.
func sweepLegacyClonePathSourceStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	sentinel := seedLegacyInStoreDirectorySource(t, m, "acme")
	return m, sweepFixture{name: "acme", clone: m.marketplaceDir("acme"), sentinel: sentinel}
}

// sweepAncestorSourceStore records the marketplaces directory itself as a
// directory source.
func sweepAncestorSourceStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	ancestor := m.marketplacesDir()
	clone := m.marketplaceDir("acme")
	seedSweepStore(t, m, "acme", Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: ancestor},
		InstallLocation: ancestor,
	}})
	return m, sweepFixture{name: "acme", clone: clone}
}

// sweepSourceSymlinkedOutOfCloneStore records a directory source that is a
// symlink inside the clone resolving outside it.
func sweepSourceSymlinkedOutOfCloneStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(clone, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: link},
		InstallLocation: link,
	}}); err != nil {
		t.Fatal(err)
	}
	return m, sweepFixture{name: "acme", clone: clone, link: link}
}

// sweepOtherSourceAtCloneStore records beta's directory source at acme's
// clone path.
func sweepOtherSourceAtCloneStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})
	return m, sweepFixture{name: "acme", clone: clone, sentinel: sentinel}
}

// sweepOtherSourceAtCloneRenameStore is the rename layout: acme itself is a
// directory source elsewhere while beta records acme's clone path.
func sweepOtherSourceAtCloneRenameStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceDirectory, Path: t.TempDir()}, InstallLocation: t.TempDir()},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})
	return m, sweepFixture{name: "acme", clone: clone, sentinel: sentinel}
}

// sweepSymlinkedStorePhysicalSourceStore makes the marketplaces directory a
// symlink and records acme's directory source by its physical path.
func sweepSymlinkedStorePhysicalSourceStore(t *testing.T) (*Manager, sweepFixture) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, marketplacesDirName)); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root)
	physical, sentinel := seedPhysicalSourceBehindSymlinkedStore(t, m, elsewhere, "acme")
	return m, sweepFixture{name: "acme", clone: m.marketplaceDir("acme"), dir: physical, sentinel: sentinel}
}

// sweepHopLinkStore records a directory source as a symlink outside the clone
// whose chain passes through a symlink inside it. chained adds a second link
// outside the clone so the chain enters the clone through a link's own target.
func sweepHopLinkStore(chained bool) func(t *testing.T) (*Manager, sweepFixture) {
	return func(t *testing.T) (*Manager, sweepFixture) {
		m := NewManager(t.TempDir())
		clone := m.marketplaceDir("acme")
		if err := os.MkdirAll(clone, 0o755); err != nil {
			t.Fatal(err)
		}
		hop := filepath.Join(clone, "hop")
		if err := os.Symlink(t.TempDir(), hop); err != nil {
			t.Fatal(err)
		}
		entry := filepath.Join(t.TempDir(), "entry")
		target := hop
		if chained {
			mid := filepath.Join(t.TempDir(), "mid")
			if err := os.Symlink(hop, mid); err != nil {
				t.Fatal(err)
			}
			target = mid
		}
		if err := os.Symlink(target, entry); err != nil {
			t.Fatal(err)
		}
		if err := m.saveMarketplaces(Marketplaces{"acme": {
			Source:          Source{Kind: SourceDirectory, Path: entry},
			InstallLocation: entry,
		}}); err != nil {
			t.Fatal(err)
		}
		return m, sweepFixture{name: "acme", clone: clone, hop: hop}
	}
}

// sweepSelfLoopCloneStore makes the clone path a self-referential symlink,
// which pathPresent cannot stat through.
func sweepSelfLoopCloneStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone, clone); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
	}}); err != nil {
		t.Fatal(err)
	}
	return m, sweepFixture{name: "acme", clone: clone}
}

// sweepSelfLoopCloneRenameStore is the same self-referential clone symlink
// for a directory-sourced marketplace, whose rename sweeps a stale clone
// rather than moving it.
func sweepSelfLoopCloneRenameStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone, clone); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: dir},
		InstallLocation: dir,
	}}); err != nil {
		t.Fatal(err)
	}
	return m, sweepFixture{name: "acme", clone: clone}
}

// sweepNoCloneUnreadableSourceStore records another marketplace's directory
// source as unreadable while the removed marketplace has no clone at all.
func sweepNoCloneUnreadableSourceStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	unreadable := filepath.Join(t.TempDir(), "beta-source")
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}},
		"beta": {Source: Source{Kind: SourceDirectory, Path: unreadable}, InstallLocation: unreadable},
	}); err != nil {
		t.Fatal(err)
	}
	origLstat := marketplaceLstat
	t.Cleanup(func() { marketplaceLstat = origLstat })
	marketplaceLstat = func(path string) (os.FileInfo, error) {
		if path == unreadable {
			return nil, fmt.Errorf("injected lstat failure for %s: %w", path, os.ErrPermission)
		}
		return origLstat(path)
	}
	return m, sweepFixture{name: "acme"}
}

// sweepCloneSymlinkTargetStore makes the clone path a symlink to a live source
// outside the store.
func sweepCloneSymlinkTargetStore(t *testing.T) (*Manager, sweepFixture) {
	m := NewManager(t.TempDir())
	target := t.TempDir()
	sentinel := filepath.Join(target, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("target"), 0o644); err != nil {
		t.Fatal(err)
	}
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, clone); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: target},
		InstallLocation: target,
	}}); err != nil {
		t.Fatal(err)
	}
	return m, sweepFixture{name: "acme", clone: clone, target: target, sentinel: sentinel}
}

// TestMarketplaceSweepGuard covers the guard that protects a marketplace's
// recorded directory source before a stale clone is swept. RemoveMarketplace
// and EditMarketplace's rename path are twins, so each layout runs through
// both operations as its own row.
func TestMarketplaceSweepGuard(t *testing.T) {
	ops := map[string]func(t *testing.T, m *Manager, name, to string) MarketplaceRef{
		"remove": func(t *testing.T, m *Manager, name, _ string) MarketplaceRef {
			if err := m.RemoveMarketplace(context.Background(), name); err != nil {
				t.Fatalf("RemoveMarketplace: %v", err)
			}
			return MarketplaceRef{}
		},
		"rename": func(t *testing.T, m *Manager, name, to string) MarketplaceRef {
			ref, err := m.EditMarketplace(context.Background(), name, to, nil)
			if err != nil {
				t.Fatalf("EditMarketplace rename: %v", err)
			}
			return ref
		},
	}
	keepsSentinel := func(msg string) func(*testing.T, *Manager, sweepFixture, MarketplaceRef) {
		return func(t *testing.T, _ *Manager, f sweepFixture, _ MarketplaceRef) {
			if _, err := os.Stat(f.sentinel); err != nil {
				t.Fatalf(msg, err)
			}
		}
	}
	sweepsClone := func(msg string) func(*testing.T, *Manager, sweepFixture, MarketplaceRef) {
		return func(t *testing.T, _ *Manager, f sweepFixture, _ MarketplaceRef) {
			if _, err := os.Stat(f.clone); !os.IsNotExist(err) {
				t.Fatalf(msg+" %s: %v", f.clone, err)
			}
		}
	}
	keepsLink := func(msg string) func(*testing.T, *Manager, sweepFixture, MarketplaceRef) {
		return func(t *testing.T, _ *Manager, f sweepFixture, _ MarketplaceRef) {
			if _, err := os.Lstat(f.link); err != nil {
				t.Fatalf(msg, err)
			}
		}
	}
	keepsHop := func(msg string) func(*testing.T, *Manager, sweepFixture, MarketplaceRef) {
		return func(t *testing.T, _ *Manager, f sweepFixture, _ MarketplaceRef) {
			if _, err := os.Lstat(f.hop); err != nil {
				t.Fatalf(msg, err)
			}
		}
	}
	cases := []sweepGuardCase{
		{
			name:  "remove/sweeps-a-stranded-clone-under-a-directory-source",
			setup: sweepStrandedCloneStore,
			op:    "remove",
			check: func(t *testing.T, _ *Manager, f sweepFixture, _ MarketplaceRef) {
				if _, err := os.Stat(f.clone); !os.IsNotExist(err) {
					t.Fatalf("the stranded clone %s outlived the marketplace: %v", f.clone, err)
				}
				if _, err := os.Stat(filepath.Join(f.dir, ".claude-plugin", "marketplace.json")); err != nil {
					t.Fatalf("the directory source itself was removed: %v", err)
				}
			},
		},
		{
			name:  "rename/sweeps-a-stranded-clone-under-a-directory-source",
			setup: sweepStrandedCloneStore,
			op:    "rename",
			to:    "beta",
			check: func(t *testing.T, m *Manager, f sweepFixture, ref MarketplaceRef) {
				if ref.Source.Kind != SourceDirectory || ref.InstallLocation != f.dir {
					t.Fatalf("rename changed the directory source: %+v", ref)
				}
				if _, err := os.Stat(f.clone); !os.IsNotExist(err) {
					t.Fatalf("the stranded clone %s outlived the rename: %v", f.clone, err)
				}
				if _, err := os.Stat(m.marketplaceDir("beta")); !os.IsNotExist(err) {
					t.Fatalf("the stale clone was parked under the new name: %v", err)
				}
				// The old name is free again, not refused as a removed marketplace's residue.
				if _, err := m.EditMarketplace(context.Background(), "beta", f.name, nil); err != nil {
					t.Fatalf("renaming back onto the freed name: %v", err)
				}
			},
		},
		{
			name:  "remove/spares-a-directory-source-that-is-the-clone-path",
			setup: sweepLegacyClonePathSourceStore,
			op:    "remove",
			check: keepsSentinel("the live directory source was deleted by removal: %v"),
		},
		{
			name:  "rename/spares-a-directory-source-that-is-the-clone-path",
			setup: sweepLegacyClonePathSourceStore,
			op:    "rename",
			to:    "beta",
			check: func(t *testing.T, _ *Manager, f sweepFixture, ref MarketplaceRef) {
				if ref.Source.Kind != SourceDirectory || ref.InstallLocation == "" {
					t.Fatalf("rename lost the directory source: %+v", ref)
				}
				if _, err := os.Stat(f.sentinel); err != nil {
					t.Fatalf("the live directory source was deleted by the rename: %v", err)
				}
			},
		},
		{
			name:  "remove/sweeps-when-a-directory-source-is-an-ancestor",
			setup: sweepAncestorSourceStore,
			op:    "remove",
			check: sweepsClone("an ancestor source over-protected the stale clone"),
		},
		{
			name:  "rename/sweeps-when-a-directory-source-is-an-ancestor",
			setup: sweepAncestorSourceStore,
			op:    "rename",
			to:    "beta",
			check: sweepsClone("an ancestor source over-protected the stale clone"),
		},
		{
			name:  "remove/spares-a-source-symlinked-out-of-the-clone",
			setup: sweepSourceSymlinkedOutOfCloneStore,
			op:    "remove",
			check: keepsLink("the symlinked source beneath the clone was swept: %v"),
		},
		{
			name:  "rename/spares-a-source-symlinked-out-of-the-clone",
			setup: sweepSourceSymlinkedOutOfCloneStore,
			op:    "rename",
			to:    "beta",
			check: keepsLink("the symlinked source beneath the clone was swept by the rename: %v"),
		},
		{
			name:  "remove/spares-another-marketplaces-source-at-the-clone-path",
			setup: sweepOtherSourceAtCloneStore,
			op:    "remove",
			check: keepsSentinel("another marketplace's source at the clone path was deleted: %v"),
		},
		{
			name:  "rename/spares-another-marketplaces-source-at-the-clone-path",
			setup: sweepOtherSourceAtCloneRenameStore,
			op:    "rename",
			to:    "gamma",
			check: keepsSentinel("another marketplace's source at the clone path was deleted by the rename: %v"),
		},
		{
			name:  "remove/spares-a-physical-source-under-a-symlinked-store",
			setup: sweepSymlinkedStorePhysicalSourceStore,
			op:    "remove",
			check: keepsSentinel("the physical source behind the symlinked store was deleted: %v"),
		},
		{
			name:  "rename/spares-a-physical-source-under-a-symlinked-store",
			setup: sweepSymlinkedStorePhysicalSourceStore,
			op:    "rename",
			to:    "beta",
			check: keepsSentinel("the physical source behind the symlinked store was deleted by the rename: %v"),
		},
		{
			name:  "remove/spares-a-source-whose-link-passes-through-the-clone",
			setup: sweepHopLinkStore(false),
			op:    "remove",
			check: keepsHop("the link hop inside the clone was swept: %v"),
		},
		{
			name:  "rename/spares-a-source-whose-link-passes-through-the-clone",
			setup: sweepHopLinkStore(false),
			op:    "rename",
			to:    "beta",
			check: keepsHop("the link hop inside the clone was swept by the rename: %v"),
		},
		{
			name:  "remove/spares-a-source-through-a-chained-link-into-the-clone",
			setup: sweepHopLinkStore(true),
			op:    "remove",
			check: keepsHop("the link hop inside the clone was swept through a chained link: %v"),
		},
		{
			name:  "rename/spares-a-source-through-a-chained-link-into-the-clone",
			setup: sweepHopLinkStore(true),
			op:    "rename",
			to:    "beta",
			check: keepsHop("the link hop inside the clone was swept through a chained link by the rename: %v"),
		},
		{
			name:  "remove/clears-an-unreadable-clone-symlink",
			setup: sweepSelfLoopCloneStore,
			op:    "remove",
			check: sweepsClone("the unreadable clone symlink survived removal:"),
		},
		{
			name:  "rename/directory-rename-clears-an-unreadable-clone-symlink",
			setup: sweepSelfLoopCloneRenameStore,
			op:    "rename",
			to:    "beta",
			check: sweepsClone("the stale clone symlink survived the rename:"),
		},
		{
			name:  "remove/succeeds-without-a-clone-despite-an-unreadable-source",
			setup: sweepNoCloneUnreadableSourceStore,
			op:    "remove",
		},
		{
			name:  "remove/sweeps-a-clone-symlink-without-protecting-its-target",
			setup: sweepCloneSymlinkTargetStore,
			op:    "remove",
			check: func(t *testing.T, _ *Manager, f sweepFixture, _ MarketplaceRef) {
				if _, err := os.Lstat(f.clone); !os.IsNotExist(err) {
					t.Fatalf("the clone symlink survived (its target over-protected): %v", err)
				}
				if _, err := os.Stat(f.sentinel); err != nil {
					t.Fatalf("the source at the link target was deleted: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, f := tc.setup(t)
			ref := ops[tc.op](t, m, f.name, tc.to)
			if tc.check != nil {
				tc.check(t, m, f, ref)
			}
		})
	}
}

// The git->directory re-source without a rename removes the old clone after
// saving, which is a sweep like any other: it must not delete a path another
// marketplace records as a directory source.
func TestEditMarketplace_ResourceToDirectorySparesAnotherMarketplacesSource(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})
	dir := makeDirectoryMarketplace(t, "local", "widget")

	if _, err := m.EditMarketplace(context.Background(), "acme", "", &Source{Kind: SourceDirectory, Path: dir}); err != nil {
		t.Fatalf("EditMarketplace to directory: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the re-source deleted another marketplace's source at the clone path: %v", err)
	}
}

// The directory->git re-source replaces the destination through swapInClone,
// then deletes the old contents: a destination another marketplace records as a
// directory source must be refused, not overwritten.
func TestEditMarketplace_ResourceToGitRefusesAnotherMarketplacesSource(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(clone, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("beta source"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceDirectory, Path: dir}, InstallLocation: dir},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	}); err != nil {
		t.Fatal(err)
	}
	repo := makeMarketplaceRepo(t, "acme")

	if _, err := m.EditMarketplace(context.Background(), "acme", "", &Source{Kind: SourceURL, URL: repo}); err == nil {
		t.Fatal("expected the re-source to refuse a destination another marketplace sources")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the re-source overwrote another marketplace's source: %v", err)
	}
}

// The rename branch moves the clone with the name before the same cleanup runs;
// its displaced-source refusal must hold there too, so a rename cannot take
// another marketplace's source with it.
func TestEditMarketplace_RenameAndResourceToDirectorySparesAnotherMarketplacesSource(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	sentinel := seedSweepStore(t, m, "acme", Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: clone}, InstallLocation: clone},
	})
	dir := makeDirectoryMarketplace(t, "local", "widget")

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", &Source{Kind: SourceDirectory, Path: dir}); err == nil {
		t.Fatal("expected the rename to refuse moving a clone another marketplace sources")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the rename displaced another marketplace's source: %v", err)
	}
}

// The incoming directory source can itself sit inside the clone — a symlink
// there pointing outside the store passes refuseSourceInStore — and the cleanup
// would delete it. The guard has to see the incoming path, not just the
// already-registered ones.
func TestEditMarketplace_ResourceToDirectorySparesTheIncomingSourceBeneathTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := makeDirectoryMarketplace(t, "local", "widget")
	link := filepath.Join(clone, "source")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
		InstallLocation: clone,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "", &Source{Kind: SourceDirectory, Path: link}); err != nil {
		t.Fatalf("EditMarketplace to a source inside the clone: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the incoming source beneath the clone was swept: %v", err)
	}
}

// A source written as `<clone>/../outside` needs the clone to exist — the OS
// cannot apply `..` to a component that is gone — even though canonicalizing it
// first makes it look like a plain sibling. The guard must walk it as written.
func TestRemoveMarketplace_SparesASourceThatTraversesTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	beta := filepath.Join(m.marketplacesDir(), "beta")
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}
	traversing := clone + string(filepath.Separator) + ".." + string(filepath.Separator) + "beta"
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: traversing}, InstallLocation: traversing},
	}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(clone); err != nil {
		t.Fatalf("the source that traverses the clone did not protect it: %v", err)
	}
}

// A `..` reached through a symlink into the clone still needs the clone to
// exist: `alias/../beta` where alias points at the clone cannot resolve once
// the clone is gone. The walk must follow the link before applying the `..`.
func TestRemoveMarketplace_SparesASourceWhoseLinkTraversesTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	beta := filepath.Join(m.marketplacesDir(), "beta")
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(clone, alias); err != nil {
		t.Fatal(err)
	}
	traversing := alias + string(filepath.Separator) + ".." + string(filepath.Separator) + "beta"
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: traversing}, InstallLocation: traversing},
	}); err != nil {
		t.Fatal(err)
	}

	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(clone); err != nil {
		t.Fatalf("the source traversing the clone through a link did not protect it: %v", err)
	}
}

// A rename moves the clone, so a directory source that lives inside it moves
// too while Source.Path would still name the old location. The combined edit
// must be refused rather than recorded against a path that is gone.
func TestEditMarketplace_RenameRefusesADirectorySourceInsideTheClone(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := makeDirectoryMarketplace(t, "local", "widget")
	link := filepath.Join(clone, "source")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
		InstallLocation: clone,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", &Source{Kind: SourceDirectory, Path: link}); err == nil {
		t.Fatal("expected a rename with a directory source inside the clone to be refused")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the clone or the in-clone source moved despite the refusal: %v", err)
	}
}

// The record being re-sourced is excluded from the swap guard: its own legacy
// source at the clone path is exactly what the re-source replaces, so refusing
// would leave a state no operation could clear.
func TestEditMarketplace_ResourceToGitReplacesItsOwnLegacyCloneSource(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	seedLegacyInStoreDirectorySource(t, m, "acme")
	repo := makeMarketplaceRepo(t, "acme")

	ref, err := m.EditMarketplace(context.Background(), "acme", "", &Source{Kind: SourceURL, URL: repo})
	if err != nil {
		t.Fatalf("re-sourcing its own legacy clone-source was refused: %v", err)
	}
	if ref.Source.Kind != SourceURL {
		t.Fatalf("Source = %+v, want the git source", ref.Source)
	}
	if _, err := os.Stat(filepath.Join(ref.InstallLocation, ".claude-plugin", "marketplace.json")); err != nil {
		t.Fatalf("the re-sourced clone is not there: %v", err)
	}
}

// The cache stays in place, so another registered source under that cache
// remains readable after the clone and logical name move.
func TestEditMarketplace_RenamePreservesASourceUnderTheOldCache(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheEntry := filepath.Join(m.cacheDir(), "acme")
	if err := os.MkdirAll(cacheEntry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{
		"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}, InstallLocation: clone},
		"beta": {Source: Source{Kind: SourceDirectory, Path: cacheEntry}, InstallLocation: cacheEntry},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cacheEntry); err != nil {
		t.Fatalf("the cache another marketplace sources was moved: %v", err)
	}
}

// A link anchored in the stationary cache to an external directory source is
// safe: neither the link nor its external target moves with the clone.
func TestEditMarketplace_RenamePreservesAnIncomingSourceLinkUnderTheOldCache(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheEntry := filepath.Join(m.cacheDir(), "acme")
	if err := os.MkdirAll(cacheEntry, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := makeDirectoryMarketplace(t, "local", "widget")
	link := filepath.Join(cacheEntry, "source")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"},
		InstallLocation: clone,
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", &Source{Kind: SourceDirectory, Path: link}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("the cache or its incoming source moved during rename: %v", err)
	}
}

// A combined rename and re-source may replace a legacy cache-backed source
// while retaining its original cache path.
func TestEditMarketplace_RenameAndResourceReplacesASourceUnderTheOldCache(t *testing.T) {
	m := NewManager(t.TempDir())
	clone := m.marketplaceDir("acme")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	oldSource := filepath.Join(m.cacheDir(), "acme", "source")
	if err := os.MkdirAll(oldSource, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: oldSource},
		InstallLocation: oldSource,
	}}); err != nil {
		t.Fatal(err)
	}
	dir := makeDirectoryMarketplace(t, "local", "widget")

	ref, err := m.EditMarketplace(context.Background(), "acme", "gamma", &Source{Kind: SourceDirectory, Path: dir})
	if err != nil {
		t.Fatalf("a re-source replacing its own old cache source was refused: %v", err)
	}
	if ref.InstallLocation != dir || ref.Source.Path != dir {
		t.Fatalf("ref = %+v, want the incoming source %q", ref, dir)
	}
}

// The directory-branch sweep is destructive and runs before either store file
// is saved, so it must not delete the edited record's own source ahead of a
// commit that can still fail. A save failure must leave that source readable.
func TestEditMarketplace_FailedRenameAndResourceKeepsASourceUnderTheOldClone(t *testing.T) {
	m := NewManager(t.TempDir())
	oldSource := filepath.Join(m.marketplaceDir("acme"), "source")
	if err := os.MkdirAll(oldSource, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(oldSource, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceDirectory, Path: oldSource},
		InstallLocation: oldSource,
	}}); err != nil {
		t.Fatal(err)
	}
	dir := makeDirectoryMarketplace(t, "local", "widget")
	stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("injected save failure"))

	if _, err := m.EditMarketplace(context.Background(), "acme", "gamma", &Source{Kind: SourceDirectory, Path: dir}); err == nil {
		t.Fatal("expected the injected save failure to fail the edit")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("the failed edit deleted a source under the old clone: %v", err)
	}
}

func TestEditMarketplace_FetchFailureChangesNothing(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	bad := &Source{Kind: SourceURL, URL: filepath.Join(t.TempDir(), "does-not-exist")}
	if _, err := m.EditMarketplace(ctx, name, "beta", bad); err == nil {
		t.Fatal("expected the fetch to fail")
	}
	list, _ := m.ListMarketplaces(context.Background())
	if _, ok := list[name]; !ok || len(list) != 1 {
		t.Fatalf("list changed after a failed fetch: %v", list)
	}
	if _, err := os.Stat(m.marketplaceDir(name)); err != nil {
		t.Fatalf("the clone moved after a failed fetch: %v", err)
	}
	if _, err := os.Stat(m.marketplaceDir("beta")); !os.IsNotExist(err) {
		t.Fatal("a beta directory appeared")
	}
	reg, _ := m.loadRegistry()
	if _, ok := reg.Plugins[registryKey("widget", name)]; !ok {
		t.Fatalf("registry changed after a failed fetch: %v", reg.Plugins)
	}
	if _, err := os.Stat(m.marketplaceDir(".staging")); !os.IsNotExist(err) {
		t.Fatal("staging directory survived")
	}
}

func TestEditMarketplace_RestoresCloneWhenRegistrySaveFails(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// The clone moves, then a registry save fails. Its undo must restore the
	// clone without touching any published cache path.
	originalSave, orig := installSaveRegistry, marketplaceRename
	t.Cleanup(func() { installSaveRegistry, marketplaceRename = originalSave, orig })
	installSaveRegistry = func(string, Registry) error { return os.ErrPermission }
	calls := 0
	marketplaceRename = func(from, to string) error {
		calls++
		return orig(from, to)
	}

	if _, err := m.EditMarketplace(ctx, name, "beta", nil); err == nil {
		t.Fatal("expected the rename to fail")
	}
	if calls != 2 {
		t.Fatalf("clone move and rollback calls = %d, want 2", calls)
	}
	if _, err := os.Stat(m.marketplaceDir(name)); err != nil {
		t.Fatalf("the clone was not restored: %v", err)
	}
	if _, err := os.Stat(m.marketplaceDir("beta")); !os.IsNotExist(err) {
		t.Fatal("a beta clone remained")
	}
	list, _ := m.ListMarketplaces(context.Background())
	if _, ok := list[name]; !ok || len(list) != 1 {
		t.Fatalf("list changed after a failed rename: %v", list)
	}
	reg, _ := m.loadRegistry()
	if _, ok := reg.Plugins[registryKey("widget", name)]; !ok {
		t.Fatalf("registry changed after a failed rename: %v", reg.Plugins)
	}
}

// A rollback that fails leaves a directory under a name nothing records, so
// the store is left changed and the edit has to say so. What the caller gets
// is the marketplace whose change could not be rolled back; the absolute
// plugin-store paths the rollback renames carried go to the hub's log, as
// saveFailed's already do (#1854).
func TestEditMarketplace_FailedUndoNamesWhatItCouldNotRestore(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// The clone moves, then a registry save fails. Its undo must restore the
	// clone without touching any published cache path.
	originalSave, orig := installSaveRegistry, marketplaceRename
	t.Cleanup(func() { installSaveRegistry, marketplaceRename = originalSave, orig })
	installSaveRegistry = func(string, Registry) error { return os.ErrPermission }
	calls := 0
	marketplaceRename = func(from, to string) error {
		calls++
		if calls >= 2 {
			return os.ErrPermission
		}
		return orig(from, to)
	}

	_, err := m.EditMarketplace(ctx, name, "beta", nil)
	marketplaceRename = orig
	if err == nil {
		t.Fatal("expected the rename to fail")
	}
	if !errors.Is(err, errRenameRollbackIncomplete) {
		t.Fatalf("error = %v, want errors.Is(err, errRenameRollbackIncomplete)", err)
	}
	if !strings.Contains(err.Error(), name) {
		t.Fatalf("error = %v, want the marketplace named", err)
	}
	if strings.Contains(err.Error(), m.marketplaceDir("beta")) || strings.Contains(err.Error(), m.marketplaceDir(name)) {
		t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
	}
}

// ReplaceMarketplace is the explicit re-source path. Its swap displaces the
// clone the marketplaces file still records, and that clone is the only copy
// of what a failed save leaves behind: it has to stay aside until the save
// lands, and go back when it does not. Deleting it at the swap would leave the
// registered marketplace pointing at the new, then removed, clone - a
// marketplace whose install location no longer exists.
func TestAddMarketplace_SaveFailureRestoresTheOldClone(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	if _, err := m.AddMarketplace(ctx, "acme", Source{Kind: SourceURL, URL: repoA}); err != nil {
		t.Fatalf("first AddMarketplace: %v", err)
	}
	before := readStoreFile(t, m.marketplacesFile())

	stubMarketplaceWriteError(t, errors.New("boom"))

	if _, err := m.ReplaceMarketplace(ctx, "acme", Source{Kind: SourceURL, URL: repoB}); err == nil {
		t.Fatal("expected the save to fail")
	}

	// The failed save never overwrote the file, so the marketplace is still
	// registered against its old clone, and that clone must still be there.
	if after := readStoreFile(t, m.marketplacesFile()); after != before {
		t.Fatalf("known_marketplaces.json changed after a failed save:\n%s", after)
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := mk["acme"]
	if !ok || ref.Source.URL != repoA {
		t.Fatalf("mk[acme] = %+v, %v; want the recorded source", ref, ok)
	}
	if _, err := os.Stat(filepath.Join(ref.InstallLocation, "plugins", "widget")); err != nil {
		t.Fatalf("the registered marketplace's clone is gone: stat(%s) = %v", ref.InstallLocation, err)
	}
	if _, err := os.Stat(filepath.Join(ref.InstallLocation, "plugins", "gadget")); !os.IsNotExist(err) {
		t.Fatalf("the failed re-source's clone outlived the failed save: %v", err)
	}
	for _, leftover := range []string{".old", ".staging"} {
		if _, err := os.Stat(m.marketplaceDir(leftover)); !os.IsNotExist(err) {
			t.Fatalf("the failed save left %s behind: %v", leftover, err)
		}
	}
	// The restored clone is the recorded source's, so a browse serves the old
	// catalog without a refresh having to reclone it.
	cat, err := m.Browse(ctx, "acme")
	if err != nil || len(cat.Plugins) != 1 || cat.Plugins[0].Name != "widget" {
		t.Fatalf("Browse acme = %+v, %v; want the recorded source's catalog", cat, err)
	}
}

// A rename that also re-sources swaps the staged clone into the directory the
// rename has just moved, so its unwind has both halves to put back: the old
// clone the swap set aside goes back under the new name, and the rename undo
// then carries it back to the old one.
func TestEditMarketplace_RegistrySaveFailureRestoresTheOldClone(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// The last step before the marketplaces file, and the only one that runs
	// after the swap on a rename.
	stubInstallSaveError(t, errors.New("boom"))

	if _, err := m.EditMarketplace(ctx, "acme", "beta", &Source{Kind: SourceURL, URL: repoB}); err == nil {
		t.Fatal("expected the registry save to fail")
	}

	if _, err := os.Stat(filepath.Join(m.marketplaceDir("acme"), "plugins", "widget")); err != nil {
		t.Fatalf("the old clone was not restored: %v", err)
	}
	for _, leftover := range []string{"beta", ".old", ".staging"} {
		if _, err := os.Stat(m.marketplaceDir(leftover)); !os.IsNotExist(err) {
			t.Fatalf("clone directory %s outlived the failed save: %v", m.marketplaceDir(leftover), err)
		}
	}
	list, _ := m.ListMarketplaces(context.Background())
	ref, ok := list["acme"]
	if !ok || len(list) != 1 || ref.Source.URL != repoA {
		t.Fatalf("the failed edit changed the store: %v", list)
	}
	reg, _ := m.loadRegistry()
	if _, ok := reg.Plugins[registryKey("widget", "acme")]; !ok {
		t.Fatalf("registry changed after a failed save: %v", reg.Plugins)
	}
	// The restored clone is the recorded source's, not the source the failed
	// edit had already fetched.
	cat, err := m.Browse(ctx, "acme")
	if err != nil || len(cat.Plugins) != 1 || cat.Plugins[0].Name != "widget" {
		t.Fatalf("Browse acme = %+v, %v; want the recorded source's catalog", cat, err)
	}
}

// The marketplaces file is saved last, so a failure there is the deepest a
// re-source reaches before it has to unwind. The swap renames the old clone
// aside instead of deleting it, so the unwind puts the old source's own files
// back under the install location the surviving file still records — a failed
// edit changes nothing, and no refetch is owed.
func TestEditMarketplace_MarketplacesSaveFailureRestoresTheOldClone(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	before := map[string]string{
		m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
		m.registryPath():     readStoreFile(t, m.registryPath()),
	}

	// saveMarketplaces is the only writer through this seam, so the edit gets
	// all the way past the swap before it fails.
	stubMarketplaceWriteError(t, errors.New("boom"))

	if _, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB}); err == nil {
		t.Fatal("expected the save to fail")
	}

	// Each repo carries only its own plugin directory, so the clone says which
	// source's files are in it.
	if _, err := os.Stat(filepath.Join(m.marketplaceDir("acme"), "plugins", "widget")); err != nil {
		t.Fatalf("the old clone was not restored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.marketplaceDir("acme"), "plugins", "gadget")); !os.IsNotExist(err) {
		t.Fatalf("the new source's clone outlived the failed save: %v", err)
	}
	for _, leftover := range []string{".old", ".staging"} {
		if _, err := os.Stat(m.marketplaceDir(leftover)); !os.IsNotExist(err) {
			t.Fatalf("the failed save left %s behind: %v", leftover, err)
		}
	}
	for path, want := range before {
		if after := readStoreFile(t, path); after != want {
			t.Fatalf("%s changed after a failed save:\n%s", path, after)
		}
	}
	// The restored clone is the recorded source's, so a browse serves the old
	// catalog without a refresh having to reclone it.
	cat, err := m.Browse(ctx, "acme")
	if err != nil || len(cat.Plugins) != 1 || cat.Plugins[0].Name != "widget" {
		t.Fatalf("Browse acme = %+v, %v; want the recorded source's catalog", cat, err)
	}
}

// The marketplaces file is saved last, after the registry has already taken
// the rename. When it fails, that file still names the marketplace — and the
// install location inside it — under the OLD name, so everything the edit
// moved goes back to match it: the directories, and the registry entries the
// re-key moved. Left half-renamed, the directories would be orphaned by the
// very next refresh and the registry would point installed plugins at a cache
// directory the undo has renamed away.
func TestEditMarketplace_MarketplacesSaveFailureRestoresTheStore(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	before := map[string]string{
		m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
		m.registryPath():     readStoreFile(t, m.registryPath()),
	}

	// saveMarketplaces is the only writer through this seam, so the rename
	// gets all the way past the registry save before it fails — and the
	// registry restore, which does not go through it, still reaches disk.
	stubMarketplaceWriteError(t, errors.New("boom"))

	_, err := m.EditMarketplace(ctx, name, "beta", nil)
	if err == nil {
		t.Fatal("expected the save to fail")
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("error = %v, want it to name %s", err, marketplacesFileName)
	}
	for _, dir := range []string{m.marketplaceDir(name), filepath.Join(m.cacheDir(), name)} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("%s was not restored: %v", dir, err)
		}
	}
	for _, dir := range []string{m.marketplaceDir("beta"), filepath.Join(m.cacheDir(), "beta")} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s outlived the failed save: %v", dir, err)
		}
	}
	for path, want := range before {
		if after := readStoreFile(t, path); after != want {
			t.Fatalf("%s changed after a failed save:\n%s", path, after)
		}
	}
}

// readStoreFile reads one of the store's JSON files, for the tests that assert
// a failed edit left it byte-identical.
// readStoreFileIfAny reads one of the store's JSON files, or "" when the store
// has not written it yet, for the tests that assert a refused edit left it as
// it was.
func readStoreFileIfAny(path string) string {
	body, _ := os.ReadFile(path)
	return string(body)
}

func readStoreFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestEditMarketplace_PreservesALeftoverPluginCache(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// What removing a marketplace named beta leaves behind: RemoveMarketplace
	// drops the clone and the registration, never the plugin cache.
	leftover := filepath.Join(m.cacheDir(), "beta")
	if err := os.MkdirAll(filepath.Join(leftover, "widget", "deadsha"), 0o755); err != nil {
		t.Fatal(err)
	}

	before := snapshotMigrationTree(t, leftover)
	regBefore, err := m.loadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	selected := installedAt(t, regBefore, "widget@"+name)
	if _, err := m.EditMarketplace(ctx, name, "beta", nil); err != nil {
		t.Fatal(err)
	}
	assertMigrationTree(t, before)
	reg, err := m.loadRegistry()
	if err != nil || !reflect.DeepEqual(reg.Plugins["widget@beta"], []InstallEntry{selected}) {
		t.Fatalf("renamed selection = %+v, %v", reg, err)
	}
	if _, err := os.Stat(selected.InstallPath); err != nil {
		t.Fatal(err)
	}
	list, err := m.ListMarketplaces(ctx)
	if err != nil || len(list) != 1 || list["beta"].InstallLocation != m.marketplaceDir("beta") {
		t.Fatalf("renamed marketplace = %+v, %v", list, err)
	}
}

// RemoveMarketplace drops a marketplace's clone and its registration but never
// its plugin cache or its registry entries, and a failed edit can strand a
// clone, so any of the three can outlive the marketplace that made it. The
// rename accepts cache-only residue, but refuses clone and registry residue even
// when the marketplace being renamed has no installed plugins.
func TestEditMarketplace_RenameChecksLeftoversUnderTheNewName(t *testing.T) {
	leftovers := map[string]func(t *testing.T, m *Manager){
		"plugin cache": func(t *testing.T, m *Manager) {
			if err := os.MkdirAll(filepath.Join(m.cacheDir(), "beta", "widget", "deadsha"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"registry entry": func(t *testing.T, m *Manager) {
			reg, err := m.loadRegistry()
			if err != nil {
				t.Fatal(err)
			}
			reg.Plugins[registryKey("widget", "beta")] = []InstallEntry{{
				InstallPath: filepath.Join(m.cacheDir(), "beta", "widget", "deadsha"),
				Source:      Source{Kind: SourceDirectory, Path: filepath.Join(m.cacheDir(), "beta")},
			}}
			if err := m.saveRegistry(reg); err != nil {
				t.Fatal(err)
			}
		},
		"marketplace clone": func(t *testing.T, m *Manager) {
			if err := os.MkdirAll(m.marketplaceDir("beta"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for what, plant := range leftovers {
		t.Run(what, func(t *testing.T) {
			dir := makeDirectoryMarketplace(t, "acme", "widget")
			m := NewManager(t.TempDir())
			ctx := context.Background()
			mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
			plant(t, m)
			regBefore := readStoreFileIfAny(m.registryPath())
			mkBefore := readStoreFileIfAny(m.marketplacesFile())

			var cacheTree migrationTree
			if what == "plugin cache" {
				cacheTree = snapshotMigrationTree(t, filepath.Join(m.cacheDir(), "beta"))
			}
			_, err := m.EditMarketplace(ctx, "acme", "beta", nil)
			if what == "plugin cache" {
				if err != nil {
					t.Fatal(err)
				}
				assertMigrationTree(t, cacheTree)
				mk, err := m.ListMarketplaces(ctx)
				if err != nil || len(mk) != 1 || mk["beta"].InstallLocation != dir {
					t.Fatalf("cache-only rename = %+v, %v", mk, err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected the rename to be refused")
			}
			if !errors.Is(err, ErrMarketplaceExists) {
				t.Fatalf("error = %v, want ErrMarketplaceExists", err)
			}
			if got := readStoreFileIfAny(m.registryPath()); got != regBefore {
				t.Fatalf("%s changed after a refused rename:\n%s", registryFileName, got)
			}
			if got := readStoreFileIfAny(m.marketplacesFile()); got != mkBefore {
				t.Fatalf("%s changed after a refused rename:\n%s", marketplacesFileName, got)
			}
		})
	}
}

// A dangling symlink is there as far as a rename onto it is concerned, but
// os.Stat follows it and reports the missing target, so a check built on Stat
// alone reads the name as free and commits the store files over residue an
// interrupted cleanup left behind.
func TestEditMarketplace_RenameRefusesADanglingCloneLinkUnderTheNewName(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
	if err := os.MkdirAll(m.marketplacesDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := m.marketplaceDir("beta")
	if err := os.Symlink(filepath.Join(m.cacheDir(), "gone"), leftover); err != nil {
		t.Fatal(err)
	}

	_, err := m.EditMarketplace(ctx, "acme", "beta", nil)
	if !errors.Is(err, ErrMarketplaceExists) {
		t.Fatalf("error = %v, want ErrMarketplaceExists", err)
	}
	if strings.Contains(err.Error(), leftover) {
		t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
	}
	list, _ := m.ListMarketplaces(context.Background())
	if _, ok := list["acme"]; !ok || len(list) != 1 {
		t.Fatalf("list changed after a refused rename: %v", list)
	}
}

// A rename the leftover check is going to refuse is refused before the network
// step, so a doomed edit never pays for a clone.
func TestEditMarketplace_RenameOntoALeftoverIsRefusedBeforeTheFetch(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
	if err := os.MkdirAll(m.marketplaceDir("beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	origClone := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = origClone })
	cloned := false
	marketplaceGitClone = func(context.Context, string, string, string, string) error {
		cloned = true
		return nil
	}

	_, err := m.EditMarketplace(ctx, "acme", "beta", &Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"})
	if !errors.Is(err, ErrMarketplaceExists) {
		t.Fatalf("error = %v, want ErrMarketplaceExists", err)
	}
	if cloned {
		t.Fatal("the new source was fetched for a rename the leftover check refuses")
	}
	if _, err := os.Stat(m.marketplaceDir(stagingCloneName)); !os.IsNotExist(err) {
		t.Fatalf("a staging directory was created: %v", err)
	}
}

// A stat that fails for any reason but "not there" leaves the edit unable to
// say whether a directory is present, and a check that read such an error as
// absence walked straight past what it could not see: the rename skipped a
// clone and committed both files under the new name anyway,
// stranding the directory under the old one while the store's paths named a
// directory that is not there; the leftover check waved a removed
// marketplace's residue through to be buried under a live name; and the swap
// installed a fresh clone over an install location it had never managed to
// inspect. Each check now refuses the edit and names the path it could not
// read.
//
// A symlink loop is the stat error these tests can plant on one exact path.
// Making a parent directory unreadable instead would fail every check beneath
// it at once — both names' clones share a parent — leaving every check but the
// first untested.
func TestEditMarketplace_TreatsOnlyAMissingPathAsAbsent(t *testing.T) {
	skipWithoutGit(t)
	ctx := context.Background()
	// loopAt replaces path with a symlink to itself, so a stat of it reports a
	// symlink loop rather than a missing path.
	loopAt := func(t *testing.T, path string) {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, path); err != nil {
			t.Fatal(err)
		}
	}
	// installed registers the git marketplace "acme" with one plugin
	// installed, so a rename moves its clone but must leave its cache fixed.
	installed := func(t *testing.T) *Manager {
		t.Helper()
		mktRepo, name := makeInstallableMarketplace(t)
		m := NewManager(t.TempDir())
		mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
		if _, err := m.Install(ctx, "widget", name); err != nil {
			t.Fatalf("Install: %v", err)
		}
		return m
	}
	// storeUnchanged captures both store files, and the returned check pins
	// them byte for byte across the refused edit.
	storeUnchanged := func(t *testing.T, m *Manager) func() {
		t.Helper()
		mkBefore := readStoreFileIfAny(m.marketplacesFile())
		regBefore := readStoreFileIfAny(m.registryPath())
		return func() {
			t.Helper()
			if got := readStoreFileIfAny(m.marketplacesFile()); got != mkBefore {
				t.Fatalf("%s changed after a refused edit:\n%s", marketplacesFileName, got)
			}
			if got := readStoreFileIfAny(m.registryPath()); got != regBefore {
				t.Fatalf("%s changed after a refused edit:\n%s", registryFileName, got)
			}
		}
	}

	t.Run("marketplace clone", func(t *testing.T) {
		m := installed(t)
		clone := m.marketplaceDir("acme")
		loopAt(t, clone)
		checkStore := storeUnchanged(t, m)

		_, err := m.EditMarketplace(ctx, "acme", "beta", nil)
		if err == nil {
			t.Fatal("expected the rename to be refused")
		}
		if strings.Contains(err.Error(), clone) {
			t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
		}
		if !strings.Contains(err.Error(), "acme") {
			t.Fatalf("error = %v, want the marketplace named", err)
		}
		if _, err := os.Lstat(clone); err != nil {
			t.Fatalf("the clone path changed: %v", err)
		}
		if _, err := os.Stat(m.marketplaceDir("beta")); !os.IsNotExist(err) {
			t.Fatal("a beta clone appeared")
		}
		if _, err := os.Stat(filepath.Join(m.cacheDir(), "acme")); err != nil {
			t.Fatalf("the plugin cache moved anyway: %v", err)
		}
		if _, err := os.Stat(filepath.Join(m.cacheDir(), "beta")); !os.IsNotExist(err) {
			t.Fatal("a beta plugin cache appeared")
		}
		checkStore()
	})

	// A stationary cache is not inspected or moved by a logical rename.
	t.Run("stationary unreadable plugin cache", func(t *testing.T) {
		m := installed(t)
		cache := filepath.Join(m.cacheDir(), "acme")
		loopAt(t, cache)
		before, err := os.Lstat(cache)
		if err != nil {
			t.Fatal(err)
		}
		regBefore, err := m.loadRegistry()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.EditMarketplace(ctx, "acme", "beta", nil); err != nil {
			t.Fatal(err)
		}
		after, err := os.Lstat(cache)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("stationary cache changed: %v", err)
		}
		reg, err := m.loadRegistry()
		if err != nil || !reflect.DeepEqual(reg.Plugins["widget@beta"], regBefore.Plugins["widget@acme"]) {
			t.Fatalf("selection changed: %+v, %v", reg, err)
		}
		if _, err := os.Stat(m.marketplaceDir("beta")); err != nil {
			t.Fatal(err)
		}
	})

	// A leftover the check cannot read is not a leftover it can declare
	// absent: this marketplace has no cache of its own to move, so nothing
	// else would have tripped over the residue under the new name.
	t.Run("leftover under the new name", func(t *testing.T) {
		dir := makeDirectoryMarketplace(t, "acme", "widget")
		m := NewManager(t.TempDir())
		mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
		if err := os.MkdirAll(filepath.Dir(m.marketplaceDir("beta")), 0o755); err != nil {
			t.Fatal(err)
		}
		leftover := m.marketplaceDir("beta")
		loopAt(t, leftover)
		checkStore := storeUnchanged(t, m)

		_, err := m.EditMarketplace(ctx, "acme", "beta", nil)
		if err == nil {
			t.Fatal("expected the rename to be refused")
		}
		if strings.Contains(err.Error(), leftover) {
			t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
		}
		if !strings.Contains(err.Error(), "beta") {
			t.Fatalf("error = %v, want the new name named", err)
		}
		if _, err := os.Lstat(leftover); err != nil {
			t.Fatalf("the leftover path changed: %v", err)
		}
		checkStore()
	})

	// The swap renames the install location aside before installing the fresh
	// clone, and the aside path it hands back is the only record that anything
	// was displaced. An install location it could not stat is not one it can
	// install over.
	t.Run("install location of a re-source", func(t *testing.T) {
		m := installed(t)
		dest := m.marketplaceDir("acme")
		loopAt(t, dest)
		checkStore := storeUnchanged(t, m)

		repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
		_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
		if err == nil {
			t.Fatal("expected the re-source to be refused")
		}
		// The swap's own refusal, not the complaint of a rename it should
		// never have reached: a rename would have moved dest away, so the
		// null state below is what pins the refusal to the swap. The message
		// names the marketplace and no store path.
		if strings.Contains(err.Error(), dest) {
			t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
		}
		if !strings.Contains(err.Error(), "acme") {
			t.Fatalf("error = %v, want the marketplace named", err)
		}
		if _, err := os.Lstat(dest); err != nil {
			t.Fatalf("the install location changed: %v", err)
		}
		if _, err := os.Stat(m.marketplaceDir(".staging")); !os.IsNotExist(err) {
			t.Fatal("staging directory survived")
		}
		checkStore()
	})
}

// A directory source at or under the marketplace's own managed clone would be
// swept away by the redundant-clone removal the save runs, leaving the
// marketplace registered against a directory that no longer exists.
func TestEditMarketplace_RefusesADirectorySourceInsideItsOwnClone(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newManagerCtx(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	readMarketplacesFile := func() string {
		body, err := os.ReadFile(m.marketplacesFile())
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	before := readMarketplacesFile()

	clone := m.marketplaceDir(name)
	for _, path := range []string{clone, filepath.Join(clone, ".claude-plugin")} {
		_, err := m.EditMarketplace(ctx, name, "", &Source{Kind: SourceDirectory, Path: path})
		if !errors.Is(err, ErrMarketplaceSourceInStore) {
			t.Fatalf("source %s = %v, want ErrMarketplaceSourceInStore", path, err)
		}
		if strings.Contains(err.Error(), m.marketplacesDir()) || strings.Contains(err.Error(), m.cacheDir()) {
			t.Fatalf("source %s: err = %v, want no absolute store path in the client-facing error", path, err)
		}
		if _, err := os.Stat(filepath.Join(clone, ".claude-plugin", "marketplace.json")); err != nil {
			t.Fatalf("the clone did not survive the refusal: %v", err)
		}
		if after := readMarketplacesFile(); after != before {
			t.Fatalf("%s changed after a refused edit:\n%s", marketplacesFileName, after)
		}
		items, err := m.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 || items[0].Plugin != "widget" || items[0].Marketplace != name {
			t.Fatalf("List = %+v after a refused edit", items)
		}
	}
}

// plantCatalog writes a parseable marketplace at dir, so a source the store's
// containment rule let through would really be registered: a refusal the tests
// below assert is the rule's, not a missing marketplace.json's.
func plantCatalog(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mj := `{"name":"acme","owner":{"name":"o"},"plugins":[]}`
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// An add is the other way a doomed source gets recorded: the marketplaces dir
// and the cache are the store's to rewrite, so a marketplace added from inside
// them is registered against files the next add, refresh or install destroys.
// Add has no registered marketplace to name — the name it records comes out of
// a catalog it has not fetched yet — so the rule runs on the raw source.
func TestAddMarketplace_RefusesADirectorySourceInsideTheStore(t *testing.T) {
	inStore := []struct {
		what string
		path func(m *Manager) string
	}{
		{"the marketplaces directory itself", func(m *Manager) string { return m.marketplacesDir() }},
		{"a marketplace's clone", func(m *Manager) string { return m.marketplaceDir("beta") }},
		{"the fetch's staging directory", func(m *Manager) string { return m.marketplaceDir(stagingCloneName) }},
		{"a plugin cache directory", func(m *Manager) string { return filepath.Join(m.cacheDir(), "acme", "widget", "deadsha") }},
	}
	for _, tc := range inStore {
		t.Run(tc.what, func(t *testing.T) {
			m := NewManager(t.TempDir())
			source := plantCatalog(t, tc.path(m))

			_, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceDirectory, Path: source})
			if !errors.Is(err, ErrMarketplaceSourceInStore) {
				t.Fatalf("source %s = %v, want ErrMarketplaceSourceInStore", source, err)
			}
			// The refusal comes before the staging directory is cleared, so a
			// source there outlives the call that would have registered it.
			if _, err := os.Stat(filepath.Join(source, ".claude-plugin", "marketplace.json")); err != nil {
				t.Fatalf("the refused source did not survive: %v", err)
			}
			mk, err := m.ListMarketplaces(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(mk) != 0 {
				t.Fatalf("marketplaces = %+v after a refused add, want none", mk)
			}
			if got := readStoreFileIfAny(m.marketplacesFile()); got != "" {
				t.Fatalf("a refused add wrote %s:\n%s", marketplacesFileName, got)
			}
		})
	}

	t.Run("an empty path is refused", func(t *testing.T) {
		m := NewManager(t.TempDir())

		if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceDirectory}); !errors.Is(err, ErrMarketplaceSourceInStore) {
			t.Fatalf("an empty source path = %v, want ErrMarketplaceSourceInStore", err)
		}
	})

	t.Run("a directory outside the store is accepted", func(t *testing.T) {
		m := NewManager(t.TempDir())
		dir := makeDirectoryMarketplace(t, "acme", "widget")

		ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceDirectory, Path: dir})
		if err != nil {
			t.Fatalf("AddMarketplace: %v", err)
		}
		if ref.Source.Path != dir || ref.InstallLocation != dir {
			t.Fatalf("ref = %+v, want it sourced at %q", ref, dir)
		}
	})
}

func TestAddMarketplace_RefusesAPinOnADirectorySource(t *testing.T) {
	m := NewManager(t.TempDir())
	source := plantCatalog(t, t.TempDir())
	for _, src := range []Source{
		{Kind: SourceDirectory, Path: source, Ref: "main"},
		{Kind: SourceDirectory, Path: source, Sha: "abc1234"},
	} {
		if _, err := m.AddMarketplace(context.Background(), "", src); !errors.Is(err, ErrMarketplaceSourcePinned) {
			t.Fatalf("AddMarketplace(%+v) error = %v, want ErrMarketplaceSourcePinned", src, err)
		}
	}
}

// git checkout treats an unmatched name as a pathspec. A ref that reuses a
// tracked path name must fail rather than silently leave the clone on its
// default branch while the marketplace records that ref.
func TestAddMarketplace_RefMatchingATrackedPathIsRejected(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "pathref")
	if err := os.MkdirAll(filepath.Join(repo, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "plugins", "marker"), []byte("tracked"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "plugins")
	gittest.Run(t, repo, "commit", "-qm", "track a path named like a ref")

	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "plugins"}); err == nil {
		t.Fatal("a ref naming a tracked path was checked out as a path instead of rejected")
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(mk) != 0 {
		t.Fatalf("marketplaces = %+v after a rejected ref, want none", mk)
	}
}

// A tag named origin/plugins must not stand in for a remote branch of that
// name: the target plugins still only matches a path and must be rejected.
func TestAddMarketplace_RefMatchingATrackedPathAndAnOriginTagIsRejected(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "pathandtag")
	if err := os.MkdirAll(filepath.Join(repo, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "plugins", "marker"), []byte("tracked"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "plugins")
	gittest.Run(t, repo, "commit", "-qm", "track a path named like a ref")
	gittest.Run(t, repo, "tag", "origin/plugins")

	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "plugins"}); err == nil {
		t.Fatal("a tag named origin/plugins let a path-only ref through")
	}
}

// A tag whose name embeds refs/heads/ must not stand in for the branch that
// namespace names: the target plugins still only matches a path.
func TestAddMarketplace_RefMatchingATrackedPathAndANamespaceTagIsRejected(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "pathandnamespacetag")
	if err := os.MkdirAll(filepath.Join(repo, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "plugins", "marker"), []byte("tracked"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "plugins")
	gittest.Run(t, repo, "commit", "-qm", "track a path named like a ref")
	gittest.Run(t, repo, "tag", "refs/heads/plugins")

	m := NewManager(t.TempDir())
	if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "plugins"}); err == nil {
		t.Fatal("a tag named refs/heads/plugins let a path-only ref through")
	}
}

// A source ref is a branch or tag name, not a fully qualified ref.
func TestAddMarketplace_RejectsAFullyQualifiedRef(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "qualified")
	m := NewManager(t.TempDir())
	for _, ref := range []string{"refs/heads/main", "refs/tags/v1"} {
		if _, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: ref}); !errors.Is(err, ErrSourceRefQualified) {
			t.Fatalf("AddMarketplace(%q) error = %v, want ErrSourceRefQualified", ref, err)
		}
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(mk) != 0 {
		t.Fatalf("marketplaces = %+v after a rejected qualified ref, want none", mk)
	}
}

// A branch and a tracked path can share a name. Checkout guessing must not
// decide which one wins: the recorded ref selects the branch even when git is
// configured not to guess a branch for an ambiguous name.
func TestAddMarketplace_BranchAndPathShareAName(t *testing.T) {
	skipWithoutGit(t)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "checkout.guess")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")

	repo := makeMarketplaceRepo(t, "branchname")
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "marker"), []byte("tracked"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "docs")
	gittest.Run(t, repo, "commit", "-qm", "track a path named like the branch")
	gittest.Run(t, repo, "checkout", "--quiet", "-b", "docs")
	advanceGitRepo(t, repo, "README.md", "on the docs branch")
	docsTip := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "checkout", "--quiet", "-")

	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "docs"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != docsTip {
		t.Fatalf("HEAD = %s, want the docs branch tip %s", got, docsTip)
	}
}

// The clone helpers must not depend on the ambient clone.defaultRemoteName:
// their ref resolution names origin explicitly.
func TestAddMarketplace_NonDefaultCloneRemoteName(t *testing.T) {
	skipWithoutGit(t)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "clone.defaultRemoteName")
	t.Setenv("GIT_CONFIG_VALUE_0", "upstream")

	repo := makeMarketplaceRepo(t, "remotename")
	gittest.Run(t, repo, "checkout", "--quiet", "-b", "docs")
	advanceGitRepo(t, repo, "README.md", "on the docs branch")
	docsTip := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "checkout", "--quiet", "-")

	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "docs"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != docsTip {
		t.Fatalf("HEAD = %s, want the docs branch tip %s", got, docsTip)
	}
}

// The plugin store's own directories are its to rewrite: a fetch clears
// .staging, a swap deletes .old, the marketplaces dir holds every other
// marketplace's clone, and the cache holds materialized plugins. A directory
// source pointed at any of them registers a marketplace against files the next
// add, refresh or re-source destroys.
func TestEditMarketplace_RefusesADirectorySourceInsideTheStore(t *testing.T) {
	inStore := []struct {
		what string
		path func(m *Manager) string
	}{
		{"the fetch's staging directory", func(m *Manager) string { return m.marketplaceDir(stagingCloneName) }},
		{"the swap's aside directory", func(m *Manager) string { return m.marketplaceDir(asideCloneName) }},
		{"another marketplace's clone", func(m *Manager) string { return m.marketplaceDir("beta") }},
		{"a plugin cache directory", func(m *Manager) string { return filepath.Join(m.cacheDir(), "acme", "widget", "deadsha") }},
	}
	for _, tc := range inStore {
		t.Run(tc.what, func(t *testing.T) {
			m := NewManager(t.TempDir())
			ctx := context.Background()
			mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: makeDirectoryMarketplace(t, "acme", "widget")})
			before := readStoreFile(t, m.marketplacesFile())
			source := plantCatalog(t, tc.path(m))

			_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceDirectory, Path: source})
			if !errors.Is(err, ErrMarketplaceSourceInStore) {
				t.Fatalf("source %s = %v, want ErrMarketplaceSourceInStore", source, err)
			}
			// The refusal comes before the staging directory is cleared, so a
			// source there outlives the call that would have registered it.
			if _, err := os.Stat(filepath.Join(source, ".claude-plugin", "marketplace.json")); err != nil {
				t.Fatalf("the refused source did not survive: %v", err)
			}
			if got := readStoreFile(t, m.marketplacesFile()); got != before {
				t.Fatalf("%s changed after a refused edit:\n%s", marketplacesFileName, got)
			}
		})
	}

	// filepath.Abs("") is the process's working directory, which is a store
	// path for nobody and a marketplace for almost nobody.
	t.Run("an empty path is refused", func(t *testing.T) {
		m := NewManager(t.TempDir())
		ctx := context.Background()
		mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: makeDirectoryMarketplace(t, "acme", "widget")})

		if _, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceDirectory}); !errors.Is(err, ErrMarketplaceSourceInStore) {
			t.Fatalf("an empty source path = %v, want ErrMarketplaceSourceInStore", err)
		}
	})

	t.Run("a directory outside the store is accepted", func(t *testing.T) {
		m := NewManager(t.TempDir())
		ctx := context.Background()
		mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: makeDirectoryMarketplace(t, "acme", "widget")})
		moved := makeDirectoryMarketplace(t, "acme", "widget")

		ref, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceDirectory, Path: moved})
		if err != nil {
			t.Fatalf("EditMarketplace: %v", err)
		}
		if ref.Source.Path != moved || ref.InstallLocation != moved {
			t.Fatalf("ref = %+v, want it sourced at %q", ref, moved)
		}
	})
}

func TestEditMarketplace_Refusals(t *testing.T) {
	m, ctx := newManagerCtx(t)
	for _, name := range []string{"acme", "beta"} {
		dir := makeDirectoryMarketplace(t, name, "widget")
		if _, err := m.AddMarketplace(ctx, "", Source{Kind: SourceDirectory, Path: dir}); err != nil {
			t.Fatalf("AddMarketplace %s: %v", name, err)
		}
	}
	if _, err := m.EditMarketplace(ctx, "acme", "beta", nil); !errors.Is(err, ErrMarketplaceExists) {
		t.Fatalf("rename onto a taken name = %v, want ErrMarketplaceExists", err)
	}
	if _, err := m.EditMarketplace(ctx, "nope", "x", nil); !errors.Is(err, ErrMarketplaceNotFound) {
		t.Fatalf("unknown marketplace = %v, want ErrMarketplaceNotFound", err)
	}
	if _, err := m.EditMarketplace(ctx, "acme", "../escape", nil); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("a traversing name = %v, want ErrInvalidName", err)
	}
}

// A rename is refused a name that collides with the edit's own machinery: the
// two fixed scratch directories it renames through, and the '@' that separates
// plugin from marketplace in a registry key. Each is a legal path component, so
// nothing downstream would object — the clone would be renamed onto the
// directory the next re-source stages into, and a plugin installed from a
// marketplace whose name carries an '@' would key an entry no lookup splitting
// at the last '@' can find.
func TestEditMarketplace_RenameRefusesTheScratchNamesAndAt(t *testing.T) {
	refused := []struct{ newName, want string }{
		{".staging", "scratch"},
		{".old", "scratch"},
		{"acme@corp", "'@'"},
	}
	for _, tc := range refused {
		t.Run(tc.newName, func(t *testing.T) {
			dir := makeDirectoryMarketplace(t, "acme", "widget")
			m := NewManager(t.TempDir())
			ctx := context.Background()
			mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
			regBefore := readStoreFileIfAny(m.registryPath())
			mkBefore := readStoreFileIfAny(m.marketplacesFile())

			_, err := m.EditMarketplace(ctx, "acme", tc.newName, nil)
			if !errors.Is(err, ErrInvalidName) {
				t.Fatalf("rename to %q = %v, want ErrInvalidName", tc.newName, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to name the rule (%q)", err, tc.want)
			}
			if _, err := os.Stat(m.marketplaceDir(tc.newName)); err == nil {
				t.Fatalf("a directory appeared under %q", tc.newName)
			}
			if got := readStoreFileIfAny(m.registryPath()); got != regBefore {
				t.Fatalf("%s changed after a refused rename:\n%s", registryFileName, got)
			}
			if got := readStoreFileIfAny(m.marketplacesFile()); got != mkBefore {
				t.Fatalf("%s changed after a refused rename:\n%s", marketplacesFileName, got)
			}
		})
	}
}

func TestEditMarketplace_NoOpReturnsTheCurrentRef(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	m, ctx := newManagerCtx(t)
	before, err := m.AddMarketplace(ctx, "", Source{Kind: SourceDirectory, Path: dir})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	same := Source{Kind: SourceDirectory, Path: dir}
	after, err := m.EditMarketplace(ctx, "acme", "acme", &same)
	if err != nil {
		t.Fatalf("EditMarketplace: %v", err)
	}
	if after != before {
		t.Fatalf("a no-op edit changed the ref: %+v → %+v", before, after)
	}
}

// A rename moves exactly the entries keyed "@<oldName>", whatever else the
// key holds: a plugin's own '@' sits before that last one and parses back
// intact. An orphan a removed marketplace left under the target key loses to
// the entry moving onto it, and an install path follows the cache directory
// only when one moved.
func TestRekeyRegistry(t *testing.T) {
	oldCache, newCache := filepath.Join("cache", "acme"), filepath.Join("cache", "beta")
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", "acme"):    {{InstallPath: filepath.Join(oldCache, "widget", "abc")}},
		registryKey("wid@get", "acme"):   {{InstallPath: filepath.Join(oldCache, "wid@get", "abc")}},
		registryKey("other", "zeta"):     {{InstallPath: filepath.Join("cache", "zeta", "other", "def")}},
		registryKey("elsewhere", "acme"): {{InstallPath: filepath.Join("somewhere", "else")}},
		// An orphan a removed marketplace named beta left behind: removal drops
		// the registration but not the registry entries, so the rename target's
		// key is already taken and the live install has to win it.
		registryKey("widget", "beta"): {{InstallPath: filepath.Join(newCache, "widget", "ghost")}},
	}}
	got := rekeyRegistry(reg, registryKeyOwners(reg, Marketplaces{"acme": {}, "beta": {}, "zeta": {}}), "acme", "beta", oldCache, newCache)
	for _, plugin := range []string{"widget", "wid@get", "elsewhere"} {
		if _, still := got.Plugins[registryKey(plugin, "acme")]; still {
			t.Fatalf("old key %s survived", registryKey(plugin, "acme"))
		}
	}
	if p := got.Plugins[registryKey("widget", "beta")][0].InstallPath; p != filepath.Join(newCache, "widget", "abc") {
		t.Fatalf("InstallPath = %q, want the moved entry to beat the orphan already under that key", p)
	}
	if p := got.Plugins[registryKey("wid@get", "beta")][0].InstallPath; p != filepath.Join(newCache, "wid@get", "abc") {
		t.Fatalf("a plugin whose name carries '@' = %q, want it moved with its path", p)
	}
	if p := got.Plugins[registryKey("other", "zeta")][0].InstallPath; p != filepath.Join("cache", "zeta", "other", "def") {
		t.Fatalf("an unrelated entry changed: %q", p)
	}
	if p := got.Plugins[registryKey("elsewhere", "beta")][0].InstallPath; p != filepath.Join("somewhere", "else") {
		t.Fatalf("a path outside the cache changed: %q", p)
	}
	if got.Version != 2 {
		t.Fatalf("Version = %d", got.Version)
	}

	// With no cache directory moved, the keys move and every path stays.
	unmoved := rekeyRegistry(reg, registryKeyOwners(reg, Marketplaces{"acme": {}, "beta": {}, "zeta": {}}), "acme", "beta", "", "")
	if p := unmoved.Plugins[registryKey("widget", "beta")][0].InstallPath; p != filepath.Join(oldCache, "widget", "abc") {
		t.Fatalf("InstallPath = %q, want it left under the cache directory that did not move", p)
	}
}

// A key can end in more than one recorded name, and the longest is the
// marketplace it belongs to: migrating the shorter name has to leave the longer
// one's entries alone, or the longer marketplace's own migration later finds no
// keys matching it and its installs are silently reassigned.
func TestRekeyRegistry_ALongerRecordedNameKeepsItsKeys(t *testing.T) {
	mk := Marketplaces{"z": {}, "y@z": {}, "x@y@z": {}}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("plug", "z"):     {{InstallPath: "cache/z/plug/abc"}},
		registryKey("plug", "y@z"):   {{InstallPath: "cache/y@z/plug/abc"}},
		registryKey("wid@x", "y@z"):  {{InstallPath: "cache/y@z/wid@x/abc"}},
		registryKey("plug", "x@y@z"): {{InstallPath: "cache/x@y@z/plug/abc"}},
	}}

	got := rekeyRegistry(reg, registryKeyOwners(reg, mk), "z", "z-moved", "", "")
	for _, kept := range []string{
		registryKey("plug", "y@z"),
		registryKey("wid@x", "y@z"),
		registryKey("plug", "x@y@z"),
	} {
		if _, still := got.Plugins[kept]; !still {
			t.Fatalf("%s was taken by the migration of the shorter name; keys = %v", kept, got.Plugins)
		}
	}
	if _, moved := got.Plugins[registryKey("plug", "z-moved")]; !moved {
		t.Fatalf("keys = %v, want the shorter name's own key moved", got.Plugins)
	}
}

// Ownership is taken once for a pass, from the store as found. A rename writes
// a key under the name it took, and if ownership were recomputed against the
// names as they stand, a later rename whose name happens to match that key's
// suffix would claim it and assign its plugin and install path to the wrong
// marketplace.
func TestRekeyRegistry_KeepsOwnershipAcrossARenameInTheSamePass(t *testing.T) {
	mk := Marketplaces{"x@y": {}, "get@x-y": {}}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		"wid@get@x@y": {{InstallPath: "cache/x@y/wid@get/abc"}},
	}}
	owners := registryKeyOwners(reg, mk)

	// The first rename writes "wid@get@x-y", whose suffix "get@x-y" matches
	// another recorded name: this is the hazard the pass must not walk into.
	after := rekeyRegistry(reg, owners, "x@y", "x-y", "", "")
	if _, ok := after.Plugins["wid@get@x-y"]; !ok {
		t.Fatalf("keys = %v, want the key moved onto the name the rename took", after.Plugins)
	}
	if recomputed, _ := registryKeyOwner("wid@get@x-y", mk); recomputed != "get@x-y" {
		t.Fatalf("fixture no longer models the hazard: recomputing would name %q", recomputed)
	}

	// The second rename must leave it with the name it was keyed under.
	after = rekeyRegistry(after, owners, "get@x-y", "get-x-y", "", "")
	if _, stolen := after.Plugins["wid@get-x-y"]; stolen {
		t.Fatalf("keys = %v, want the key left with the name the first rename wrote", after.Plugins)
	}
	if _, kept := after.Plugins["wid@get@x-y"]; !kept {
		t.Fatalf("keys = %v, want the key kept under the name the first rename wrote", after.Plugins)
	}
}

// An explicit refresh of a marketplace pinned to a tag or a sha (its clone is
// on a detached HEAD, which a pull cannot move) neither pulls nor reclones; it
// confirms the pinned catalog current (#3844).
func TestRefreshMarketplace_APinnedCloneIsNotRecloned(t *testing.T) {
	skipWithoutGit(t)
	tagRepo := makeMarketplaceRepo(t, "tagged")
	gittest.Run(t, tagRepo, "tag", "v1")
	shaRepo := makeMarketplaceRepo(t, "pinned")
	head := gittest.Run(t, shaRepo, "rev-parse", "HEAD")
	m := NewManager(t.TempDir())
	for _, src := range []Source{{Kind: SourceURL, URL: tagRepo, Ref: "v1"}, {Kind: SourceURL, URL: shaRepo, Sha: head}} {
		if _, err := m.AddMarketplace(context.Background(), "", src); err != nil {
			t.Fatalf("AddMarketplace %s: %v", src.URL, err)
		}
	}
	realClone, realPull := marketplaceGitClone, marketplaceGitPull
	t.Cleanup(func() { marketplaceGitClone, marketplaceGitPull = realClone, realPull })
	gits := 0
	marketplaceGitClone = func(ctx context.Context, url, dir, ref, sha string) error {
		gits++
		return realClone(ctx, url, dir, ref, sha)
	}
	marketplaceGitPull = func(ctx context.Context, dir string) error {
		gits++
		return realPull(ctx, dir)
	}
	later := time.Now().Add(time.Hour).UTC()
	m.Now = func() time.Time { return later }
	for _, name := range []string{"tagged", "pinned"} {
		if err := m.RefreshMarketplace(context.Background(), name); err != nil {
			t.Fatalf("RefreshMarketplace %s: %v", name, err)
		}
	}
	if gits != 0 {
		t.Fatalf("refreshing pinned marketplaces ran %d pulls or clones, want none", gits)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tagged", "pinned"} {
		if !mk[name].LastUpdated.Equal(later) {
			t.Fatalf("%s LastUpdated = %v, want the refresh's time %v", name, mk[name].LastUpdated, later)
		}
	}
}

// A refresh that brings nothing new still confirms the catalog current
// (LastUpdated, which doctor's staleness warning reads), but reports no store
// change: nothing is broadcast and no update check's answers are retired.
// One that pulls a change reports it.
func TestRefreshMarketplace_ANoOpRefreshReportsNoChange(t *testing.T) {
	skipWithoutGit(t)
	src := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: src})
	reports := recordStoreChanges(m)
	later := time.Now().Add(time.Hour).UTC()
	m.Now = func() time.Time { return later }
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 0 {
		t.Fatalf("a refresh that pulled nothing reported %v", *reports)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !mk["acme"].LastUpdated.Equal(later) {
		t.Fatalf("LastUpdated = %v, want the no-op refresh's time %v", mk["acme"].LastUpdated, later)
	}
	advanceGitRepo(t, src, "README.md", "new upstream content")
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 1 || !(*reports)[0].Marketplaces {
		t.Fatalf("a refresh that pulled a change reported %v, want one marketplaces change", *reports)
	}
}

// Removing a marketplace removes its clone's lock file, so the lock
// directory does not keep one for every name ever removed.
func TestRemoveMarketplace_RemovesItsCloneLockFile(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: makeMarketplaceRepo(t, "acme")})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	lockFile, err := m.cloneLockPath(ref.InstallLocation)
	if err != nil {
		t.Fatalf("cloneLockPath: %v", err)
	}
	if _, err := os.Stat(lockFile); err != nil {
		t.Fatalf("adding a marketplace left no clone lock file to remove: %v", err)
	}
	if err := m.RemoveMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RemoveMarketplace: %v", err)
	}
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Fatalf("clone lock file survived the marketplace's removal: %v", err)
	}
}

// A pinned marketplace whose clone is broken is repaired by a refresh, as
// doctor's remediation says: only an intact pinned clone is left as it is.
func TestRefreshMarketplace_ABrokenPinnedCloneIsRecloned(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "tagged")
	gittest.Run(t, repo, "tag", "v1")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "v1"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	catalog := filepath.Join(ref.InstallLocation, ".claude-plugin", "marketplace.json")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := m.RefreshMarketplace(context.Background(), "tagged"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if _, err := os.Stat(catalog); err != nil {
		t.Fatalf("refreshing a pinned marketplace with no catalog left it broken: %v", err)
	}
}

// A marketplace that pins nothing but whose clone was left on a detached
// HEAD is not taken for pinned: a refresh puts it back on its branch.
func TestRefreshMarketplace_AnUnpinnedDetachedCloneIsRepaired(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	gittest.Run(t, ref.InstallLocation, "checkout", "--quiet", "--detach")
	advanceGitRepo(t, repo, "README.md", "new upstream content")
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ref.InstallLocation, "README.md")); err != nil || string(b) != "new upstream content" {
		t.Fatalf("a detached unpinned clone was not refreshed: %q, %v", b, err)
	}
}

// A refresh that had to reclone a wedged clone reports a change even when the
// fresh clone lands on the same commit: the files it replaced were not what
// the commit holds.
func TestRefreshMarketplace_AHealingRecloneReportsAChange(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: makeMarketplaceRepo(t, "acme")})
	realPull := marketplaceGitPull
	t.Cleanup(func() { marketplaceGitPull = realPull })
	marketplaceGitPull = func(context.Context, string) error { return errors.New("wedged") }
	reports := recordStoreChanges(m)
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 1 || !(*reports)[0].Marketplaces {
		t.Fatalf("a healing reclone reported %v, want one marketplaces change", *reports)
	}
}

// A pinned clone moved off its pin is put back on it, never pulled along the
// branch it was moved to: a sha pin checked out on a branch, and a tag pin
// whose HEAD was moved to a later commit.
func TestRefreshMarketplace_APinnedCloneMovedOffItsPinIsPutBack(t *testing.T) {
	skipWithoutGit(t)
	shaRepo := makeMarketplaceRepo(t, "pinned")
	pin := gittest.Run(t, shaRepo, "rev-parse", "HEAD")
	advanceGitRepo(t, shaRepo, "README.md", "after the pin")
	tagRepo := makeMarketplaceRepo(t, "tagged")
	gittest.Run(t, tagRepo, "tag", "v1")
	tagged := gittest.Run(t, tagRepo, "rev-parse", "HEAD")
	advanceGitRepo(t, tagRepo, "README.md", "after the tag")
	later := gittest.Run(t, tagRepo, "rev-parse", "HEAD")
	m := NewManager(t.TempDir())
	shaRef, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: shaRepo, Sha: pin})
	if err != nil {
		t.Fatalf("AddMarketplace pinned: %v", err)
	}
	tagRef, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: tagRepo, Ref: "v1"})
	if err != nil {
		t.Fatalf("AddMarketplace tagged: %v", err)
	}
	gittest.Run(t, shaRef.InstallLocation, "checkout", "--quiet", "-B", "main", "origin/HEAD")
	gittest.Run(t, tagRef.InstallLocation, "checkout", "--quiet", "--detach", later)
	for name, want := range map[string]string{"pinned": pin, "tagged": tagged} {
		if err := m.RefreshMarketplace(context.Background(), name); err != nil {
			t.Fatalf("RefreshMarketplace %s: %v", name, err)
		}
		loc := shaRef.InstallLocation
		if name == "tagged" {
			loc = tagRef.InstallLocation
		}
		if got := gittest.Run(t, loc, "rev-parse", "HEAD"); got != want {
			t.Fatalf("%s HEAD after refresh = %s, want its pin %s", name, got, want)
		}
	}
}

// A sha pin written in upper case is the same commit as the clone's HEAD, so
// an intact clone is left as it is.
func TestRefreshMarketplace_AnUpperCaseShaPinIsIntact(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "pinned")
	pin := strings.ToUpper(gittest.Run(t, repo, "rev-parse", "HEAD"))
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: repo, Sha: pin})
	reports := recordStoreChanges(m)
	if err := m.RefreshMarketplace(context.Background(), "pinned"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 0 {
		t.Fatalf("refreshing an intact upper-case sha pin reported %v, want no change", *reports)
	}
}

// A ref that names both a tag and a branch other than the default is checked
// out at the tag, as git checkout resolves it, so it is a pin: an intact
// clone at the tag is left as it is.
func TestRefreshMarketplace_ARefNamingATagAndABranchIsTheTagsPin(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "shadowed")
	gittest.Run(t, repo, "tag", "rel")
	tagged := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "branch", "rel")
	gittest.Run(t, repo, "checkout", "--quiet", "rel")
	advanceGitRepo(t, repo, "README.md", "on the rel branch")
	gittest.Run(t, repo, "checkout", "--quiet", "-")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "rel"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != tagged {
		t.Fatalf("the clone checked out %s, want the tag's %s (the fixture assumes checkout prefers the tag)", got, tagged)
	}
	reports := recordStoreChanges(m)
	if err := m.RefreshMarketplace(context.Background(), "shadowed"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 0 {
		t.Fatalf("refreshing an intact tag pin reported %v, want no change", *reports)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != tagged {
		t.Fatalf("HEAD after refresh = %s, want the tag's %s", got, tagged)
	}
}

// A ref that names a branch is not a pin: a refresh follows the branch's tip.
func TestRefreshMarketplace_ABranchRefFollowsItsTip(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "branching")
	gittest.Run(t, repo, "checkout", "--quiet", "-b", "release")
	advanceGitRepo(t, repo, "README.md", "release one")
	firstTip := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "checkout", "--quiet", "-")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "release"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != firstTip {
		t.Fatalf("the clone is at %s, want the release branch tip %s", got, firstTip)
	}

	gittest.Run(t, repo, "checkout", "--quiet", "release")
	advanceGitRepo(t, repo, "README.md", "release two")
	nextTip := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "checkout", "--quiet", "-")
	if err := m.RefreshMarketplace(context.Background(), "branching"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != nextTip {
		t.Fatalf("HEAD after refresh = %s, want the moved release tip %s", got, nextTip)
	}
}

// A clone whose branch check fails for a reason other than a missing ref is
// not taken for pinned: the check refreshes it and warns of the failure.
func TestCheckUpdates_ABranchCheckThatFailsIsNotAPin(t *testing.T) {
	f := installURLPlugin(t, unpinned)
	mk, err := f.m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref := mk["acme"]
	ref.Source.Ref = "main"
	mk["acme"] = ref
	if err := f.m.writeMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ref.InstallLocation, ".git", "config"), []byte("[broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkThenList(t, f.m)
	if w := f.warnings(); !strings.Contains(w, `refreshing marketplace "acme"`) {
		t.Fatalf("a marketplace whose branch check failed was skipped without a warning: %q", w)
	}
}

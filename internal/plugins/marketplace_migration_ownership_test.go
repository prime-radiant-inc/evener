package plugins

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A recorded name that is not a path component derives directories outside
// the store — <marketplaces>/../../escape is a sibling of the store root, not
// a clone — so the migration renames the record and its keys and moves
// nothing, leaving whatever the bogus paths name exactly where it was.
func TestMarketplaceNameMigration_MovesNothingForATraversingName(t *testing.T) {
	const recorded = "../../escape"
	m, _ := newQuietManager(t)
	outside := filepath.Join(filepath.Dir(m.Root), "escape")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keepme"), []byte("not the store's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.cacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{recorded: {
		Source:      Source{Kind: SourceURL, URL: "https://example.invalid/escape.git"},
		LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}
	planted := InstallEntry{
		InstallPath: filepath.Join(outside, "widget"),
		Version:     "1.0.0",
		Enabled:     true,
		Source:      Source{Kind: SourceGitHub, Repo: "o/widget"},
	}
	if err := m.saveRegistry(Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", recorded): {planted},
	}}); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "escape")
	if ref.InstallLocation != "" {
		t.Fatalf("InstallLocation = %q, want the unfetched entry left unfetched", ref.InstallLocation)
	}
	mustExist(t, filepath.Join(outside, "keepme"))
	mustNotExist(t, m.marketplaceDir("escape"))
	mustNotExist(t, filepath.Join(m.cacheDir(), "escape"))
	reg := mustLoadRegistry(t, m)
	if got := installedAt(t, reg, registryKey("widget", "escape")); got != planted {
		t.Fatalf("entry = %+v, want it re-keyed and otherwise as planted: %+v", got, planted)
	}
	if _, still := reg.Plugins[registryKey("widget", recorded)]; still {
		t.Fatal("the old registry key survived")
	}
}

// A traversing name derives its clone path outside the store, and an older
// evener that fetched the entry recorded that outside path as its install
// location. Nothing out there is the store's to move, so the migration leaves
// it and drops the location instead: the entry is unfetched, and the next
// fetch clones under the new name, inside the store, rather than pulling and
// swapping over a directory the store never made.
func TestMarketplaceNameMigration_UnfetchesAGitBackedTraversingName(t *testing.T) {
	const recorded = "../../escape"
	m, _ := newQuietManager(t)
	outside := plantCatalog(t, m.marketplaceDir(recorded))
	if err := os.WriteFile(filepath.Join(outside, "keepme"), []byte("not the store's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{recorded: {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/escape.git"},
		InstallLocation: outside,
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "escape")
	if ref.InstallLocation != "" {
		t.Fatalf("InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}
	mustExist(t, filepath.Join(outside, "keepme"))
	mustNotExist(t, m.marketplaceDir("escape"))

	origClone := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = origClone })
	marketplaceGitClone = func(_ context.Context, _, dest, _, _ string) error {
		plantCatalog(t, dest)
		return nil
	}
	if err := m.RefreshMarketplace(context.Background(), "escape"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("escape"), ".claude-plugin", "marketplace.json"))
	mustExist(t, filepath.Join(outside, "keepme"))
}

// A directory-sourced marketplace's install location is the user's own source
// path, and every such path is outside the store. Dropping it would unfetch a
// marketplace the store never fetched, so the migration keeps it whatever the
// recorded name derives.
func TestMarketplaceNameMigration_KeepsADirectorySourcesPathForATraversingName(t *testing.T) {
	const recorded = "../../escape"
	m, _ := newQuietManager(t)
	dir := makeDirectoryMarketplace(t, "escape", "widget")
	if err := m.saveMarketplaces(Marketplaces{recorded: {
		Source:          Source{Kind: SourceDirectory, Path: dir},
		InstallLocation: dir,
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "escape")
	if ref.InstallLocation != dir {
		t.Fatalf("InstallLocation = %q, want the source path %q", ref.InstallLocation, dir)
	}
	mustExist(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"))
}

// A nested clone moves to a valid namespace, while its published cache stays
// at the path existing sessions selected.
func TestMarketplaceNameMigration_MovesANestedCloneButPreservesCache(t *testing.T) {
	m, _ := newQuietManager(t)
	nested := plantLegacyMarketplace(t, m, "a/b", "widget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, filepath.Join(m.marketplacesDir(), "a", "b"))
	mustExist(t, nested)

	reg := mustLoadRegistry(t, m)
	entry := installedAt(t, reg, registryKey("widget", "a-b"))
	if want := m.pluginCacheDir("a/b", "widget", "sha1"); entry.InstallPath != want {
		t.Fatalf("InstallPath = %q, want %q", entry.InstallPath, want)
	}
	mustExist(t, entry.InstallPath)
}

// A valid parent owns the nested clone. Migration leaves that clone and all
// published caches alone, then records the child under a valid logical name.
func TestMarketplaceNameMigration_LeavesAnotherMarketplacesNestedDirs(t *testing.T) {
	m, _ := newQuietManager(t)
	pluginB := plantLegacyMarketplace(t, m, "a", "b")
	plantLegacyMarketplace(t, m, "a/b", "widget")
	marker := filepath.Join(m.marketplaceDir("a"), "b", "keepme")
	if err := os.WriteFile(marker, []byte("marketplace a's"), 0o644); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	mustExist(t, marker)
	mustExist(t, pluginB)
	items, err := m.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("List = %+v, want b@a and widget@a-b", items)
	}
	if b := items[0]; b.Plugin != "b" || b.Marketplace != "a" || b.Broken {
		t.Fatalf("b from a lists as %+v, want it installed and whole", b)
	}
	if widget := items[1]; widget.Plugin != "widget" || widget.Marketplace != "a-b" || widget.Broken {
		t.Fatalf("widget from a-b lists as %+v, want it installed and whole", widget)
	}

	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a and a-b", mk)
	}
	if want := m.marketplaceDir("a"); mk["a"].InstallLocation != want {
		t.Fatalf("a's InstallLocation = %q, want %q", mk["a"].InstallLocation, want)
	}
	ref, ok := mk["a-b"]
	if !ok {
		t.Fatalf("a-b not registered: %v", mk)
	}
	if ref.InstallLocation != "" {
		t.Fatalf("a-b's InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}
	mustNotExist(t, m.marketplaceDir("a-b"))

	reg := mustLoadRegistry(t, m)
	if got, want := installedAt(t, reg, registryKey("widget", "a-b")).InstallPath, m.pluginCacheDir("a/b", "widget", "sha1"); got != want {
		t.Fatalf("widget's InstallPath = %q, want its own plugin cache at %q", got, want)
	}
	mustExist(t, filepath.Join(m.cacheDir(), "a", "b", "widget"))
	if got := installedAt(t, reg, registryKey("b", "a")).InstallPath; got != pluginB {
		t.Fatalf("b's InstallPath = %q, want it untouched at %q", got, pluginB)
	}
}

// A blocked name's plugin caches remain useful at their original nested
// paths. GC retains them even though that layout predates the valid name.
func TestMarketplaceNameMigration_PreservesTheOwnPluginCachesOfABlockedName(t *testing.T) {
	m, _ := newQuietManager(t)
	pluginP := plantLegacyMarketplace(t, m, "a", "p")
	plantLegacyMarketplace(t, m, "a/b", "widget")

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	want := []string{
		"p@a installed at " + pluginP,
		"widget@a-b installed at " + m.pluginCacheDir("a/b", "widget", "sha1"),
	}
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	mustExist(t, filepath.Join(m.cacheDir(), "a", "b", "widget"))
	// Marketplace a keeps every directory of its own: the clone holding
	// a/b's, and its own plugin's cache beside the one that left.
	mustExist(t, filepath.Join(m.marketplaceDir("a"), "b", ".claude-plugin", "marketplace.json"))
	mustExist(t, pluginP)

	removed, err := m.Gc(context.Background())
	if err != nil {
		t.Fatalf("Gc: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("Gc removed %v, want every install the migration left kept", removed)
	}
	mustExist(t, m.pluginCacheDir("a/b", "widget", "sha1"))
}

// A name that cleans to another marketplace's own directories derives exactly
// them: "./x" beside a valid "x" joins to x's clone and x's plugin cache.
// Renaming those would leave x recording a clone that is no longer there and
// its plugins pointing at moved paths, so the migration takes a numbered name
// and moves nothing.
func TestMarketplaceNameMigration_LeavesTheDirsADotNameAliases(t *testing.T) {
	m, _ := newQuietManager(t)
	widget := plantLegacyMarketplace(t, m, "x", "widget")
	recorded, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	recorded["./x"] = MarketplaceRef{
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/x.git"},
		InstallLocation: m.marketplaceDir("./x"),
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(recorded); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("x"), ".claude-plugin", "marketplace.json"))
	mustExist(t, widget)
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want x and x-2", mk)
	}
	if want := m.marketplaceDir("x"); mk["x"].InstallLocation != want {
		t.Fatalf("x's InstallLocation = %q, want %q", mk["x"].InstallLocation, want)
	}
	ref, ok := mk["x-2"]
	if !ok {
		t.Fatalf("x-2 not registered: %v", mk)
	}
	if ref.InstallLocation != "" {
		t.Fatalf("x-2's InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}
	mustNotExist(t, m.marketplaceDir("x-2"))
	mustNotExist(t, filepath.Join(m.cacheDir(), "x-2"))

	reg := mustLoadRegistry(t, m)
	if got := installedAt(t, reg, registryKey("widget", "x")).InstallPath; got != widget {
		t.Fatalf("widget's InstallPath = %q, want it untouched at %q", got, widget)
	}
}

// A name cleaning to another marketplace's own cache ("./x" beside "x")
// derives that marketplace's plugin directories themselves, so one directory
// holds the one plugin both records name. It is the owner's rather than this
// entry's to take with the name — moving it would leave the owner's entry
// pointing where the files no longer are — and it already sits at the depth Gc
// reads, so both keys go on naming it where it is.
func TestMarketplaceNameMigration_LeavesAPluginCacheAnotherRecordInstallsIn(t *testing.T) {
	m, _ := newQuietManager(t)
	widget := plantLegacyMarketplace(t, m, "x", "widget")
	recorded, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	recorded["./x"] = MarketplaceRef{
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/dot-x.git"},
		InstallLocation: m.marketplaceDir("./x"),
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(recorded); err != nil {
		t.Fatal(err)
	}
	reg := mustLoadRegistry(t, m)
	// The one install both records hold: "./x" derives x's own cache, so an
	// older evener materialized its widget at exactly x's widget.
	reg.Plugins[registryKey("widget", "./x")] = []InstallEntry{{
		InstallPath: m.pluginCacheDir("./x", "widget", "sha1"),
		Version:     "1.0.0",
		Enabled:     true,
		Source:      Source{Kind: SourceGitHub, Repo: "o/widget"},
	}}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg = mustLoadRegistry(t, m)
	want := []string{
		"widget@x installed at " + widget,
		"widget@x-2 installed at " + widget,
	}
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	mustNotExist(t, filepath.Join(m.cacheDir(), "x-2"))
}

// Both refused names get valid logical records and separately moved clones.
// Their nested published caches stay at their original paths.
func TestMarketplaceNameMigration_MovesBothOfANestedRefusedPair(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a@b", "widget")
	plantLegacyMarketplace(t, m, "a@b/c", "gadget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@a-b and gadget@a-b-c alone", reg.Plugins)
	}
	for _, installed := range []struct{ plugin, marketplace, original string }{{"widget", "a-b", "a@b"}, {"gadget", "a-b-c", "a@b/c"}} {
		entry := installedAt(t, reg, registryKey(installed.plugin, installed.marketplace))
		mustExist(t, entry.InstallPath)
		if want := m.pluginCacheDir(installed.original, installed.plugin, "sha1"); entry.InstallPath != want {
			t.Fatalf("%s's InstallPath = %q, want %q", installed.plugin, entry.InstallPath, want)
		}
	}

	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and a-b-c", mk)
	}
	for _, name := range []string{"a-b", "a-b-c"} {
		ref, ok := mk[name]
		if !ok {
			t.Fatalf("%s not registered: %v", name, mk)
		}
		if want := m.marketplaceDir(name); ref.InstallLocation != want {
			t.Fatalf("%s's InstallLocation = %q, want %q", name, ref.InstallLocation, want)
		}
		mustExist(t, filepath.Join(m.marketplaceDir(name), ".claude-plugin", "marketplace.json"))
	}
	mustNotExist(t, filepath.Join(m.marketplaceDir("a-b"), "c"))
	mustNotExist(t, filepath.Join(m.marketplacesDir(), "a@b"))
}

// A name is not as deep as it is long: "a/b/.." is longer than "a/b" and
// resolves to <marketplaces>/a, the directory holding "a/b"'s clone. Migrating
// it first would carry that clone and that plugin cache off under a name
// deriving neither, leaving "a/b"'s record keyed to paths nothing holds. The
// descendant goes before its ancestor, and each record comes out holding the
// directory its own name derived.
func TestMarketplaceNameMigration_MigratesADescendantBeforeItsAncestor(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	plantLegacyMarketplace(t, m, "a/b/..", "gadget")
	marker := filepath.Join(m.marketplacesDir(), "a", "keepme")
	if err := os.WriteFile(marker, []byte("the parent directory's own"), 0o644); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	// Every plugin under the record whose cache holds its files: the clone
	// that moved out from under the parent took its own with it, and the
	// parent's plugins stayed in the parent.
	want := []string{
		"gadget@a-b-2 installed at " + m.pluginCacheDir("a/b/..", "gadget", "sha1"),
		"widget@a-b installed at " + m.pluginCacheDir("a/b", "widget", "sha1"),
	}
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}

	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and a-b-2 alone", mk)
	}
	if got := mk["a-b"].Source.URL; got != "https://example.invalid/widget.git" {
		t.Fatalf("a-b's source = %q, want the marketplace whose own clone moved there", got)
	}
	if got, want := mk["a-b-2"].InstallLocation, m.marketplaceDir("a-b-2"); got != want {
		t.Fatalf("a-b-2's InstallLocation = %q, want the parent directory, moved to %q", got, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("a-b-2"), "keepme"))
	mustNotExist(t, filepath.Join(m.marketplaceDir("a-b-2"), "b"))
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, filepath.Join(m.marketplacesDir(), "a"))
}

// The two relations at once, agreeing on one order: "a/b" holds the directory
// "a/b/.." derives, so it moves first, while every key of "x@a/b" ends in
// "@a/b" too, so it re-keys before "a/b" does. Each record comes out with its
// own keys, its own clone and its own plugin cache.
func TestMarketplaceNameMigration_OrdersADescendantAndAnAtSuffixTogether(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	plantLegacyMarketplace(t, m, "a/b/..", "gadget")
	plantLegacyMarketplace(t, m, "x@a/b", "gizmo")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	want := []string{
		"gadget@a-b-2 installed at " + m.pluginCacheDir("a/b/..", "gadget", "sha1"),
		"gizmo@x-a-b installed at " + m.pluginCacheDir("x@a/b", "gizmo", "sha1"),
		"widget@a-b installed at " + m.pluginCacheDir("a/b", "widget", "sha1"),
	}
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	if len(mk) != 3 {
		t.Fatalf("marketplaces = %v, want a-b, a-b-2 and x-a-b alone", mk)
	}
	for _, mkt := range []struct{ name, plugin string }{{"a-b", "widget"}, {"a-b-2", "gadget"}, {"x-a-b", "gizmo"}} {
		ref := mk[mkt.name]
		if want := "https://example.invalid/" + mkt.plugin + ".git"; ref.Source.URL != want {
			t.Fatalf("%s's source = %q, want %q, the marketplace whose own name derived it", mkt.name, ref.Source.URL, want)
		}
		if want := m.marketplaceDir(mkt.name); ref.InstallLocation != want {
			t.Fatalf("%s's InstallLocation = %q, want its own clone at %q", mkt.name, ref.InstallLocation, want)
		}
		mustExist(t, filepath.Join(m.marketplaceDir(mkt.name), ".claude-plugin", "marketplace.json"))
	}
	mustNotExist(t, filepath.Join(m.marketplacesDir(), "a"))
}

// The shape that reads as a contradiction until the directory relation is
// asked what it has to move: "../..@a/.." is a "@"-superstring of "a/..", so
// the keys want it to re-key first, and it resolves to the store root, the
// directory ancestor of the marketplaces directory "a/.." resolves to, so
// containment alone would want it to move last. Neither name has a directory
// of the store's — the marketplaces directory is not one, and the store root
// is above it — so the directory relation binds nothing here, the keys decide,
// and each record comes out holding its own.
func TestMarketplaceNameMigration_BindsTheDirectoryOrderToDirectoriesTheStoreHolds(t *testing.T) {
	m, _ := newQuietManager(t)
	widget := plantLegacyMarketplace(t, m, "a/..", "widget")
	gadget := plantLegacyMarketplace(t, m, "../..@a/..", "gadget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	want := []string{
		"gadget@..-a installed at " + gadget,
		"widget@a installed at " + widget,
	}
	reg := mustLoadRegistry(t, m)
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a and ..-a alone", mk)
	}
	for _, mkt := range []struct{ name, plugin string }{{"a", "widget"}, {"..-a", "gadget"}} {
		if got, want := mk[mkt.name].Source.URL, "https://example.invalid/"+mkt.plugin+".git"; got != want {
			t.Fatalf("%s's source = %q, want %q, the marketplace whose own name derived it", mkt.name, got, want)
		}
	}
}

// A store whose marketplaces directory is a symlink to another volume is
// still the store: containment is judged under that directory wherever it
// resolves, so a legacy name nesting inside it moves where it lives.
func TestMarketplaceNameMigration_MovesInsideASymlinkedMarketplacesDir(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, marketplacesDirName)); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root)
	m.Stderr = io.Discard
	plantLegacyMarketplace(t, m, "a/b", "widget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(elsewhere, "a-b", ".claude-plugin", "marketplace.json"))
	mustNotExist(t, filepath.Join(elsewhere, "a", "b"))

	reg := mustLoadRegistry(t, m)
	entry := installedAt(t, reg, registryKey("widget", "a-b"))
	if want := m.pluginCacheDir("a/b", "widget", "sha1"); entry.InstallPath != want {
		t.Fatalf("widget InstallPath = %q, want %q", entry.InstallPath, want)
	}
	mustExist(t, entry.InstallPath)
	mustExist(t, filepath.Join(m.cacheDir(), "a", "b"))
}

// A leftover clone under the derived name is a removed marketplace's unless a
// marker says a rename put it there. An entry the store never fetched has not
// even lost directories to a rename, so the numbered name is what it takes,
// as a rename onto residue always has.
func TestMarketplaceNameMigration_LeavesResidueForANeverFetchedName(t *testing.T) {
	m, _ := newQuietManager(t)
	leftover := plantCatalog(t, m.marketplaceDir("a-b"))
	if err := os.WriteFile(filepath.Join(leftover, "keepme"), []byte("a removed marketplace's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.saveMarketplaces(Marketplaces{"a/b": {
		Source:      Source{Kind: SourceURL, URL: "https://example.invalid/widget.git"},
		LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b-2")
	if ref.InstallLocation != "" {
		t.Fatalf("InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}
	mustExist(t, filepath.Join(leftover, "keepme"))
	mustExist(t, filepath.Join(leftover, ".claude-plugin", "marketplace.json"))
}

// Two refused names can derive the same new name from different directories:
// "a/./b" clones under <marketplaces>/a/b and "a\b" under <marketplaces>/a\b.
// They are two marketplaces the user added, not one recorded twice, so the
// second keeps its own record and its own source under the numbered name
// rather than folding into the first's.
func TestMarketplaceNameMigration_KeepsAMarketplaceThatOnlySharesTheDerivedName(t *testing.T) {
	const first, second = "a/./b", `a\b`
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	plantLegacyMarketplace(t, m, first, "widget")
	plantLegacyMarketplace(t, m, second, "zed")
	// What makes the second look like an alias the first already moved: a
	// store cleared by hand, so its own directories are gone.
	if err := os.RemoveAll(m.marketplaceDir(second)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(m.cacheDir(), second)); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and a-b-2", mk)
	}
	if got := mk["a-b"].Source.URL; got != "https://example.invalid/widget.git" {
		t.Fatalf("a-b's source = %q, want the marketplace whose directories moved there", got)
	}
	ref, ok := mk["a-b-2"]
	if !ok {
		t.Fatalf("marketplaces = %v, want the second marketplace renamed to a-b-2", mk)
	}
	if got := ref.Source.URL; got != "https://example.invalid/zed.git" {
		t.Fatalf("a-b-2's source = %q, want the second marketplace's own", got)
	}
	if strings.Contains(stderr.String(), "merged") {
		t.Fatalf("warning = %q, want the second marketplace renamed, not merged away", stderr.String())
	}
}

// A cache-move refusal cannot break automatic migration: there must be no
// cache-move attempt in the first place. The clone still takes the new name.
func TestMarketplaceNameMigration_NeverAttemptsAPublishedCacheMove(t *testing.T) {
	m, _ := newQuietManager(t)
	path := plantLegacyMarketplace(t, m, "a/b", "widget")
	before := snapshotMigrationTree(t, path)
	attempts := 0
	orig := marketplaceRename
	t.Cleanup(func() { marketplaceRename = orig })
	marketplaceRename = func(from, to string) error {
		if to == filepath.Join(m.cacheDir(), "a-b") {
			attempts++
			return errors.New("boom")
		}
		return orig(from, to)
	}

	_, err := m.ListMarketplaces(context.Background())
	marketplaceRename = orig
	if err != nil || attempts != 0 {
		t.Fatalf("migration err=%v, cache move attempts=%d", err, attempts)
	}
	assertMigrationTree(t, before)
	mustNotExist(t, renameMarkerFile(m))
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir("a/b"))
	mustExist(t, m.pluginCacheDir("a/b", "widget", "sha1"))
	mustNotExist(t, filepath.Join(m.cacheDir(), "a-b"))
}

// A name goes before another wherever a directory of its own sits inside one of
// that other's. Both directories the store derives are asked, because either can
// nest alone: a symlink under the cache nests a cache inside another's while the
// clones stay siblings, and the outer cache's move would carry the inner one's
// files away just as the clone's would.
func TestMarketplaceNameMigration_OrdersByACacheNestedThroughASymlink(t *testing.T) {
	m, _ := newQuietManager(t)
	for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Two names whose clones are siblings while the second reaches its cache
	// through a symlink into the first's.
	for _, name := range []string{"a@b", "c@d"} {
		if err := os.MkdirAll(m.marketplaceDir(name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	inner := filepath.Join(m.cacheDir(), "a@b", "inner")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inner, filepath.Join(m.cacheDir(), "c@d")); err != nil {
		t.Fatal(err)
	}

	order, err := m.migrationOrder([]string{"a@b", "c@d"})
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "c@d" {
		t.Fatalf("order = %v, want the marketplace whose cache sits inside the other's to go first", order)
	}
}

// A cache symlink makes one plugin directory reachable under two strings, and
// the guard that keeps a rename from taking another key's directory has to ask
// the disk rather than compare the strings: otherwise a refused name's rename
// moves the owner's live cache and leaves its record pointing at nothing.
func TestMarketplaceNameMigration_ACacheSymlinkDoesNotLetARenameTakeAnotherKeysPluginDir(t *testing.T) {
	m, _ := newQuietManager(t)
	widget := plantLegacyMarketplace(t, m, "a", "widget")
	// A refused name whose cache reaches a's through a symlink.
	if err := os.Symlink(filepath.Join(m.cacheDir(), "a"), filepath.Join(m.cacheDir(), "alias@")); err != nil {
		t.Fatal(err)
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	mk["alias@"] = MarketplaceRef{
		Source:          mk["a"].Source,
		InstallLocation: m.marketplaceDir("alias@"),
		LastUpdated:     time.Date(2031, 4, 2, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	reg := mustLoadRegistry(t, m)
	reg.Plugins[registryKey("widget", "alias@")] = []InstallEntry{{
		InstallPath: filepath.Join(m.cacheDir(), "alias@", "widget", "sha1"),
		Version:     "1.0.0",
		Enabled:     true,
		Source:      Source{Kind: SourceGitHub, Repo: "o/widget"},
	}}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}

	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	// The owner's install is still where its record says it is.
	mustExist(t, widget)
	reg = mustLoadRegistry(t, m)
	for key, entries := range reg.Plugins {
		for _, entry := range entries {
			if _, err := os.Stat(entry.InstallPath); err != nil {
				t.Fatalf("%s points at %s, which does not exist: %v", key, entry.InstallPath, err)
			}
		}
	}
}

// A legacy name can be long overall while every one of its components is legal,
// and then its directories really are in the store and have to move. Judging the
// whole name by its total length would strand them under a path nothing derives.
func TestMarketplaceNameMigration_ALongNameOfLegalComponentsMovesItsDirectories(t *testing.T) {
	m, _ := newQuietManager(t)
	name := strings.Repeat("c", 200) + "/" + strings.Repeat("d", 200)
	plantLegacyMarketplace(t, m, name, "widget")

	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref := onlyMarketplace(t, mk, "marketplace")
	if want := m.marketplaceDir("marketplace"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want the clone moved to %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("marketplace"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir(name))
}

// Only a marker names a rename. What else sits under the derived name is
// residue a removed marketplace left — its clone, its plugin cache and its
// registry keys all outlive it (refuseLeftoversUnder) — and it is the same
// picture an interrupted rename leaves, so an entry whose own directories a
// hand-cleared store took away steps over it onto the numbered name rather
// than claiming another marketplace's working tree and installs as its own.
func TestMarketplaceNameMigration_LeavesResidueThatNoMarkerNames(t *testing.T) {
	const recorded = "a/b"
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, recorded, "widget")
	if err := os.RemoveAll(m.marketplaceDir(recorded)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(m.cacheDir(), recorded)); err != nil {
		t.Fatal(err)
	}
	residue := plantCatalog(t, m.marketplaceDir("a-b"))
	if err := os.WriteFile(filepath.Join(residue, "keepme"), []byte("a removed marketplace's"), 0o644); err != nil {
		t.Fatal(err)
	}
	ghostPath := m.pluginCacheDir("a-b", "ghost", "sha9")
	writePlugin(t, ghostPath, "ghost", nil)
	reg := mustLoadRegistry(t, m)
	ghost := InstallEntry{
		InstallPath: ghostPath,
		Version:     "1.0.0",
		Enabled:     true,
		Source:      Source{Kind: SourceGitHub, Repo: "o/ghost"},
	}
	reg.Plugins[registryKey("ghost", "a-b")] = []InstallEntry{ghost}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b-2")
	if ref.InstallLocation == residue {
		t.Fatalf("InstallLocation = %q, want the residue's clone left to the marketplace that made it", ref.InstallLocation)
	}
	mustExist(t, filepath.Join(residue, "keepme"))
	mustExist(t, filepath.Join(residue, ".claude-plugin", "marketplace.json"))

	reg = mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want ghost@a-b and widget@a-b-2", reg.Plugins)
	}
	if got := installedAt(t, reg, registryKey("ghost", "a-b")); got != ghost {
		t.Fatalf("ghost@a-b = %+v, want it as planted: %+v", got, ghost)
	}
	mustExist(t, ghostPath)
	if _, ok := reg.Plugins[registryKey("widget", "a-b-2")]; !ok {
		t.Fatalf("registry keys = %v, want the entry's own plugin under a-b-2", reg.Plugins)
	}
}

// A directory-sourced marketplace keeps no clone and no plugin cache of its
// own, so the missing directories that say "an interrupted rename moved them"
// for a git-backed entry say nothing here. Only a marker names a rename, so a
// stale key under the derived name is a removed marketplace's and the entry
// takes the numbered name, still referenced in place.
func TestMarketplaceNameMigration_ADirectorySourceClaimsNoResidue(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyDirectoryMarketplace(t, m, "a/b", "widget", Source{Kind: SourceGitHub, Repo: "o/widget"})
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	source := mk["a/b"].InstallLocation
	ghostPath := m.pluginCacheDir("a-b", "ghost", "sha9")
	writePlugin(t, ghostPath, "ghost", nil)
	reg := mustLoadRegistry(t, m)
	ghost := InstallEntry{
		InstallPath: ghostPath,
		Version:     "1.0.0",
		Enabled:     true,
		Source:      Source{Kind: SourceGitHub, Repo: "o/ghost"},
	}
	reg.Plugins[registryKey("ghost", "a-b")] = []InstallEntry{ghost}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}

	mk, err = m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b-2")
	if ref.InstallLocation != source {
		t.Fatalf("InstallLocation = %q, want the directory source's own path %q", ref.InstallLocation, source)
	}

	reg = mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want ghost@a-b and widget@a-b-2", reg.Plugins)
	}
	if got := installedAt(t, reg, registryKey("ghost", "a-b")); got != ghost {
		t.Fatalf("ghost@a-b = %+v, want it as planted: %+v", got, ghost)
	}
	if _, ok := reg.Plugins[registryKey("widget", "a-b-2")]; !ok {
		t.Fatalf("registry keys = %v, want the entry's own plugin under a-b-2", reg.Plugins)
	}
}

// pluginCacheMoves picks the keys it moves with the same ownership rule rekeying
// uses: a key belongs to the longest recorded name it ends in, so a shorter
// name's rename must not move a cache that a longer name's key names.
func TestPluginCacheMoves_LeavesACacheKeyALongerNameOwns(t *testing.T) {
	m, _ := newQuietManager(t)
	install := filepath.Join(m.cacheDir(), "z", "plug@y", "sha1")
	if err := os.MkdirAll(install, 0o755); err != nil {
		t.Fatal(err)
	}
	mk := Marketplaces{"z": {}, "y@z": {}}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		"plug@y@z": {{InstallPath: install}},
	}}

	if moves := m.pluginCacheMoves(reg, "z", "z-moved", registryKeyOwners(reg, mk)); len(moves) != 0 {
		t.Fatalf("moves = %+v, want none: the key belongs to y@z, not z", moves)
	}
}

// A recorded key whose plugin is not one path component names no cache a rename
// may build a path from: joining ".." onto the cache would move the cache root
// itself, and everything under it.
func TestPluginCacheMoves_SkipsAKeyWhosePluginIsNotAComponent(t *testing.T) {
	m, _ := newQuietManager(t)
	if err := os.MkdirAll(filepath.Join(m.cacheDir(), "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	mk := Marketplaces{"a": {}}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		"..@a": {{
			InstallPath: filepath.Join(m.cacheDir(), "x", "sha1"),
			Version:     "1.0.0", Enabled: true,
			Source: Source{Kind: SourceGitHub, Repo: "o/x"},
		}},
	}}

	if moves := m.pluginCacheMoves(reg, "a", "b", registryKeyOwners(reg, mk)); len(moves) != 0 {
		t.Fatalf("moves = %+v, want none: a plugin that is not one component names no cache to move", moves)
	}
}

// A marketplace nothing has fetched holds no directory to own. Treating it as
// the owner of a nested name's directories leaves that clone beneath the parent,
// and the fetch that clones the parent clears and refills the directory it
// clones into: the nested marketplace's clone is destroyed with it.
func TestMarketplaceNameMigration_AnUnfetchedParentOwnsNoDirectory(t *testing.T) {
	m, _ := newQuietManager(t)
	planted := time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)
	if err := m.saveMarketplaces(Marketplaces{
		"a": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/a.git"}, LastUpdated: planted},
		"a/b": {
			Source:          Source{Kind: SourceURL, URL: "https://example.invalid/b.git"},
			InstallLocation: m.marketplaceDir("a/b"),
			LastUpdated:     planted,
		},
	}); err != nil {
		t.Fatal(err)
	}
	// The refused name really has a clone and a cache, beneath the parent's name.
	plantCatalog(t, m.marketplaceDir("a/b"))
	install := m.pluginCacheDir("a/b", "widget", "sha1")
	writePlugin(t, install, "widget", nil)
	if err := m.saveRegistry(Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", "a/b"): {{
			InstallPath: install, Version: "1.0.0", Enabled: true,
			Source: Source{Kind: SourceGitHub, Repo: "o/widget"},
		}},
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref, ok := mk["a-b"]
	if !ok {
		t.Fatalf("marketplaces = %v, want the refused name migrated to a-b", mk)
	}
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want its clone moved to %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir("a/b"))
}

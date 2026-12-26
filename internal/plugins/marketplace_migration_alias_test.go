package plugins

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Two refused names can derive the same directories: "a/./b" and "a/b",
// naming the one source, are one marketplace recorded twice. The longer
// migrates first and takes the clone and the cache with it, so the second
// finds its own gone and the new name recorded, and folds into that record —
// one marketplace, one record, every plugin keyed under it and installed
// where it says.
func TestMarketplaceNameMigration_MergesARefusedAliasIntoOneRecord(t *testing.T) {
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	plantLegacyMarketplace(t, m, "a/./b", "widget")
	plantLegacyMarketplace(t, m, "a/b", "gadget")
	plantOneSource(t, m, "a/./b", "a/b")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))

	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@a-b and gadget@a-b alone", reg.Plugins)
	}
	for _, plugin := range []string{"widget", "gadget"} {
		entry := installedAt(t, reg, registryKey(plugin, "a-b"))
		if want := m.pluginCacheDir("a/b", plugin, "sha1"); entry.InstallPath != want {
			t.Fatalf("%s's InstallPath = %q, want %q", plugin, entry.InstallPath, want)
		}
		mustExist(t, entry.InstallPath)
	}
	if !strings.Contains(stderr.String(), "merged") || !strings.Contains(stderr.String(), `"a/b"`) {
		t.Fatalf("warning = %q, want it to say the duplicate %q was merged", stderr.String(), "a/b")
	}

	mkBefore, regBefore := readStoreFile(t, m.marketplacesFile()), readStoreFile(t, m.registryPath())
	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("second ListMarketplaces: %v", err)
	}
	if got := readStoreFile(t, m.marketplacesFile()); got != mkBefore {
		t.Fatalf("%s changed on the second run:\n%s", marketplacesFileName, got)
	}
	if got := readStoreFile(t, m.registryPath()); got != regBefore {
		t.Fatalf("%s changed on the second run:\n%s", registryFileName, got)
	}
}

// Both records of the one marketplace can hold the same plugin. The merge
// keeps the entry already under the recorded name — the one the rename that
// moved the directories re-keyed — because that is the install the moved
// cache really holds.
func TestMarketplaceNameMigration_MergeKeepsTheEntryTheFirstRenameLeft(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/./b", "widget")
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	mk["a/b"] = MarketplaceRef{
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/widget.git"},
		InstallLocation: m.marketplaceDir("a/b"),
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	duplicate := m.pluginCacheDir("a/b", "widget", "sha2")
	writePlugin(t, duplicate, "widget", nil)
	reg := mustLoadRegistry(t, m)
	reg.Plugins[registryKey("widget", "a/b")] = []InstallEntry{{
		InstallPath: duplicate,
		Version:     "2.0.0",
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
	if len(reg.Plugins) != 1 {
		t.Fatalf("registry keys = %v, want widget@a-b alone", reg.Plugins)
	}
	entry := installedAt(t, reg, registryKey("widget", "a-b"))
	if entry.Version != "1.0.0" {
		t.Fatalf("widget is version %q, want the 1.0.0 the rename that moved the cache re-keyed", entry.Version)
	}
	if want := m.pluginCacheDir("a/b", "widget", "sha1"); entry.InstallPath != want {
		t.Fatalf("widget's InstallPath = %q, want %q", entry.InstallPath, want)
	}
	mustExist(t, entry.InstallPath)
}

// A record under the derived name is an alias's only when this migration made
// it. Nothing on disk tells an "a-b" a rename left from an "a-b" the user
// added — their sources differ either way — so a refused entry whose own
// directories are gone, a store cleared by hand, would otherwise fold into a
// stranger: its source dropped from the marketplaces file and its plugins
// keyed under a marketplace that is not its own. The numbered name it took
// before there was a merge is the safer failure.
func TestMarketplaceNameMigration_DoesNotAbsorbAStrangersRecord(t *testing.T) {
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	plantLegacyMarketplace(t, m, "a-b", "widget")
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	stranger := mk["a-b"]
	mk["a/b"] = MarketplaceRef{
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/gadget.git"},
		InstallLocation: m.marketplaceDir("a/b"),
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	reg := mustLoadRegistry(t, m)
	installed := installedAt(t, reg, registryKey("widget", "a-b"))

	mk, err = m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and a-b-2", mk)
	}
	if got := mk["a-b"]; got != stranger {
		t.Fatalf("a-b = %+v, want the record the user made: %+v", got, stranger)
	}
	ref, ok := mk["a-b-2"]
	if !ok {
		t.Fatalf("marketplaces = %v, want the refused entry renamed to a-b-2", mk)
	}
	if ref.Source != (Source{Kind: SourceURL, URL: "https://example.invalid/gadget.git"}) {
		t.Fatalf("a-b-2's source = %+v, want the refused entry's own", ref.Source)
	}
	// The refused entry recorded a clone the hand-cleared store no longer
	// holds, so the rename leaves it unfetched — and, which is what this
	// pins, not pointing at the stranger's.
	if ref.InstallLocation != "" {
		t.Fatalf("InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}

	reg = mustLoadRegistry(t, m)
	if len(reg.Plugins) != 1 {
		t.Fatalf("registry keys = %v, want widget@a-b alone", reg.Plugins)
	}
	if entry := installedAt(t, reg, registryKey("widget", "a-b")); entry != installed {
		t.Fatalf("widget@a-b = %+v, want it as installed: %+v", entry, installed)
	}
	mustExist(t, installed.InstallPath)
	if strings.Contains(stderr.String(), "merged") || !strings.Contains(stderr.String(), `"a-b-2"`) {
		t.Fatalf("warning = %q, want the rename to \"a-b-2\", not a merge", stderr.String())
	}
}

// Deriving the one clone and the one cache is not enough to make two records
// one marketplace: a directory source keeps neither directory in the store,
// so "a/./b" pointing at /x and "a/b" pointing at /y derive the same absent
// pair while naming two marketplaces the user added. Merging them would drop
// the second's source, so each keeps its own record — the second under a
// numbered name — and its plugin where its own source directory holds it.
func TestMarketplaceNameMigration_KeepsTwoSourcesDerivingOnePair(t *testing.T) {
	const first, second = "a/./b", "a/b"
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	x, y := makeDirectoryMarketplace(t, "x", "widget"), makeDirectoryMarketplace(t, "y", "gadget")
	planted := time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)
	if err := m.saveMarketplaces(Marketplaces{
		first:  {Source: Source{Kind: SourceDirectory, Path: x}, InstallLocation: x, LastUpdated: planted},
		second: {Source: Source{Kind: SourceDirectory, Path: y}, InstallLocation: y, LastUpdated: planted},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.saveRegistry(Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", first): {{
			InstallPath: filepath.Join(x, "plugins", "widget"),
			Version:     "1.0.0",
			Enabled:     true,
			Source:      Source{Kind: SourceGitHub, Repo: "o/widget"},
		}},
		registryKey("gadget", second): {{
			InstallPath: filepath.Join(y, "plugins", "gadget"),
			Version:     "1.0.0",
			Enabled:     true,
			Source:      Source{Kind: SourceGitHub, Repo: "o/gadget"},
		}},
	}}); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and a-b-2, one record each", mk)
	}
	reg := mustLoadRegistry(t, m)
	for _, kept := range []struct{ name, dir, plugin string }{{"a-b", x, "widget"}, {"a-b-2", y, "gadget"}} {
		ref, ok := mk[kept.name]
		if !ok {
			t.Fatalf("%s not registered: %v", kept.name, mk)
		}
		if ref.Source != (Source{Kind: SourceDirectory, Path: kept.dir}) {
			t.Fatalf("%s's source = %+v, want the directory it names, %q", kept.name, ref.Source, kept.dir)
		}
		if ref.InstallLocation != kept.dir {
			t.Fatalf("%s's InstallLocation = %q, want its own source path %q", kept.name, ref.InstallLocation, kept.dir)
		}
		entry := installedAt(t, reg, registryKey(kept.plugin, kept.name))
		if want := filepath.Join(kept.dir, "plugins", kept.plugin); entry.InstallPath != want {
			t.Fatalf("%s's InstallPath = %q, want %q", kept.plugin, entry.InstallPath, want)
		}
		mustExist(t, entry.InstallPath)
	}
	if strings.Contains(stderr.String(), "merged") {
		t.Fatalf("warning = %q, want the second marketplace renamed, not merged away", stderr.String())
	}
}

// Two records naming the one directory source are that marketplace recorded
// twice, and the second folds into the record the first's rename made: one
// record, both their plugins keyed under it and each referenced where the
// source directory holds it.
func TestMarketplaceNameMigration_MergesTwoAliasesOfOneDirectorySource(t *testing.T) {
	const first, second = "a/./b", "a/b"
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	writePlugin(t, filepath.Join(dir, "plugins", "gadget"), "gadget", nil)
	source := Source{Kind: SourceDirectory, Path: dir}
	planted := time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)
	if err := m.saveMarketplaces(Marketplaces{
		first:  {Source: source, InstallLocation: dir, LastUpdated: planted},
		second: {Source: source, InstallLocation: dir, LastUpdated: planted},
	}); err != nil {
		t.Fatal(err)
	}
	entries := map[string][]InstallEntry{}
	for _, installed := range []struct{ recorded, plugin string }{{first, "widget"}, {second, "gadget"}} {
		entries[registryKey(installed.plugin, installed.recorded)] = []InstallEntry{{
			InstallPath: filepath.Join(dir, "plugins", installed.plugin),
			Version:     "1.0.0",
			Enabled:     true,
			Source:      Source{Kind: SourceGitHub, Repo: "o/" + installed.plugin},
		}}
	}
	if err := m.saveRegistry(Registry{Version: 2, Plugins: entries}); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if ref.Source != source {
		t.Fatalf("a-b's source = %+v, want the one both records named: %+v", ref.Source, source)
	}
	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@a-b and gadget@a-b alone", reg.Plugins)
	}
	for _, plugin := range []string{"widget", "gadget"} {
		entry := installedAt(t, reg, registryKey(plugin, "a-b"))
		if want := filepath.Join(dir, "plugins", plugin); entry.InstallPath != want {
			t.Fatalf("%s's InstallPath = %q, want it still referenced at %q", plugin, entry.InstallPath, want)
		}
		mustExist(t, entry.InstallPath)
	}
	if !strings.Contains(stderr.String(), "merged") || !strings.Contains(stderr.String(), `"a/b"`) {
		t.Fatalf("warning = %q, want it to say the duplicate %q was merged", stderr.String(), second)
	}
}

// Two refused names can reach the one clone and the one cache through a
// symlink inside the store. They are one marketplace, so the second record
// has to merge into the first rename's record rather than migrate on its own:
// its directories are already gone with the first, and re-keying it to a cache
// path nobody created leaves its installs pointing at nothing.
func TestMarketplaceNameMigration_AliasesThroughASymlinkAreOneMarketplace(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	if err := os.Symlink(m.marketplaceDir("a"), m.marketplaceDir("alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(m.cacheDir(), "a"), filepath.Join(m.cacheDir(), "alias")); err != nil {
		t.Fatal(err)
	}
	plantLegacyMarketplace(t, m, "alias/b", "gadget")
	plantOneSource(t, m, "a/b", "alias/b")

	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(mk) != 1 {
		t.Fatalf("marketplaces = %v, want the one the alias merged into", mk)
	}
	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) == 0 {
		t.Fatal("registry has no plugin entries")
	}
	// Every recorded install has to be somewhere: a re-key onto a cache
	// directory nobody created is a broken install.
	for key, entries := range reg.Plugins {
		for _, entry := range entries {
			if _, err := os.Stat(entry.InstallPath); err != nil {
				t.Fatalf("%s points at %s, which does not exist: %v", key, entry.InstallPath, err)
			}
		}
	}
}

// Three names can derive the one directory pair while naming two sources. Each
// source's aliases belong to its own record: the pair alone is not the family,
// or the second source's rename overwrites the first family's entry and a later
// true alias of the first is split into a third record.
func TestMarketplaceNameMigration_TwoSourcesDerivingOnePairKeepTheirOwnAliases(t *testing.T) {
	m, _ := newQuietManager(t)
	dirX := makeDirectoryMarketplace(t, "acme", "widget")
	dirY := makeDirectoryMarketplace(t, "acme", "gadget")
	srcX := Source{Kind: SourceDirectory, Path: dirX}
	srcY := Source{Kind: SourceDirectory, Path: dirY}
	planted := time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)
	// Three refused names deriving the one directory pair, naming two sources:
	// x, then y, then x again.
	if err := m.saveMarketplaces(Marketplaces{
		"a/./b": {Source: srcX, InstallLocation: dirX, LastUpdated: planted},
		"a//b":  {Source: srcY, InstallLocation: dirY, LastUpdated: planted},
		"a/b":   {Source: srcX, InstallLocation: dirX, LastUpdated: planted},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.saveRegistry(Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", "a/./b"): {{
			InstallPath: filepath.Join(dirX, "plugins", "widget"), Version: "1.0.0", Enabled: true,
			Source: Source{Kind: SourceGitHub, Repo: "o/widget"},
		}},
		registryKey("gadget", "a//b"): {{
			InstallPath: filepath.Join(dirY, "plugins", "gadget"), Version: "1.0.0", Enabled: true,
			Source: Source{Kind: SourceGitHub, Repo: "o/gadget"},
		}},
		registryKey("sprocket", "a/b"): {{
			InstallPath: filepath.Join(dirX, "plugins", "sprocket"), Version: "1.0.0", Enabled: true,
			Source: Source{Kind: SourceGitHub, Repo: "o/sprocket"},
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
	held := map[string]string{}
	for name, ref := range mk {
		if _, dup := held[ref.Source.Path]; dup {
			t.Fatalf("marketplaces = %v, want one record per source", mk)
		}
		held[ref.Source.Path] = name
	}
	if len(mk) != 2 || held[dirX] == "" || held[dirY] == "" {
		t.Fatalf("marketplaces = %v, want one record per source", mk)
	}
	reg := mustLoadRegistry(t, m)
	for _, plugin := range []string{"widget", "sprocket"} {
		if _, ok := reg.Plugins[registryKey(plugin, held[dirX])]; !ok {
			t.Fatalf("registry keys = %v, want %s under %q, its own source's record", reg.Plugins, plugin, held[dirX])
		}
	}
	if _, ok := reg.Plugins[registryKey("gadget", held[dirY])]; !ok {
		t.Fatalf("registry keys = %v, want gadget under %q", reg.Plugins, held[dirY])
	}
}

// A never-fetched duplicate has no clone and no cache of its own for an
// alias's rename to have moved, so finding the derived directories gone says
// nothing about it. What it does have is a source of its own, which a merge
// would drop, so it keeps its record under a numbered name and the next fetch
// clones it there.
func TestMarketplaceNameMigration_KeepsANeverFetchedDuplicatesRecord(t *testing.T) {
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	plantLegacyMarketplace(t, m, "a/./b", "widget")
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	mk["a/b"] = MarketplaceRef{
		Source:      Source{Kind: SourceURL, URL: "https://example.invalid/never-fetched.git"},
		LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}

	mk, err = m.ListMarketplaces(context.Background())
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
		t.Fatalf("marketplaces = %v, want the never-fetched duplicate renamed to a-b-2", mk)
	}
	if got := ref.Source.URL; got != "https://example.invalid/never-fetched.git" {
		t.Fatalf("a-b-2's source = %q, want the duplicate's own", got)
	}
	if ref.InstallLocation != "" {
		t.Fatalf("a-b-2's InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}
	if strings.Contains(stderr.String(), "merged") {
		t.Fatalf("warning = %q, want the duplicate renamed, not merged away", stderr.String())
	}
}

// A fresh merge is logical and retryable through its exact-source family.
// It must not write the older physical-move marker at either registry save.
func TestMarketplaceNameMigration_MarksTheMergeItMakes(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/./b", "widget")
	plantLegacyMarketplace(t, m, "a/b", "gadget")
	plantOneSource(t, m, "a/./b", "a/b")
	var marked []renameMarker
	orig := installSaveRegistry
	t.Cleanup(func() { installSaveRegistry = orig })
	installSaveRegistry = func(path string, reg Registry) error {
		marker, err := m.loadRenameMarker()
		if err != nil {
			return err
		}
		if marker == nil {
			marker = &renameMarker{}
		}
		marked = append(marked, *marker)
		return orig(path, reg)
	}

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	installSaveRegistry = orig
	want := []renameMarker{{From: "a/./b", To: "a-b"}, {}}
	if !slices.Equal(marked, want) {
		t.Fatalf("marker on disk at each registry save = %+v, want %+v", marked, want)
	}
	mustNotExist(t, renameMarkerFile(m))
}

// Residue under the derived name pushes the first of two aliases onto a
// numbered name, and the second has to follow it there: they are one
// marketplace, so the clone and the cache the first rename moved to a-b-2 are
// the second's too, and merging into the derived name instead would key its
// plugins under a marketplace nothing recorded and leave their install paths
// pointing where the files no longer are. The residue is nobody's and stays
// where it is.
func TestMarketplaceNameMigration_MergesAnAliasIntoTheNameItsRenameTook(t *testing.T) {
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	leftover := plantCatalog(t, m.marketplaceDir("a-b"))
	if err := os.WriteFile(filepath.Join(leftover, "keepme"), []byte("a removed marketplace's"), 0o644); err != nil {
		t.Fatal(err)
	}
	plantLegacyMarketplace(t, m, "a/./b", "widget")
	plantLegacyMarketplace(t, m, "a/b", "gadget")
	plantOneSource(t, m, "a/./b", "a/b")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b-2")
	if want := m.marketplaceDir("a-b-2"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want the clone the rename moved to %q", ref.InstallLocation, want)
	}
	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@a-b-2 and gadget@a-b-2 alone", reg.Plugins)
	}
	for _, plugin := range []string{"widget", "gadget"} {
		entry := installedAt(t, reg, registryKey(plugin, "a-b-2"))
		if want := m.pluginCacheDir("a/b", plugin, "sha1"); entry.InstallPath != want {
			t.Fatalf("%s's InstallPath = %q, want %q", plugin, entry.InstallPath, want)
		}
		mustExist(t, entry.InstallPath)
	}
	mustExist(t, filepath.Join(leftover, "keepme"))
	mustExist(t, filepath.Join(leftover, ".claude-plugin", "marketplace.json"))
	if !strings.Contains(stderr.String(), "merged") || !strings.Contains(stderr.String(), `"a-b-2"`) {
		t.Fatalf("warning = %q, want it to say the duplicate was merged into %q", stderr.String(), "a-b-2")
	}
}

// A refused name can derive the same new name from directories of its own and
// migrate in the middle of an alias family: `a\b/` clones under
// <marketplaces>/a\b, as deep as the <marketplaces>/a@b that "./a@b", "a@b/"
// and "a@b" are the one marketplace under, and its name sorts between the
// last two. It is a marketplace of its own and takes a numbered name, and the
// alias behind it still belongs to the family's record — this run holds each
// rename against the directories that rename moved, so no two marketplaces
// share a slot.
func TestMarketplaceNameMigration_MergesAnAliasPastASameBaseStranger(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "./a@b", "widget")
	plantLegacyMarketplace(t, m, "a@b/", "gadget")
	plantLegacyMarketplace(t, m, `a\b/`, "other")
	plantLegacyMarketplace(t, m, "a@b", "zed")
	plantOneSource(t, m, "./a@b", "a@b/", "a@b")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	// Every plugin under the record whose cache holds its files: the family's
	// three under the name its first rename took, the stranger's under its
	// own. A record of its own for the last alias would key its plugin under
	// a name nothing ever created a cache for.
	var keyed []string
	for key, entries := range reg.Plugins {
		for _, entry := range entries {
			line := key + " installed at " + entry.InstallPath
			if _, err := os.Stat(entry.InstallPath); err != nil {
				line += ", which is not there"
			}
			keyed = append(keyed, line)
		}
	}
	slices.Sort(keyed)
	want := []string{
		"gadget@a-b installed at " + m.pluginCacheDir("a@b", "gadget", "sha1"),
		"other@a-b-2 installed at " + m.pluginCacheDir(`a\b/`, "other", "sha1"),
		"widget@a-b installed at " + m.pluginCacheDir("a@b", "widget", "sha1"),
		"zed@a-b installed at " + m.pluginCacheDir("a@b", "zed", "sha1"),
	}
	if !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and a-b-2 alone", mk)
	}
	if got := mk["a-b"].Source.URL; got != "https://example.invalid/widget.git" {
		t.Fatalf("a-b's source = %q, want the family whose directories moved there", got)
	}
	if got := mk["a-b-2"].Source.URL; got != "https://example.invalid/other.git" {
		t.Fatalf("a-b-2's source = %q, want the marketplace deriving its own directories", got)
	}
}

// The entries the recorded name already had win over the duplicate's, but only
// the ones that name owns: a key ending in "@recorded" that belongs to a longer
// recorded name is not this merge's to restore, and resurrecting it leaves a
// stale duplicate beside the entry the merge moved.
func TestMergeIntoMigrated_DoesNotResurrectAKeyALongerNameOwns(t *testing.T) {
	m, _ := newQuietManager(t)
	for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	planted := time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)
	src := Source{Kind: SourceURL, URL: "https://example.invalid/x.git"}
	mk := Marketplaces{
		"x@a-b": {Source: src, LastUpdated: planted},
		"a-b":   {Source: src, LastUpdated: planted},
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	reg := Registry{Version: 2, Plugins: map[string][]InstallEntry{
		// plugin "wid@x" in the marketplace recorded as "a-b", and the same key
		// shape the duplicate "x@a-b" re-keys onto.
		"wid@x@a-b": {{
			InstallPath: filepath.Join(m.cacheDir(), "x@a-b", "wid@x", "sha1"),
			Version:     "1.0.0", Enabled: true,
			Source: Source{Kind: SourceGitHub, Repo: "o/wid"},
		}},
	}}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}

	got, err := m.mergeIntoMigrated(mk, registryKeyOwners(reg, mk), reg, "x@a-b", "a-b", false)
	if err != nil {
		t.Fatalf("mergeIntoMigrated: %v", err)
	}
	if _, still := got.Plugins["wid@x@a-b"]; still {
		t.Fatalf("keys = %v, want no key restored that a longer recorded name owns", got.Plugins)
	}
	if _, moved := got.Plugins["wid@a-b"]; !moved {
		t.Fatalf("keys = %v, want the duplicate's key moved onto the record", got.Plugins)
	}
}

// A marketplace's aliases can be spread across runs: the first run migrates
// one and leaves something naming the family, and a later alias — recorded
// directly, or reached through one of the symlinks above the migrated
// directories — merges into the migrated record instead of taking a numbered
// name whose installs point at a cache nobody made.
func TestMarketplaceNameMigration_ALaterAliasMergesIntoTheMigratedRecord(t *testing.T) {
	cases := []struct {
		name       string
		first      string
		migrated   string
		links      []string
		laterAlias string
	}{
		{"same-components", "a/./b", "a-b", nil, "a/b"},
		{"through-a-symlink", "link/x", "link-x", []string{"link"}, "real/x"},
		{"through-another-symlink", "link/x", "link-x", []string{"link", "link2"}, "link2/x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			first := NewManager(root)
			first.Stderr = io.Discard
			if len(tc.links) > 0 {
				if err := os.MkdirAll(filepath.Join(first.marketplacesDir(), "real"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(first.cacheDir(), "real"), 0o755); err != nil {
					t.Fatal(err)
				}
				for _, link := range tc.links {
					if err := os.Symlink(filepath.Join(first.marketplacesDir(), "real"), filepath.Join(first.marketplacesDir(), link)); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join(first.cacheDir(), "real"), filepath.Join(first.cacheDir(), link)); err != nil {
						t.Fatal(err)
					}
				}
			}
			plantLegacyMarketplace(t, first, tc.first, "widget")
			if err := first.migrateStore(context.Background()); err != nil {
				t.Fatalf("first migrateStore: %v", err)
			}
			mk, err := first.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			onlyMarketplace(t, mk, tc.migrated)

			second := NewManager(root)
			second.Stderr = io.Discard
			mk, err = second.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			mk[tc.laterAlias] = MarketplaceRef{
				Source:          mk[tc.migrated].Source,
				InstallLocation: second.marketplaceDir(tc.laterAlias),
				LastUpdated:     time.Date(2031, 4, 2, 0, 0, 0, 0, time.UTC),
			}
			if err := second.saveMarketplaces(mk); err != nil {
				t.Fatal(err)
			}
			gadget := second.pluginCacheDir(tc.laterAlias, "gadget", "sha1")
			writePlugin(t, gadget, "gadget", nil)
			tree := snapshotMigrationTree(t, gadget)
			reg := mustLoadRegistry(t, second)
			reg.Plugins[registryKey("gadget", tc.laterAlias)] = []InstallEntry{{
				InstallPath: second.pluginCacheDir(tc.laterAlias, "gadget", "sha1"),
				Version:     "1.0.0",
				Enabled:     true,
				Source:      Source{Kind: SourceGitHub, Repo: "o/gadget"},
			}}
			if err := second.saveRegistry(reg); err != nil {
				t.Fatal(err)
			}

			if err := second.migrateStore(context.Background()); err != nil {
				t.Fatalf("second migrateStore: %v", err)
			}
			mk, err = second.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			onlyMarketplace(t, mk, tc.migrated, fmt.Sprintf("marketplaces = %v, want %s alone: the later alias has to merge, not take a numbered name", mk, tc.migrated))
			reg = mustLoadRegistry(t, second)
			assertMigrationTree(t, tree)
			for key, entries := range reg.Plugins {
				for _, entry := range entries {
					if _, err := os.Stat(entry.InstallPath); err != nil {
						t.Fatalf("%s points at %s, which does not exist: %v", key, entry.InstallPath, err)
					}
				}
			}
		})
	}
}

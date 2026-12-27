package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The name a refused one is renamed to follows one rule, so a user can tell
// from the old name what the new one will be: separators split it and the
// traversal components go, '@' becomes '-', a scratch name loses its dot, and
// what has nothing left falls back to a fixed stand-in. Whatever comes in,
// what comes out is a name the store accepts.
func TestMigratedMarketplaceName(t *testing.T) {
	cases := map[string]string{
		"foo@bar":        "foo-bar",
		"a@b@c":          "a-b-c",
		"@":              "-",
		".staging":       "staging",
		".old":           "old",
		"./.staging":     "staging",
		"../../escape":   "escape",
		"a/b":            "a-b",
		`a\b`:            "a-b",
		"/abs/path":      "abs-path",
		"../foo@bar/..":  "foo-bar",
		"..":             "marketplace",
		".":              "marketplace",
		"":               "marketplace",
		"/":              "marketplace",
		".hidden@corp":   ".hidden-corp",
		"acme.v2/plugin": "acme.v2-plugin",
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			got := migratedMarketplaceName(name)
			if got != want {
				t.Fatalf("migratedMarketplaceName(%q) = %q, want %q", name, got, want)
			}
			if err := validNameComponent("marketplace", got); err != nil {
				t.Fatalf("the derived name %q is itself refused: %v", got, err)
			}
		})
	}
}

// Longest-name ownership distinguishes widget@foo@bar from bar's own keys.
// Only the clone moves. Logical registry keys change, but cache paths stay.
func TestMarketplaceNameMigration_RenamesAnAtNamedMarketplaceBesideItsSuffix(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")
	gadget := plantLegacyMarketplace(t, m, "bar", "gadget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want foo-bar and bar", mk)
	}
	ref, ok := mk["foo-bar"]
	if !ok {
		t.Fatalf("foo-bar not registered: %v", mk)
	}
	if _, ok := mk["bar"]; !ok {
		t.Fatalf("bar not registered: %v", mk)
	}
	if want := m.marketplaceDir("foo-bar"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("foo-bar"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir("foo@bar"))

	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@foo-bar and gadget@bar", reg.Plugins)
	}
	widget := installedAt(t, reg, registryKey("widget", "foo-bar"))
	if want := m.pluginCacheDir("foo@bar", "widget", "sha1"); widget.InstallPath != want {
		t.Fatalf("widget InstallPath = %q, want %q", widget.InstallPath, want)
	}
	mustExist(t, widget.InstallPath)
	mustExist(t, filepath.Join(m.cacheDir(), "foo@bar"))
	if got := installedAt(t, reg, registryKey("gadget", "bar")).InstallPath; got != gadget {
		t.Fatalf("gadget InstallPath = %q, want it untouched at %q", got, gadget)
	}
	mustExist(t, gadget)
}

// The listing reads without the store lock, so what it read is not what it
// returns: a refused name sends it through the lock, and both the map it
// hands back and the file on disk are the migrated ones.
func TestListMarketplaces_MigratesARefusedName(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	onlyMarketplace(t, mk, "foo-bar", fmt.Sprintf("ListMarketplaces = %v, want foo-bar alone", mk))
	onDisk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	onlyMarketplace(t, onDisk, "foo-bar", fmt.Sprintf("%s holds %v, want foo-bar alone", marketplacesFileName, onDisk))
}

// The plugin listing reads the registry without the store lock, and in a
// never-migrated store every key it reads splits at the wrong '@':
// widget@foo@bar is plugin "widget" from foo@bar, and splitKey reads it as
// "widget@foo" from "bar". So the listing runs behind the same barrier the
// marketplace listing does, and what it hands back is the migrated store's.
func TestList_MigratesARefusedName(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")

	items, err := m.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("List = %+v, want widget from foo-bar alone", items)
	}
	if got := items[0]; got.Plugin != "widget" || got.Marketplace != "foo-bar" || got.Broken {
		t.Fatalf("List = %+v, want plugin \"widget\" from marketplace \"foo-bar\", installed and whole", got)
	}
	mustBeTheMigratedStore(t, m)

	// Once the store is migrated there is nothing to migrate, and the listing
	// stays lock-free: it never queues behind the fetch a lock holder runs.
	locks := 0
	orig := installAcquireLock
	installAcquireLock = func(ctx context.Context, lockPath string, timeout time.Duration) (func(), error) {
		locks++
		return orig(ctx, lockPath, timeout)
	}
	t.Cleanup(func() { installAcquireLock = orig })
	if _, err := m.List(context.Background()); err != nil {
		t.Fatalf("second List: %v", err)
	}
	if locks != 0 {
		t.Fatalf("a migrated store's listing took the store lock %d times", locks)
	}
}

// A marketplace recorded under a scratch name keeps its clone in the store's
// own scratch directory, which the next fetch clears. The rename is how it
// gets out: the clone moves with the name, and the entry records the move.
func TestMarketplaceNameMigration_MovesAScratchNamedClone(t *testing.T) {
	for _, scratch := range []string{stagingCloneName, asideCloneName} {
		t.Run(scratch, func(t *testing.T) {
			m, _ := newQuietManager(t)
			plantLegacyMarketplace(t, m, scratch, "widget")
			want := strings.TrimPrefix(scratch, ".")

			mk, err := m.ListMarketplaces(context.Background())
			if err != nil {
				t.Fatalf("ListMarketplaces: %v", err)
			}
			ref := onlyMarketplace(t, mk, want)
			if ref.InstallLocation != m.marketplaceDir(want) {
				t.Fatalf("InstallLocation = %q, want %q", ref.InstallLocation, m.marketplaceDir(want))
			}
			mustExist(t, filepath.Join(m.marketplaceDir(want), ".claude-plugin", "marketplace.json"))
			mustNotExist(t, m.marketplaceDir(scratch))
			reg := mustLoadRegistry(t, m)
			entry := installedAt(t, reg, registryKey("widget", want))
			if entry.InstallPath != m.pluginCacheDir(scratch, "widget", "sha1") {
				t.Fatalf("InstallPath = %q, want original cache/%s", entry.InstallPath, scratch)
			}
			mustExist(t, entry.InstallPath)
		})
	}
}

// The derived name has to be free, and free means what a rename means by it:
// no recorded marketplace, and none of the residue a rename onto it would
// bury. Each occupant pushes the migration to the next numbered name.
func TestMarketplaceNameMigration_SuffixesADerivedNameThatIsTaken(t *testing.T) {
	occupants := map[string]func(t *testing.T, m *Manager){
		"a recorded marketplace": func(t *testing.T, m *Manager) {
			mk, err := m.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			dir := makeDirectoryMarketplace(t, "foo-bar", "gadget")
			mk["foo-bar"] = MarketplaceRef{Source: Source{Kind: SourceDirectory, Path: dir}, InstallLocation: dir}
			if err := m.saveMarketplaces(mk); err != nil {
				t.Fatal(err)
			}
		},
		"a marketplace clone": func(t *testing.T, m *Manager) {
			if err := os.MkdirAll(m.marketplaceDir("foo-bar"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a plugin cache": func(t *testing.T, m *Manager) {
			if err := os.MkdirAll(filepath.Join(m.cacheDir(), "foo-bar", "gadget", "deadsha"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a registry entry": func(t *testing.T, m *Manager) {
			reg := mustLoadRegistry(t, m)
			reg.Plugins[registryKey("gadget", "foo-bar")] = []InstallEntry{{
				InstallPath: filepath.Join(m.cacheDir(), "foo-bar", "gadget", "deadsha"),
				Source:      Source{Kind: SourceGitHub, Repo: "o/gadget"},
			}}
			if err := m.saveRegistry(reg); err != nil {
				t.Fatal(err)
			}
		},
	}
	for what, occupy := range occupants {
		t.Run(what, func(t *testing.T) {
			m, _ := newQuietManager(t)
			plantLegacyMarketplace(t, m, "foo@bar", "widget")
			occupy(t, m)

			mk, err := m.ListMarketplaces(context.Background())
			if err != nil {
				t.Fatalf("ListMarketplaces: %v", err)
			}
			if _, ok := mk["foo-bar-2"]; !ok {
				t.Fatalf("marketplaces = %v, want foo-bar-2", mk)
			}
			if _, ok := mk["foo@bar"]; ok {
				t.Fatalf("foo@bar is still recorded: %v", mk)
			}
			reg := mustLoadRegistry(t, m)
			entry := installedAt(t, reg, registryKey("widget", "foo-bar-2"))
			if entry.InstallPath != m.pluginCacheDir("foo@bar", "widget", "sha1") {
				t.Fatalf("InstallPath = %q, want original cache/foo@bar", entry.InstallPath)
			}
			mustExist(t, entry.InstallPath)
		})
	}
}

// Every key of z@foo@bar also ends in "@foo@bar", so re-keying foo@bar first
// would carry gizmo@z@foo@bar off to gizmo@z@foo-bar, a key nothing reads.
// Longer names go first: once z@foo@bar's keys end in "@z-foo-bar", the keys
// left ending in "@foo@bar" are foo@bar's own.
func TestMarketplaceNameMigration_MigratesLongerNamesFirst(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")
	plantLegacyMarketplace(t, m, "z@foo@bar", "gizmo")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	for _, name := range []string{"foo-bar", "z-foo-bar"} {
		if _, ok := mk[name]; !ok {
			t.Fatalf("%s not registered: %v", name, mk)
		}
	}
	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@foo-bar and gizmo@z-foo-bar", reg.Plugins)
	}
	for _, mkt := range []struct{ name, plugin, original string }{{"foo-bar", "widget", "foo@bar"}, {"z-foo-bar", "gizmo", "z@foo@bar"}} {
		entry := installedAt(t, reg, registryKey(mkt.plugin, mkt.name))
		if entry.InstallPath != m.pluginCacheDir(mkt.original, mkt.plugin, "sha1") {
			t.Fatalf("%s InstallPath = %q, want original cache/%s", mkt.plugin, entry.InstallPath, mkt.original)
		}
		mustExist(t, entry.InstallPath)
	}
}

// A name whose directories resolve outside the store still holds another's
// keys: every key of "../..@a/b" ends in "@a/b" too, so re-keying "a/b" first
// cuts that suffix off gadget's key and lands it under "a-b", a marketplace it
// never named. The directories say the opposite of what the keys need here —
// the escaping name derives a shallower directory than the nested name it ends
// in, and nothing of its own to move — so the order answers both relations,
// and each record comes out holding its own keys.
func TestMarketplaceNameMigration_ReKeysAnOutOfStoreNameBeforeItsSuffix(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	gadget := plantLegacyMarketplace(t, m, "../..@a/b", "gadget")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	want := []string{
		"gadget@..-a-b installed at " + gadget,
		"widget@a-b installed at " + m.pluginCacheDir("a/b", "widget", "sha1"),
	}
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a-b and ..-a-b alone", mk)
	}
	for _, mkt := range []struct{ name, plugin string }{{"a-b", "widget"}, {"..-a-b", "gadget"}} {
		if got, want := mk[mkt.name].Source.URL, "https://example.invalid/"+mkt.plugin+".git"; got != want {
			t.Fatalf("%s's source = %q, want %q, the marketplace whose own name derived it", mkt.name, got, want)
		}
	}
}

// Once every recorded name is valid there is nothing to migrate, and a store
// that needs nothing is not written: neither the lockless listing nor a lock
// holder rewrites either file.
func TestMarketplaceNameMigration_ASecondLoadChangesNothing(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")
	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	mkBefore := readStoreFile(t, m.marketplacesFile())
	regBefore := readStoreFile(t, m.registryPath())

	writes := 0
	origWrite, origSave := marketplaceAtomicWriteFile, installSaveRegistry
	marketplaceAtomicWriteFile = func(path string, data []byte, perm os.FileMode) error {
		writes++
		return origWrite(path, data, perm)
	}
	installSaveRegistry = func(path string, reg Registry) error {
		writes++
		return origSave(path, reg)
	}
	t.Cleanup(func() { marketplaceAtomicWriteFile, installSaveRegistry = origWrite, origSave })

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("second ListMarketplaces: %v", err)
	}
	// Gc takes the store lock and writes nothing of its own.
	if _, err := m.Gc(context.Background()); err != nil {
		t.Fatalf("Gc: %v", err)
	}
	if writes != 0 {
		t.Fatalf("a migrated store was written %d times", writes)
	}
	if got := readStoreFile(t, m.marketplacesFile()); got != mkBefore {
		t.Fatalf("%s changed:\n%s", marketplacesFileName, got)
	}
	if got := readStoreFile(t, m.registryPath()); got != regBefore {
		t.Fatalf("%s changed:\n%s", registryFileName, got)
	}
}

// Every operation that takes the store lock finds the migrated name: on a
// store nothing has listed, the name the entry was recorded under is gone and
// the one it was renamed to works.
func TestMarketplaceNameMigration_RunsUnderEveryStoreLock(t *testing.T) {
	ctx := context.Background()
	ops := []struct {
		what string
		run  func(*Manager, string) error
	}{
		{"browse", func(m *Manager, name string) error { _, err := m.Browse(ctx, name); return err }},
		{"refresh", func(m *Manager, name string) error { return m.RefreshMarketplace(ctx, name) }},
		{"remove", func(m *Manager, name string) error { return m.RemoveMarketplace(ctx, name) }},
		{"edit", func(m *Manager, name string) error {
			_, err := m.EditMarketplace(ctx, name, "renamed", nil)
			return err
		}},
		{"install", func(m *Manager, name string) error { _, err := m.Install(ctx, "widget", name); return err }},
	}
	for _, op := range ops {
		t.Run(op.what, func(t *testing.T) {
			m, _ := newQuietManager(t)
			dir := makeDirectoryMarketplace(t, "acme", "widget")
			if err := m.saveMarketplaces(Marketplaces{stagingCloneName: {
				Source:          Source{Kind: SourceDirectory, Path: dir},
				InstallLocation: dir,
				LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
			}}); err != nil {
				t.Fatal(err)
			}

			if err := op.run(m, "staging"); err != nil {
				t.Fatalf("%s of the migrated name: %v", op.what, err)
			}
			mk, err := m.ListMarketplaces(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, still := mk[stagingCloneName]; still {
				t.Fatalf("the recorded name survived %s: %v", op.what, mk)
			}
		})
	}
}

// An upgrade reads the registry before it reads the marketplaces file, so the
// migration has to have run before either read: were it a side effect of
// loading the marketplaces file, the upgrade would carry the registry it
// read first — still keyed under the old name — through the migration and
// save it back over the re-keyed one. The key widget@foo@bar splits at its
// last '@' as "widget@foo" from "bar", which is how an older evener's
// listing would have named this install; asking for it finds nothing because
// the registry the upgrade reads is the migrated one.
func TestUpgrade_ReadsTheRegistryTheMigrationLeft(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")
	plantLegacyMarketplace(t, m, "bar", "gadget")

	_, err := m.Upgrade(context.Background(), "widget@foo", "bar")
	if !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("Upgrade = %v, want ErrNotInstalled", err)
	}
	reg := mustLoadRegistry(t, m)
	entry := installedAt(t, reg, registryKey("widget", "foo-bar"))
	if entry.InstallPath != m.pluginCacheDir("foo@bar", "widget", "sha1") {
		t.Fatalf("InstallPath = %q, want original cache/foo@bar", entry.InstallPath)
	}
	if _, still := reg.Plugins[registryKey("widget", "foo@bar")]; still {
		t.Fatal("the old registry key survived the upgrade")
	}
}

// The user learns the new name from one line per rename, in the order the
// renames ran, and hears nothing once there is nothing left to rename.
func TestMarketplaceNameMigration_ReportsEachRename(t *testing.T) {
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	plantLegacyMarketplace(t, m, "foo@bar", "widget")
	plantLegacyMarketplace(t, m, asideCloneName, "gadget")

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stderr = %q, want one line per rename", stderr.String())
	}
	for i, want := range []struct{ from, to string }{{"foo@bar", "foo-bar"}, {asideCloneName, "old"}} {
		if !strings.Contains(lines[i], `"`+want.from+`"`) || !strings.Contains(lines[i], `"`+want.to+`"`) {
			t.Fatalf("line %d = %q, want it to name %q and %q", i, lines[i], want.from, want.to)
		}
	}

	stderr.Reset()
	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("second ListMarketplaces: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("a migrated store still warned: %q", stderr.String())
	}
}

// The numbered replacement a taken name appends has to fit as well: a derived
// base can be legal on its own and still overflow once "-2" is added, and the
// probe for that candidate fails the whole migration.
func TestMarketplaceNameMigration_ADerivedNameTooLongOnceNumberedFallsBack(t *testing.T) {
	m, _ := newQuietManager(t)
	for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	base := strings.Repeat("a", 252) + "-b" // 254 bytes, so base+"-2" is 256
	if len(base) != 254 {
		t.Fatalf("base len = %d, want 254 (the case this pins)", len(base))
	}
	long := strings.Repeat("a", 252) + "/b" // derives exactly base
	if got := strings.Repeat("a", 252) + "-b"; got != base {
		t.Fatal("derivation changed; the fixture no longer derives the taken name")
	}
	if err := m.saveMarketplaces(Marketplaces{
		long: {Source: Source{Kind: SourceURL, URL: "https://example.invalid/x.git"},
			LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)},
		base: {Source: Source{Kind: SourceURL, URL: "https://example.invalid/y.git"},
			LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC)},
	}); err != nil {
		t.Fatal(err)
	}

	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	after, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after["marketplace"]; !ok {
		t.Fatalf("marketplaces = %v, want the refused name migrated to marketplace", after)
	}
	if _, ok := after[base]; !ok {
		t.Fatalf("marketplaces = %v, want the recorded %d-byte name untouched", after, len(base))
	}
}

// The empty name is a recorded name a key ends in: "widget@" is widget in the
// marketplace called "". It is refused like any other and migrates, and its keys
// have to move with it, or the plugin is left under a name no operation asks
// for and cannot be installed, upgraded or removed.
func TestMarketplaceNameMigration_AnEmptyNameMovesItsKeys(t *testing.T) {
	m, _ := newQuietManager(t)
	for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.saveMarketplaces(Marketplaces{"": {
		Source:      Source{Kind: SourceURL, URL: "https://example.invalid/x.git"},
		LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.saveRegistry(Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey("widget", ""): {{
			InstallPath: filepath.Join("cache", "widget", "abc"),
			Version:     "1.0.0", Enabled: true,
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
	onlyMarketplace(t, mk, "marketplace")
	reg := mustLoadRegistry(t, m)
	if _, ok := reg.Plugins[registryKey("widget", "marketplace")]; !ok {
		t.Fatalf("registry keys = %v, want widget under the name its marketplace migrated to", reg.Plugins)
	}
}

// Both listings migrate through the store lock, and the hub reaches them
// inline on the connection's serial worker, so each waits on the caller's
// context: a disconnected client's listing gives up instead of spinning out
// the full lock timeout.
func TestListings_ObserveTheCallersCancellation(t *testing.T) {
	cases := []struct {
		name   string
		list   func(m *Manager, ctx context.Context) error
		cancel func(t *testing.T, cancel context.CancelFunc)
	}{
		{
			name:   "marketplace listing",
			list:   func(m *Manager, ctx context.Context) error { _, err := m.ListMarketplaces(ctx); return err },
			cancel: func(t *testing.T, cancel context.CancelFunc) { cancelOnFirstLockWait(t, cancel) },
		},
		{
			name:   "plugin listing",
			list:   func(m *Manager, ctx context.Context) error { _, err := m.List(ctx); return err },
			cancel: func(_ *testing.T, cancel context.CancelFunc) { cancel() },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newQuietManager(t)
			plantLegacyMarketplace(t, m, "foo@bar", "widget")
			release, err := acquireLock(context.Background(), m.lockPath(), time.Second)
			if err != nil {
				t.Fatalf("holder acquire: %v", err)
			}
			defer release()

			ctx, cancel := context.WithCancel(context.Background())
			tc.cancel(t, cancel)
			start := time.Now()
			if err := tc.list(m, ctx); err == nil {
				t.Fatalf("%s returned while the store lock was held", tc.name)
			} else if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("%s took %v after cancellation; want prompt return", tc.name, elapsed)
			}
		})
	}
}

// The update sweeps enumerate the registry to decide what to upgrade, and a
// store lock is what migrates the store: taking it first makes the enumeration
// the migration's, including on a store the sweep upgrades nothing in.
func TestUpdateSweeps_SweepTheKeysTheMigrationLeft(t *testing.T) {
	sweeps := []struct {
		name string
		run  func(m *Manager) error
	}{
		{"update-all", func(m *Manager) error { _, err := m.UpdateAll(context.Background()); return err }},
		{"update-auto-upgrade", func(m *Manager) error { _, err := m.UpdateAutoUpgrade(context.Background()); return err }},
	}
	cases := []struct {
		name string
		src  Source
	}{
		{"a git-backed install", Source{Kind: SourceGitHub, Repo: "o/widget"}},
		{"nothing the sweep upgrades", Source{Kind: SourceDirectory, Path: "in place"}},
	}
	for _, sweep := range sweeps {
		for _, tc := range cases {
			t.Run(sweep.name+"/"+tc.name, func(t *testing.T) {
				m, _ := newQuietManager(t)
				plantLegacyDirectoryMarketplace(t, m, "foo@bar", "widget", tc.src)
				if err := sweep.run(m); err != nil {
					t.Fatalf("%s: %v", sweep.name, err)
				}
				mustBeTheMigratedStore(t, m)
			})
		}
	}
}

// A refused name can derive a component no filesystem will take, or be a
// single name too long, NUL-bearing, or control-bearing for one itself. The
// migration still has to happen, falling back to "marketplace" rather than
// leaving the store failing every operation on the probe.
func TestMarketplaceNameMigration_FallbackWhenNameUnrepresentable(t *testing.T) {
	cases := []struct {
		name     string
		recorded string
	}{
		{"longer-than-one-component/with-slash", strings.Repeat("a", 300) + "/b"},
		{"longer-than-one-component/single-name", strings.Repeat("a", 300)},
		{"nul-byte/with-slash", "a\x00/b"},
		{"nul-byte/single-name", "a\x00b"},
		{"control-character/with-slash", "a\x01/b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newQuietManager(t)
			for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.saveMarketplaces(Marketplaces{tc.recorded: {
				Source:      Source{Kind: SourceURL, URL: "https://example.invalid/x.git"},
				LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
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
			onlyMarketplace(t, mk, "marketplace")
			// Every later operation must work on the migrated store too.
			if _, err := m.ListMarketplaces(context.Background()); err != nil {
				t.Fatalf("ListMarketplaces: %v", err)
			}
		})
	}
}

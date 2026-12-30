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

// A marker on disk names a rename or merge a run left in flight, and finishing
// it is what the lock's recovery does. A refused name is only one way a store
// comes with one: a rename's marketplaces write is its last step, so a run that
// stopped between that write and the marker's removal leaves every recorded
// name one the store accepts and the marker still there. The listing reads the
// file without the lock, so the marker alone has to send it through — a store
// holding one is not the store a lock holder would see, and the read drops the
// marker the recovery finishes. The store then holds nothing to migrate and the
// listing is lock-free again.
func TestListMarketplaces_RecoversAPendingMarkerOnAValidStore(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "foo@bar", "widget")
	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	// Where the interrupted run stopped: the rename recorded under foo-bar in
	// both files, only the marker naming foo@bar left behind.
	mustBeTheMigratedStore(t, m)
	plantRenameMarker(t, m, "foo@bar", "foo-bar")

	locks := 0
	orig := marketplaceAcquireLock
	marketplaceAcquireLock = func(ctx context.Context, lockPath string, timeout time.Duration) (func(), error) {
		locks++
		return orig(ctx, lockPath, timeout)
	}
	t.Cleanup(func() { marketplaceAcquireLock = orig })

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	onlyMarketplace(t, mk, "foo-bar")
	mustNotExist(t, renameMarkerFile(m))
	if locks != 1 {
		t.Fatalf("the listing took the store lock %d times, want 1 for the marker it had to recover", locks)
	}

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("second ListMarketplaces: %v", err)
	}
	if locks != 1 {
		t.Fatalf("a listing over the recovered store took the store lock again; locks = %d, want 1 from the recovery alone", locks)
	}
}

// Compatibility with an older move-based writer at each interruption point:
// preserve a cache that has not moved, and reconcile paths only after it has.
// The existing marker names the exact destination in all four cases.
func TestMarketplaceNameMigration_CompletesTheRenameItsMarkerNames(t *testing.T) {
	const recorded = "a/b"
	moveClone := func(t *testing.T, m *Manager) {
		t.Helper()
		if err := os.Rename(m.marketplaceDir(recorded), m.marketplaceDir("a-b")); err != nil {
			t.Fatal(err)
		}
	}
	moveCache := func(t *testing.T, m *Manager) {
		t.Helper()
		moveClone(t, m)
		if err := os.Rename(filepath.Join(m.cacheDir(), recorded), filepath.Join(m.cacheDir(), "a-b")); err != nil {
			t.Fatal(err)
		}
	}
	writeRegistry := func(t *testing.T, m *Manager) {
		t.Helper()
		moveCache(t, m)
		reg := mustLoadRegistry(t, m)
		entry := installedAt(t, reg, registryKey("widget", recorded))
		entry.InstallPath = m.pluginCacheDir("a-b", "widget", "sha1")
		delete(reg.Plugins, registryKey("widget", recorded))
		reg.Plugins[registryKey("widget", "a-b")] = []InstallEntry{entry}
		if err := m.saveRegistry(reg); err != nil {
			t.Fatal(err)
		}
	}
	writeMarketplaces := func(t *testing.T, m *Manager) {
		t.Helper()
		writeRegistry(t, m)
		mk, err := m.loadMarketplaces()
		if err != nil {
			t.Fatal(err)
		}
		ref := mk[recorded]
		ref.InstallLocation = m.marketplaceDir("a-b")
		delete(mk, recorded)
		mk["a-b"] = ref
		if err := m.saveMarketplaces(mk); err != nil {
			t.Fatal(err)
		}
	}
	points := []struct {
		what  string
		crash func(*testing.T, *Manager)
	}{
		{"after the clone move", moveClone},
		{"after the cache move", moveCache},
		{"after the registry write", writeRegistry},
		{"after the marketplaces write", writeMarketplaces},
	}
	for _, point := range points {
		t.Run(point.what, func(t *testing.T) {
			m, _ := newQuietManager(t)
			plantLegacyMarketplace(t, m, recorded, "widget")
			plantRenameMarker(t, m, recorded, "a-b")
			point.crash(t, m)

			// Whichever operation takes the store lock next is what finishes
			// the rename, and a store with nothing refused left in it — the
			// last point below — is not one a listing locks.
			if err := m.migrateStore(context.Background()); err != nil {
				t.Fatalf("migrateStore: %v", err)
			}
			mk, err := m.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			ref := onlyMarketplace(t, mk, "a-b")
			if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
				t.Fatalf("InstallLocation = %q, want the clone the rename moved to %q", ref.InstallLocation, want)
			}
			mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
			reg := mustLoadRegistry(t, m)
			if len(reg.Plugins) != 1 {
				t.Fatalf("registry keys = %v, want widget@a-b alone", reg.Plugins)
			}
			entry := installedAt(t, reg, registryKey("widget", "a-b"))
			wantPath := m.pluginCacheDir("a-b", "widget", "sha1")
			if point.what == "after the clone move" {
				wantPath = m.pluginCacheDir(recorded, "widget", "sha1")
			}
			if want := wantPath; entry.InstallPath != want {
				t.Fatalf("widget's InstallPath = %q, want %q", entry.InstallPath, want)
			}
			mustExist(t, entry.InstallPath)
			mustNotExist(t, renameMarkerFile(m))

			mkBefore, regBefore := readStoreFile(t, m.marketplacesFile()), readStoreFile(t, m.registryPath())
			if err := m.migrateStore(context.Background()); err != nil {
				t.Fatalf("second migrateStore: %v", err)
			}
			if got := readStoreFile(t, m.marketplacesFile()); got != mkBefore {
				t.Fatalf("%s changed on the second run:\n%s", marketplacesFileName, got)
			}
			if got := readStoreFile(t, m.registryPath()); got != regBefore {
				t.Fatalf("%s changed on the second run:\n%s", registryFileName, got)
			}
		})
	}
}

// The other side of the same decision: the marker exists because an earlier run
// stopped mid-rename, so the directories may already be under the destination.
// A recovery then finds nothing under the old name, its undo is trivially empty,
// and dropping the marker would abandon a rename whose directories have really
// moved — the next run would number the record around an occupied destination
// and point its installs at a cache nothing created.
func TestMarketplaceNameMigration_ARecoveryOfAnAlreadyMovedRenameKeepsTheMarker(t *testing.T) {
	const recorded = "a/b"
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, recorded, "widget")
	// The earlier run moved both directories before it stopped.
	if err := os.Rename(m.marketplaceDir(recorded), m.marketplaceDir("a-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(m.cacheDir(), recorded), filepath.Join(m.cacheDir(), "a-b")); err != nil {
		t.Fatal(err)
	}
	plantRenameMarker(t, m, recorded, "a-b")
	orig := marketplaceAtomicWriteFile
	stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))

	if err := m.migrateStore(context.Background()); err == nil {
		t.Fatal("expected the recovery's marketplaces write to fail")
	}
	marketplaceAtomicWriteFile = orig
	mustExist(t, renameMarkerFile(m))

	// The marker is still the only record that a-b's directories belong to this
	// marketplace, so the next lock holder finishes the rename.
	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore after the kept marker: %v", err)
	}
	mustNotExist(t, renameMarkerFile(m))
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want the clone at %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	reg := mustLoadRegistry(t, m)
	entry := installedAt(t, reg, registryKey("widget", "a-b"))
	if want := m.pluginCacheDir("a-b", "widget", "sha1"); entry.InstallPath != want {
		t.Fatalf("widget's InstallPath = %q, want %q", entry.InstallPath, want)
	}
	mustExist(t, entry.InstallPath)
}

// Every rename writes its marker before it changes anything, the one with no
// directories of its own to move included: it still records itself in two
// files, a run can stop between them, and only a marker tells the next one
// that the keys already under the new name are this rename's rather than a
// removed marketplace's residue. The run's record of the alias families it has
// migrated is written before the marker, so a process that stops mid-rename
// still leaves the family for the next run.
func TestMarketplaceNameMigration_MarksTheRenameThatMovesNothing(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a", "b")
	plantLegacyMarketplace(t, m, "a/b", "widget")
	var written []string
	origWrite, origSave := marketplaceAtomicWriteFile, installSaveRegistry
	t.Cleanup(func() { marketplaceAtomicWriteFile, installSaveRegistry = origWrite, origSave })
	marketplaceAtomicWriteFile = func(path string, data []byte, perm os.FileMode) error {
		written = append(written, filepath.Base(path))
		return origWrite(path, data, perm)
	}
	installSaveRegistry = func(path string, reg Registry) error {
		written = append(written, filepath.Base(path))
		return origSave(path, reg)
	}

	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	marketplaceAtomicWriteFile, installSaveRegistry = origWrite, origSave
	want := strings.Join([]string{migrationRecordFileName, renameMarkerFileName, registryFileName, marketplacesFileName}, " ")
	if got := strings.Join(written, " "); got != want {
		t.Fatalf("store writes = %q, want %q", got, want)
	}
}

// A rename whose directories another marketplace owns re-keys the registry
// and records the new name, two writes a run can stop between. The marker
// names it, so the next run finishes that rename — the keys stay where the
// first write put them, the record follows, and the marketplace that owns the
// directories keeps every one of them — instead of reading those keys as
// residue and taking a numbered name that orphans them.
func TestMarketplaceNameMigration_CompletesARenameUnderAnotherMarketplacesDirs(t *testing.T) {
	m, _ := newQuietManager(t)
	pluginB := plantLegacyMarketplace(t, m, "a", "b")
	plantLegacyMarketplace(t, m, "a/b", "widget")
	plantRenameMarker(t, m, "a/b", "a-b")
	// Where the run stopped: widget's own plugin cache moved out of a's and
	// the registry re-keyed onto it, the marketplaces file not written. None
	// of a's own directories moved, because they are a's.
	widget := m.pluginCacheDir("a-b", "widget", "sha1")
	if err := os.MkdirAll(filepath.Join(m.cacheDir(), "a-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(m.cacheDir(), "a", "b", "widget"), filepath.Join(m.cacheDir(), "a-b", "widget")); err != nil {
		t.Fatal(err)
	}
	reg := mustLoadRegistry(t, m)
	entry := installedAt(t, reg, registryKey("widget", "a/b"))
	entry.InstallPath = widget
	delete(reg.Plugins, registryKey("widget", "a/b"))
	reg.Plugins[registryKey("widget", "a-b")] = []InstallEntry{entry}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	mustExist(t, pluginB)
	mustExist(t, widget)
	mustExist(t, filepath.Join(m.marketplaceDir("a/b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir("a-b"))
	mustNotExist(t, renameMarkerFile(m))
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a and a-b", mk)
	}
	ref, ok := mk["a-b"]
	if !ok {
		t.Fatalf("marketplaces = %v, want the rename the marker names finished", mk)
	}
	if ref.InstallLocation != "" {
		t.Fatalf("a-b's InstallLocation = %q, want the entry left unfetched", ref.InstallLocation)
	}
	if want := m.marketplaceDir("a"); mk["a"].InstallLocation != want {
		t.Fatalf("a's InstallLocation = %q, want %q", mk["a"].InstallLocation, want)
	}

	reg = mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@a-b and b@a", reg.Plugins)
	}
	if got := installedAt(t, reg, registryKey("widget", "a-b")).InstallPath; got != widget {
		t.Fatalf("widget's InstallPath = %q, want it where the crash left it at %q", got, widget)
	}
	if got := installedAt(t, reg, registryKey("b", "a")).InstallPath; got != pluginB {
		t.Fatalf("b's InstallPath = %q, want it untouched at %q", got, pluginB)
	}
}

// The plugin caches a blocked entry takes with it ride the marker like the
// directories a rename moves: a run that moved them and stopped before the
// registry write leaves the marker naming the rename, and the next run finds
// each directory already under the new name and records the paths the stopped
// run never wrote.
func TestMarketplaceNameMigration_CompletesThePluginCacheMovesItsMarkerNames(t *testing.T) {
	m, _ := newQuietManager(t)
	pluginP := plantLegacyMarketplace(t, m, "a", "p")
	plantLegacyMarketplace(t, m, "a/b", "widget")
	// Where the run stopped: widget's cache moved under the new name, and
	// neither store file written, so its key and its path are the old ones.
	if err := os.MkdirAll(filepath.Join(m.cacheDir(), "a-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(m.cacheDir(), "a", "b", "widget"), filepath.Join(m.cacheDir(), "a-b", "widget")); err != nil {
		t.Fatal(err)
	}
	plantRenameMarker(t, m, "a/b", "a-b")

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	reg := mustLoadRegistry(t, m)
	want := []string{
		"p@a installed at " + pluginP,
		"widget@a-b installed at " + m.pluginCacheDir("a-b", "widget", "sha1"),
	}
	if keyed := keyedInstalls(reg); !slices.Equal(keyed, want) {
		t.Fatalf("registry:\n%s\nwant:\n%s", strings.Join(keyed, "\n"), strings.Join(want, "\n"))
	}
	mustNotExist(t, filepath.Join(m.cacheDir(), "a", "b", "widget"))
	mustNotExist(t, renameMarkerFile(m))
	if len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a and a-b", mk)
	}
	if _, ok := mk["a-b"]; !ok {
		t.Fatalf("marketplaces = %v, want the rename the marker names finished", mk)
	}
}

// Between the crash and the next lock holder a user can record a marketplace
// under the name the unfinished rename was taking. Finishing onto it would
// drop that record and its source, and what sits under the name by then is a
// mix of what the rename moved there and what the user put there, which
// nothing left in the store tells apart. So the acquisition fails instead,
// naming both names and the marker the user can delete to abandon the rename.
func TestMarketplaceNameMigration_RefusesAMarkerWhoseDestinationIsTaken(t *testing.T) {
	const recorded = "a/b"
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, recorded, "widget")
	plantRenameMarker(t, m, recorded, "a-b")
	// Where the run stopped: the clone and the cache moved, neither store
	// file written.
	if err := os.Rename(m.marketplaceDir(recorded), m.marketplaceDir("a-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(m.cacheDir(), recorded), filepath.Join(m.cacheDir(), "a-b")); err != nil {
		t.Fatal(err)
	}
	// What the user added while the store was in that state.
	dir := makeDirectoryMarketplace(t, "acme", "gadget")
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	mk["a-b"] = MarketplaceRef{
		Source:          Source{Kind: SourceDirectory, Path: dir},
		InstallLocation: dir,
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	before := map[string]string{
		m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
		m.registryPath():     readStoreFile(t, m.registryPath()),
	}

	err = m.migrateStore(context.Background())
	for path, want := range before {
		if got := readStoreFile(t, path); got != want {
			t.Fatalf("%s changed:\n%s\nwant it as the crash and the user left it:\n%s", path, got, want)
		}
	}
	if err == nil {
		t.Fatal("expected the acquisition to fail on the taken name")
	}
	for _, want := range []string{`"` + recorded + `"`, `"a-b"`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), renameMarkerFile(m)) {
		t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
	}
	mustExist(t, renameMarkerFile(m))
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	mustExist(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"))
	mustExist(t, m.pluginCacheDir("a-b", "widget", "sha1"))
}

// A marker that cannot be removed names a rename the store already records:
// the rename is made, so there is nothing left to finish from it and nothing
// it can cost a later operation. The run says what it could not remove and
// carries on, rather than failing every store acquisition until the user
// deletes the file by hand.
func TestMarketplaceNameMigration_WarnsAboutAMarkerItCannotRemove(t *testing.T) {
	m := NewManager(t.TempDir())
	var stderr bytes.Buffer
	m.Stderr = &stderr
	plantLegacyMarketplace(t, m, "a/b", "widget")
	orig := marketplaceRemoveAll
	t.Cleanup(func() { marketplaceRemoveAll = orig })
	marketplaceRemoveAll = func(path string) error {
		if filepath.Base(path) == renameMarkerFileName {
			return errors.New("boom")
		}
		return orig(path)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want the clone the rename moved to %q", ref.InstallLocation, want)
	}
	if got := strings.Count(stderr.String(), renameMarkerFile(m)); got != 1 {
		t.Fatalf("stderr = %q, want one warning naming %s", stderr.String(), renameMarkerFile(m))
	}
	mustExist(t, renameMarkerFile(m))

	// The marker left behind names a rename the marketplaces file records, so
	// the next lock holder finds nothing to finish and drops it.
	marketplaceRemoveAll = orig
	recorded := readStoreFile(t, m.marketplacesFile())
	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	mustNotExist(t, renameMarkerFile(m))
	if got := readStoreFile(t, m.marketplacesFile()); got != recorded {
		t.Fatalf("%s changed on the second run:\n%s", marketplacesFileName, got)
	}
}

// A marker names the marketplace a rename renames and the name it takes, and
// the migration derives that second name, so it is one the store accepts. A
// marker naming neither, or naming a destination the store refuses, is no
// rename this store left in flight — a hand edit, or some other writer's file
// under the marker's name — and finishing it would move a clone onto whatever
// path that name derives, outside the marketplaces directory for a traversing
// one. It is dropped with a line saying what was wrong, and the entry
// migrates as it would have without it.
func TestMarketplaceNameMigration_DropsAMarkerThatNamesNoRename(t *testing.T) {
	markers := []struct {
		what string
		body string
		says string
	}{
		{"names nothing", `{}`, `names "" and ""`},
		{"names no destination", `{"from": "a/b", "to": ""}`, `names "a/b" and ""`},
		{"names a destination the store refuses", `{"from": "a/b", "to": "../escaped"}`, `"../escaped"`},
	}
	for _, marker := range markers {
		t.Run(marker.what, func(t *testing.T) {
			m := NewManager(t.TempDir())
			var stderr bytes.Buffer
			m.Stderr = &stderr
			plantLegacyMarketplace(t, m, "a/b", "widget")
			if err := os.WriteFile(renameMarkerFile(m), []byte(marker.body+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			mk, err := m.ListMarketplaces(context.Background())
			if err != nil {
				t.Fatalf("ListMarketplaces: %v", err)
			}
			ref := onlyMarketplace(t, mk, "a-b")
			if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
				t.Fatalf("InstallLocation = %q, want the clone the migration moved to %q", ref.InstallLocation, want)
			}
			mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
			mustExist(t, m.pluginCacheDir("a/b", "widget", "sha1"))
			mustNotExist(t, filepath.Join(m.Root, "escaped"))
			mustNotExist(t, renameMarkerFile(m))
			if !strings.Contains(stderr.String(), marker.says) {
				t.Fatalf("stderr = %q, want a line saying the marker %s", stderr.String(), marker.says)
			}
		})
	}
}

// A merge stopped after its registry write leaves the duplicate's keys under
// the record it folds into and both records in the marketplaces file. The
// marker names that merge, so the next run finishes it — the duplicate's
// record goes, its keys stay where the write put them — rather than reading
// those keys as residue and giving the duplicate a numbered name that orphans
// them.
func TestMarketplaceNameMigration_CompletesAMergeItsMarkerNames(t *testing.T) {
	const duplicate = "a/b"
	m, _ := newQuietManager(t)
	plantInterruptedMerge(t, m, duplicate)

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces: %v", err)
	}
	got := onlyMarketplace(t, mk, "a-b", fmt.Sprintf("marketplaces = %v, want a-b alone, the duplicate merged away", mk))
	if want := m.marketplaceDir("a-b"); got.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want the clone at %q", got.InstallLocation, want)
	}
	mustNotExist(t, renameMarkerFile(m))
	reg := mustLoadRegistry(t, m)
	if len(reg.Plugins) != 2 {
		t.Fatalf("registry keys = %v, want widget@a-b and gadget@a-b alone", reg.Plugins)
	}
	for _, plugin := range []string{"widget", "gadget"} {
		entry := installedAt(t, reg, registryKey(plugin, "a-b"))
		if want := m.pluginCacheDir("a-b", plugin, "sha1"); entry.InstallPath != want {
			t.Fatalf("%s's InstallPath = %q, want %q", plugin, entry.InstallPath, want)
		}
		mustExist(t, entry.InstallPath)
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

// A merge folds a duplicate into a record that stands until the one save that
// drops the duplicate, so a marker naming a destination nothing records names
// no merge this store can finish: the record it would fold into is one it
// would have to invent, and inventing it writes a marketplace with no source
// that every later read of the store fails on. The acquisition fails naming
// both names and the marker, and leaves the store as it found it.
func TestMarketplaceNameMigration_RefusesAMergeMarkerWithNoDestination(t *testing.T) {
	const duplicate = "a/b"
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, duplicate, "widget")
	plantMergeMarker(t, m, duplicate, "a-b")
	before := map[string]string{
		m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
		m.registryPath():     readStoreFile(t, m.registryPath()),
	}

	err := m.migrateStore(context.Background())
	for path, want := range before {
		if got := readStoreFile(t, path); got != want {
			t.Fatalf("%s changed:\n%s\nwant it as the marker was found beside it:\n%s", path, got, want)
		}
	}
	if err == nil {
		t.Fatal("expected the acquisition to fail on the destination nothing records")
	}
	for _, want := range []string{`"` + duplicate + `"`, `"a-b"`} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), renameMarkerFile(m)) {
		t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
	}
	mustExist(t, renameMarkerFile(m))
}

// A marker naming a destination the store cannot hold as a directory names no
// rename this store left in flight: finishing it would put a clone where no
// operation could derive it. It is stale, dropped with a warning, and the store
// it names is left alone.
func TestMarketplaceNameMigration_DropsAMarkerWhoseDestinationCannotBeADirectory(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a", "widget")
	plantRenameMarker(t, m, "a", strings.Repeat("b", 300))

	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore: %v", err)
	}
	mustNotExist(t, renameMarkerFile(m))
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	onlyMarketplace(t, mk, "a")
}

// Finishing a rename must follow only a location the entry recorded: an entry
// an interrupted fetch left has no recorded install location and keeps none,
// while one that recorded a location keeps one at the name the rename took.
func TestMarketplaceNameMigration_ARecoveryKeepsOnlyTheLocationTheEntryRecorded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded bool
	}{
		{"entry-never-recorded", false},
		{"entry-recorded", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newQuietManager(t)
			for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			ref := MarketplaceRef{
				Source:      Source{Kind: SourceURL, URL: "https://example.invalid/a.git"},
				LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
			}
			if tc.recorded {
				ref.InstallLocation = m.marketplaceDir("a")
			}
			if err := m.saveMarketplaces(Marketplaces{"a": ref}); err != nil {
				t.Fatal(err)
			}
			plantCatalog(t, m.marketplaceDir("a"))
			plantRenameMarker(t, m, "a", "a-b")

			if err := m.migrateStore(context.Background()); err != nil {
				t.Fatalf("migrateStore: %v", err)
			}
			mk, err := m.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			got := onlyMarketplace(t, mk, "a-b")
			want := ""
			if tc.recorded {
				want = m.marketplaceDir("a-b")
			}
			if got.InstallLocation != want {
				t.Fatalf("InstallLocation = %q, want %q", got.InstallLocation, want)
			}
		})
	}
}

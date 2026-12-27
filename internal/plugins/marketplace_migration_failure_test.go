package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A migration that cannot save is an edit that cannot save: the directories
// go back, the registry as found is what stays on disk, and the operation
// that took the lock fails with an error naming the entry. Once the store can
// be written again the next lock holder finishes the job.
func TestMarketplaceNameMigration_AFailedSaveLeavesTheStoreAsFound(t *testing.T) {
	failures := map[string]func() (restore func()){
		"the marketplaces file": func() func() {
			orig := marketplaceAtomicWriteFile
			marketplaceAtomicWriteFile = func(string, []byte, os.FileMode) error { return errors.New("boom") }
			return func() { marketplaceAtomicWriteFile = orig }
		},
		"the registry": func() func() {
			orig := installSaveRegistry
			installSaveRegistry = func(string, Registry) error { return errors.New("boom") }
			return func() { installSaveRegistry = orig }
		},
	}
	for what, inject := range failures {
		t.Run(what, func(t *testing.T) {
			m, _ := newQuietManager(t)
			widget := plantLegacyMarketplace(t, m, "foo@bar", "widget")
			before := map[string]string{
				m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
				m.registryPath():     readStoreFile(t, m.registryPath()),
			}
			restore := inject()
			t.Cleanup(restore)

			_, err := m.ListMarketplaces(context.Background())
			restore()
			if err == nil {
				t.Fatal("expected the save to fail")
			}
			if !strings.Contains(err.Error(), `"foo@bar"`) {
				t.Fatalf("error = %v, want it to name the entry", err)
			}
			for path, want := range before {
				if got := readStoreFile(t, path); got != want {
					t.Fatalf("%s changed after a failed save:\n%s", path, got)
				}
			}
			mustExist(t, filepath.Join(m.marketplaceDir("foo@bar"), ".claude-plugin", "marketplace.json"))
			mustExist(t, widget)
			mustNotExist(t, m.marketplaceDir("foo-bar"))
			mustNotExist(t, filepath.Join(m.cacheDir(), "foo-bar"))

			mk, err := m.ListMarketplaces(context.Background())
			if err != nil {
				t.Fatalf("ListMarketplaces once the store can be written: %v", err)
			}
			onlyMarketplace(t, mk, "foo-bar")
		})
	}
}

// A rename that cannot save puts its directories back, and the marker goes
// with them: the rename it named is undone, so there is nothing for the next
// lock holder to finish.
func TestMarketplaceNameMigration_AFailedSaveRemovesTheMarker(t *testing.T) {
	m, _ := newQuietManager(t)
	widget := plantLegacyMarketplace(t, m, "a/b", "widget")
	before := map[string]string{
		m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
		m.registryPath():     readStoreFile(t, m.registryPath()),
	}
	stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))

	_, err := m.ListMarketplaces(context.Background())
	if err == nil {
		t.Fatal("expected the save to fail")
	}
	mustNotExist(t, renameMarkerFile(m))
	for path, want := range before {
		if got := readStoreFile(t, path); got != want {
			t.Fatalf("%s changed after a failed save:\n%s", path, got)
		}
	}
	mustExist(t, widget)
	mustExist(t, filepath.Join(m.marketplaceDir("a/b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir("a-b"))
	mustNotExist(t, filepath.Join(m.cacheDir(), "a-b"))
}

// A move that fails and puts back everything it moved leaves the store at the
// old name, so there is nothing for a marker to resume: it is dropped and the
// failure is reported. A marker left here makes every later lock holder retry
// the same rename, and refuse the whole store once something else takes the
// destination.
func TestMarketplaceNameMigration_AFailedMoveThatRollsBackRemovesTheMarker(t *testing.T) {
	m, _ := newQuietManager(t)
	widget := plantLegacyMarketplace(t, m, "a/b", "widget")
	stubMarketplaceRenameError(t, errors.New("boom"), func(_, to string) bool { return to == m.marketplaceDir("a-b") })

	_, err := m.ListMarketplaces(context.Background())
	if err == nil {
		t.Fatal("expected the clone move to fail")
	}
	mustNotExist(t, renameMarkerFile(m))
	mustExist(t, widget)
	mustExist(t, filepath.Join(m.marketplaceDir("a/b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, m.marketplaceDir("a-b"))
	mustNotExist(t, filepath.Join(m.cacheDir(), "a-b"))
}

// A failed marketplace save followed by a failed clone rollback leaves the
// journal marker in place, with the original published cache untouched.
func TestMarketplaceNameMigration_AFailedCloneRollbackKeepsTheMarker(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	orig, write := marketplaceRename, marketplaceAtomicWriteFile
	t.Cleanup(func() { marketplaceRename, marketplaceAtomicWriteFile = orig, write })
	saveFailures, rollbackFailures := 0, 0
	marketplaceAtomicWriteFile = func(path string, data []byte, perm os.FileMode) error {
		if filepath.Base(path) == marketplacesFileName {
			saveFailures++
			return os.ErrPermission
		}
		return write(path, data, perm)
	}
	// The clone moves, the marketplace save fails, and the clone cannot be
	// renamed back. Recovery still needs the marker.
	marketplaceRename = func(from, to string) error {
		if from == m.marketplaceDir("a-b") {
			rollbackFailures++
			return errors.New("clone rollback failed")
		}
		return orig(from, to)
	}

	_, err := m.ListMarketplaces(context.Background())
	marketplaceRename, marketplaceAtomicWriteFile = orig, write
	if err == nil {
		t.Fatal("expected failed save and clone rollback")
	}
	mustExist(t, renameMarkerFile(m))
	if strings.Contains(err.Error(), renameMarkerFile(m)) {
		t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
	}
	if _, ok := errors.AsType[*pathFreeError](err); !ok {
		t.Fatalf("error type = %T, want path-free failure", err)
	}
	if saveFailures != 1 || rollbackFailures != 1 {
		t.Fatalf("injected save failures=%d, rollback failures=%d, want one each", saveFailures, rollbackFailures)
	}
	mustExist(t, m.marketplaceDir("a-b"))
	mustNotExist(t, m.marketplaceDir("a/b"))
	mustExist(t, m.pluginCacheDir("a/b", "widget", "sha1"))
}

// A recovery that cannot finish the rename but puts everything back — the
// registry restored, the directories undone — leaves the store at the old
// name, so the marker goes and the refused name migrates afresh on the next
// lock. A marker left here makes every later lock holder retry the same
// destination, and refuse the whole store once that destination is taken.
func TestMarketplaceNameMigration_ARecoveryThatRollsBackRemovesTheMarker(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	plantRenameMarker(t, m, "a/b", "a-b")
	orig := marketplaceAtomicWriteFile
	stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))

	err := m.migrateStore(context.Background())
	if err == nil {
		t.Fatal("expected the recovery's marketplaces write to fail")
	}
	// The error has to carry the save failure the rollback was recovering
	// from; wrapping a nil here would report a cause that never happened.
	// saveRename scrubs the raw error (this machine's absolute plugin-store
	// path) before it reaches this caller, so the file it names is what
	// proves the cause is real rather than a nil silently joined in.
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("recovery error = %v, want it to name the failed save's file (%s)", err, marketplacesFileName)
	}
	marketplaceAtomicWriteFile = orig
	mustNotExist(t, renameMarkerFile(m))

	// The store is at the old name and the marker is gone, so the next lock
	// holder migrates it afresh instead of retrying a dead destination.
	if err := m.migrateStore(context.Background()); err != nil {
		t.Fatalf("migrateStore after the rolled-back recovery: %v", err)
	}
	mustNotExist(t, renameMarkerFile(m))
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	onlyMarketplace(t, mk, "a-b")
}

// A save that fails and cannot put the registry back leaves the old record
// beside the new keys, which is the store between the two names and exactly
// what the marker is for: the rollback reached neither state, so the marker
// stays, the error says where it is, and the next lock holder finishes the
// rename from whatever the failure left.
func TestMarketplaceNameMigration_AFailedRestoreKeepsTheMarker(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	origWrite, origSave := marketplaceAtomicWriteFile, installSaveRegistry
	t.Cleanup(func() { marketplaceAtomicWriteFile, installSaveRegistry = origWrite, origSave })
	stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))
	// The registry is saved twice: once for the rename, once to put it back.
	// Only the second fails, so what the failure leaves on disk keys this
	// marketplace's plugins under the new name.
	saves := 0
	installSaveRegistry = func(path string, reg Registry) error {
		saves++
		if saves > 1 {
			return errors.New("boom")
		}
		return origSave(path, reg)
	}

	_, err := m.ListMarketplaces(context.Background())
	marketplaceAtomicWriteFile, installSaveRegistry = origWrite, origSave
	if err == nil {
		t.Fatal("expected the save to fail")
	}
	mustExist(t, renameMarkerFile(m))
	if strings.Contains(err.Error(), renameMarkerFile(m)) {
		t.Fatalf("error = %v, want no absolute path in the client-facing error", err)
	}
	if !errors.Is(err, errStoreBetweenNames) {
		t.Fatalf("error = %v, want errors.Is(err, errStoreBetweenNames)", err)
	}

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces once the store can be written: %v", err)
	}
	ref := onlyMarketplace(t, mk, "a-b")
	if want := m.marketplaceDir("a-b"); ref.InstallLocation != want {
		t.Fatalf("InstallLocation = %q, want the clone the rename moved to %q", ref.InstallLocation, want)
	}
	mustExist(t, filepath.Join(m.marketplaceDir("a-b"), ".claude-plugin", "marketplace.json"))
	mustNotExist(t, renameMarkerFile(m))
	reg := mustLoadRegistry(t, m)
	entry := installedAt(t, reg, registryKey("widget", "a-b"))
	if want := m.pluginCacheDir("a/b", "widget", "sha1"); entry.InstallPath != want {
		t.Fatalf("widget's InstallPath = %q, want %q", entry.InstallPath, want)
	}
	mustExist(t, entry.InstallPath)
}

// A failed save leaves blocked-name plugin caches and metadata as found.
// Retrying rekeys them without moving or replacing their published paths.
func TestMarketplaceNameMigration_AFailedSavePutsThePluginCachesBack(t *testing.T) {
	m, _ := newQuietManager(t)
	pluginP := plantLegacyMarketplace(t, m, "a", "p")
	widget := plantLegacyMarketplace(t, m, "a/b", "widget")
	before := map[string]string{
		m.marketplacesFile(): readStoreFile(t, m.marketplacesFile()),
		m.registryPath():     readStoreFile(t, m.registryPath()),
	}
	orig := installSaveRegistry
	installSaveRegistry = func(string, Registry) error { return errors.New("boom") }
	t.Cleanup(func() { installSaveRegistry = orig })

	_, err := m.ListMarketplaces(context.Background())
	installSaveRegistry = orig
	if err == nil {
		t.Fatal("expected the save to fail")
	}
	if !strings.Contains(err.Error(), `"a/b"`) {
		t.Fatalf("error = %v, want it to name the entry", err)
	}
	for path, want := range before {
		if got := readStoreFile(t, path); got != want {
			t.Fatalf("%s changed after a failed save:\n%s", path, got)
		}
	}
	mustExist(t, widget)
	mustExist(t, pluginP)
	mustNotExist(t, filepath.Join(m.cacheDir(), "a-b"))
	mustNotExist(t, renameMarkerFile(m))

	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("ListMarketplaces once the store can be written: %v", err)
	}
	if _, ok := mk["a-b"]; !ok || len(mk) != 2 {
		t.Fatalf("marketplaces = %v, want a and a-b", mk)
	}
	reg := mustLoadRegistry(t, m)
	if got, want := installedAt(t, reg, registryKey("widget", "a-b")).InstallPath, m.pluginCacheDir("a/b", "widget", "sha1"); got != want {
		t.Fatalf("widget's InstallPath = %q, want %q", got, want)
	}
}

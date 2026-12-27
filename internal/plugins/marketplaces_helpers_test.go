package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// onlyMarketplace asserts mk records name and nothing else, returning that
// marketplace's reference.
func onlyMarketplace(t *testing.T, mk Marketplaces, name string, failure ...string) MarketplaceRef {
	t.Helper()
	ref, ok := mk[name]
	if !ok || len(mk) != 1 {
		if len(failure) > 0 {
			t.Fatal(failure[0])
		}
		t.Fatalf("marketplaces = %v, want %s alone", mk, name)
	}
	return ref
}

// mustLoadRegistry loads the store's registry, failing the test on error.
func mustLoadRegistry(t *testing.T, m *Manager) Registry {
	t.Helper()
	reg, err := m.loadRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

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

// readStoreFileIfAny reads one of the store's JSON files, or "" when the store
// has not written it yet, for the tests that assert a refused edit left it as
// it was.
func readStoreFileIfAny(path string) string {
	body, _ := os.ReadFile(path)
	return string(body)
}

// readStoreFile reads one of the store's JSON files, for the tests that assert
// a failed edit left it byte-identical.
func readStoreFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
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

// plantLegacyMarketplace records a git-backed marketplace under name as an
// older evener would have written it, whatever the store refuses about the
// name today: a clone at <marketplaces>/<name> holding a catalog, plugin
// materialized under cache/<name>/<plugin>/<sha>, and the registry entry
// <plugin>@<name> pointing at it. It returns that install path.
//
// Its own saveMarketplaces/saveRegistry calls run outside any lockStore
// session, so they mark m.pendingStoreChanged the way a real mutation would;
// this fixture clears that flag before returning so the caller's own next
// lockStore session reports only what it itself changed.
func plantLegacyMarketplace(t *testing.T, m *Manager, name, plugin string) string {
	t.Helper()
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	clone := plantCatalog(t, m.marketplaceDir(name))
	mk[name] = MarketplaceRef{
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/" + plugin + ".git"},
		InstallLocation: clone,
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	installPath := m.pluginCacheDir(name, plugin, "sha1")
	writePlugin(t, installPath, plugin, nil)
	reg := mustLoadRegistry(t, m)
	reg.Plugins[registryKey(plugin, name)] = []InstallEntry{{
		InstallPath: installPath,
		Version:     "1.0.0",
		Enabled:     true,
		Source:      Source{Kind: SourceGitHub, Repo: "o/" + plugin},
	}}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}
	m.pendingStoreChanged = StoreChanged{}
	return installPath
}

// plantLegacyDirectoryMarketplace records a directory-source marketplace under
// name as an older evener would have, with plugin referenced in place inside
// it. The install entry's own source is what decides whether a sweep upgrades
// it at all, so the caller gives that.
func plantLegacyDirectoryMarketplace(t *testing.T, m *Manager, name, plugin string, src Source) {
	t.Helper()
	dir := makeDirectoryMarketplace(t, "acme", plugin)
	if err := m.saveMarketplaces(Marketplaces{name: {
		Source:          Source{Kind: SourceDirectory, Path: dir},
		InstallLocation: dir,
		LastUpdated:     time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.saveRegistry(Registry{Version: 2, Plugins: map[string][]InstallEntry{
		registryKey(plugin, name): {{
			InstallPath: filepath.Join(dir, "plugins", plugin),
			Version:     "1.0.0",
			Enabled:     true,
			AutoUpgrade: true,
			Source:      src,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
}

// plantOneSource records every one of names as naming the source the first of
// them names, which is what makes them aliases of the one marketplace rather
// than separate marketplaces deriving the one pair of directories.
// plantLegacyMarketplace names each source after the plugin it plants, so
// aliases planted with a plugin apiece arrive naming a marketplace apiece.
func plantOneSource(t *testing.T, m *Manager, names ...string) {
	t.Helper()
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names[1:] {
		ref, ok := mk[name]
		if !ok {
			t.Fatalf("%s is not recorded: %v", name, mk)
		}
		ref.Source = mk[names[0]].Source
		mk[name] = ref
	}
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
}

// mustBeTheMigratedStore is what a sweep over a plantLegacyDirectoryMarketplace
// store recorded as "foo@bar" has to leave behind: the marketplace under its
// migrated name, and widget keyed under that.
func mustBeTheMigratedStore(t *testing.T, m *Manager) {
	t.Helper()
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	onlyMarketplace(t, mk, "foo-bar", fmt.Sprintf("%s holds %v, want foo-bar alone", marketplacesFileName, mk))
	reg := mustLoadRegistry(t, m)
	if _, ok := reg.Plugins[registryKey("widget", "foo-bar")]; !ok || len(reg.Plugins) != 1 {
		t.Fatalf("registry keys = %v, want widget@foo-bar alone", reg.Plugins)
	}
}

// installedAt is the one entry the registry holds under key, or a failure
// naming what it holds instead.
func installedAt(t *testing.T, reg Registry, key string) InstallEntry {
	t.Helper()
	entries, ok := reg.Plugins[key]
	if !ok || len(entries) != 1 {
		t.Fatalf("registry has no single entry under %s: %v", key, reg.Plugins)
	}
	return entries[0]
}

// keyedInstalls is the registry as one sorted picture: every plugin against
// the key it is under and the path it is installed at, marked where that path
// is not on disk. A migration decides key and path together, so a test that
// compares the whole picture says what the store came out as, rather than the
// first thing about it that was wrong.
func keyedInstalls(reg Registry) []string {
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
	return keyed
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is there (stat: %v)", path, err)
	}
}

// renameMarkerFile is where the migration keeps the marker naming the rename
// it has in flight. The tests name the file and write its JSON themselves,
// because it is what one run leaves for the next: the evener that reads it is
// never the one that wrote it.
func renameMarkerFile(m *Manager) string {
	return filepath.Join(m.Root, "marketplace-rename.json")
}

// plantRenameMarker leaves the marker a rename writes before it moves
// anything, which is what a run that exited mid-rename leaves behind.
func plantRenameMarker(t *testing.T, m *Manager, from, to string) {
	t.Helper()
	body := fmt.Sprintf("{\n  \"from\": %q,\n  \"to\": %q\n}\n", from, to)
	if err := os.WriteFile(renameMarkerFile(m), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// plantMergeMarker leaves the marker a merge writes before it moves any keys,
// which is what a run that exited mid-merge leaves behind.
func plantMergeMarker(t *testing.T, m *Manager, from, to string) {
	t.Helper()
	body := fmt.Sprintf("{\n  \"from\": %q,\n  \"to\": %q,\n  \"merge\": true\n}\n", from, to)
	if err := os.WriteFile(renameMarkerFile(m), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// plantInterruptedMerge leaves the store where an interrupted merge stopped:
// the longer alias "a/./b" renamed to "a-b", taking the one clone and the one
// cache both records derive, with both store files recording that, the other
// record still under its alias, and the merge's marker left on disk for the
// next lock holder. The two records install a plugin apiece (widget, gadget),
// which is what the merge folds together.
func plantInterruptedMerge(t *testing.T, m *Manager, duplicate string) {
	t.Helper()
	plantLegacyMarketplace(t, m, "a/./b", "widget")
	plantLegacyMarketplace(t, m, duplicate, "gadget")
	plantOneSource(t, m, "a/./b", duplicate)
	if err := os.Rename(m.marketplaceDir(duplicate), m.marketplaceDir("a-b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(m.cacheDir(), duplicate), filepath.Join(m.cacheDir(), "a-b")); err != nil {
		t.Fatal(err)
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref := mk["a/./b"]
	ref.InstallLocation = m.marketplaceDir("a-b")
	delete(mk, "a/./b")
	mk["a-b"] = ref
	if err := m.saveMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	reg := mustLoadRegistry(t, m)
	for _, moved := range []struct{ recorded, plugin string }{{"a/./b", "widget"}, {duplicate, "gadget"}} {
		entry := installedAt(t, reg, registryKey(moved.plugin, moved.recorded))
		entry.InstallPath = m.pluginCacheDir("a-b", moved.plugin, "sha1")
		delete(reg.Plugins, registryKey(moved.plugin, moved.recorded))
		reg.Plugins[registryKey(moved.plugin, "a-b")] = []InstallEntry{entry}
	}
	if err := m.saveRegistry(reg); err != nil {
		t.Fatal(err)
	}
	plantMergeMarker(t, m, duplicate, "a-b")
}

// newQuietManager builds a Manager over a fresh temp store with Stderr
// discarded, plus the background context its caller drives calls with.
func newQuietManager(t *testing.T) (*Manager, context.Context) {
	t.Helper()
	m, ctx := newManagerCtx(t)
	m.Stderr = io.Discard
	return m, ctx
}

// stubMarketplaceWriteError fails every store atomic write with err and
// restores the primitive when the test ends.
func stubMarketplaceWriteError(t *testing.T, err error) {
	t.Helper()
	orig := marketplaceAtomicWriteFile
	t.Cleanup(func() { marketplaceAtomicWriteFile = orig })
	marketplaceAtomicWriteFile = func(string, []byte, os.FileMode) error { return err }
}

// stubMarketplaceWritePathError fails every store atomic write with a real
// *fs.PathError naming path - what atomicWriteFile itself returns.
func stubMarketplaceWritePathError(t *testing.T, path string) {
	t.Helper()
	stubMarketplaceWriteError(t, &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")})
}

// stubMarketplaceWritePathErrorFor fails the store atomic write only when it
// targets path, letting every other write through.
func stubMarketplaceWritePathErrorFor(t *testing.T, path string) {
	t.Helper()
	orig := marketplaceAtomicWriteFile
	t.Cleanup(func() { marketplaceAtomicWriteFile = orig })
	marketplaceAtomicWriteFile = func(p string, b []byte, mode os.FileMode) error {
		if p == path {
			return &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")}
		}
		return orig(p, b, mode)
	}
}

// stubMarketplaceWriteFailingFile fails the store atomic write whose target's
// base name is file, letting every other write through.
func stubMarketplaceWriteFailingFile(t *testing.T, file string, err error) {
	t.Helper()
	orig := marketplaceAtomicWriteFile
	t.Cleanup(func() { marketplaceAtomicWriteFile = orig })
	marketplaceAtomicWriteFile = func(p string, data []byte, perm os.FileMode) error {
		if filepath.Base(p) == file {
			return err
		}
		return orig(p, data, perm)
	}
}

// stubMarketplaceRemovePathError fails the recursive remove of exactly path
// with a real *fs.PathError naming it, letting every other remove through.
func stubMarketplaceRemovePathError(t *testing.T, path string) {
	t.Helper()
	orig := marketplaceRemoveAll
	t.Cleanup(func() { marketplaceRemoveAll = orig })
	marketplaceRemoveAll = func(p string) error {
		if p == path {
			return &fs.PathError{Op: "remove", Path: path, Err: errors.New("permission denied")}
		}
		return orig(p)
	}
}

// stubMarketplaceRenamePathError fails the rename pair matches names with a
// real *fs.PathError naming path, letting every other rename through.
func stubMarketplaceRenamePathError(t *testing.T, path string, matches func(from, to string) bool) {
	t.Helper()
	stubMarketplaceRenameError(t, &fs.PathError{Op: "rename", Path: path, Err: errors.New("permission denied")}, matches)
}

// stubMarketplaceRenameError fails the rename matches names with err, letting
// every other rename through, and restores the primitive when the test ends.
func stubMarketplaceRenameError(t *testing.T, err error, matches func(from, to string) bool) {
	t.Helper()
	orig := marketplaceRename
	t.Cleanup(func() { marketplaceRename = orig })
	marketplaceRename = func(from, to string) error {
		if matches(from, to) {
			return err
		}
		return orig(from, to)
	}
}

// stubInstallSavePathError fails every registry save with a real *fs.PathError
// naming path.
func stubInstallSavePathError(t *testing.T, path string) {
	stubInstallSaveError(t, &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")})
}

// stubInstallSaveError fails every registry save with err and restores the
// primitive when the test ends.
func stubInstallSaveError(t *testing.T, err error) {
	t.Helper()
	orig := installSaveRegistry
	t.Cleanup(func() { installSaveRegistry = orig })
	installSaveRegistry = func(string, Registry) error { return err }
}

// stubRegistrySaveFailingSecondWrite lets a caller's first registry save (the
// rekeyed one saveRename writes) land and fails the restore write that follows
// with a *fs.PathError naming its own path.
func stubRegistrySaveFailingSecondWrite(t *testing.T) {
	t.Helper()
	orig := installSaveRegistry
	t.Cleanup(func() { installSaveRegistry = orig })
	calls := 0
	installSaveRegistry = func(p string, reg Registry) error {
		calls++
		if calls == 1 {
			return orig(p, reg)
		}
		return &fs.PathError{Op: "write", Path: p, Err: errors.New("permission denied")}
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

package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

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
	reg := mustLoadRegistry(t, m)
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
	regBefore := mustLoadRegistry(t, m)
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
			reg := mustLoadRegistry(t, m)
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
		regBefore := mustLoadRegistry(t, m)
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

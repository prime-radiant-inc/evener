package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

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

// A marketplace takes its name from the caller or, failing that, from its
// catalog; one that has neither is refused and nothing is recorded.
func TestAddMarketplace_ACatalogWithNoNameNeedsOneFromTheCaller(t *testing.T) {
	dir := t.TempDir()
	testfs.WriteFile(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"), `{"owner":{"name":"o"},"plugins":[]}`)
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
	m, ctx := newQuietManager(t)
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
			m, ctx := newQuietManager(t)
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

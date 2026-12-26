package plugins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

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

// sweepFixture carries the paths a sweep-guard row asserts on. name is the
// marketplace the operation runs against; clone is its <marketplaces>/<name>
// directory; dir is a directory source; sentinel is a live file the sweep must
// keep; link and hop are symlinks whose survival proves the guard walked them.
type sweepFixture struct {
	name     string
	clone    string
	dir      string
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
	return m, sweepFixture{name: "acme", clone: clone, sentinel: sentinel}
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
			if _, err := os.Lstat(f.clone); !os.IsNotExist(err) {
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

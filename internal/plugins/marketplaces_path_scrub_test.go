package plugins

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each test below forces a write or rollback primitive to fail with a real
// *fs.PathError - what atomicWriteFile/os.RemoveAll actually return, naming
// this machine's absolute plugin-store path in its own Error() text - and
// asserts the caller's wire error carries none of it. The path only reaches
// m.Stderr (discarded here), never the returned error (#1700).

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

// ensureFetched (reached here via Browse's lazy backfill) has no rollback of
// its own: the freshly-cloned directory stays on disk, and the metadata save
// that would have recorded it is the only thing that failed.
func TestEnsureFetchedSaveFailureNamesNoPath(t *testing.T) {
	m, ctx := newQuietManager(t)
	if err := m.saveMarketplaces(Marketplaces{"market-a": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"}}}); err != nil {
		t.Fatal(err)
	}
	origClone := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = origClone })
	marketplaceGitClone = func(_ context.Context, _, dest, _, _ string) error { return os.MkdirAll(dest, 0o755) }

	path := m.marketplacesFile()
	stubMarketplaceWritePathError(t, path)

	_, err := m.Browse(ctx, "market-a")
	if err == nil {
		t.Fatal("Browse = nil, want the failed backfill save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "market-a") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// AddMarketplace's save failure, with a clean rollback of the fetched clone,
// is a plain refusal - but the save error itself is atomicWriteFile's own,
// which names the store's path.
func TestAddMarketplaceSaveFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	src := makeMarketplaceRepo(t, "market-a")

	path := m.marketplacesFile()
	stubMarketplaceWritePathError(t, path)

	_, err := m.AddMarketplace(ctx, "market-a", Source{Kind: SourceURL, URL: src})
	if err == nil {
		t.Fatal("AddMarketplace = nil, want the failed save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if _, statErr := os.Stat(m.marketplaceDir("market-a")); !os.IsNotExist(statErr) {
		t.Fatalf("clone survived a rolled-back Add: %v", statErr)
	}
}

// When AddMarketplace's own rollback of the freshly-fetched clone also
// fails, the store is left changed - and the rollback failure (os.RemoveAll's
// own *fs.PathError) must not reach the caller either.
func TestAddMarketplaceRollbackFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	src := makeMarketplaceRepo(t, "market-a")

	stubMarketplaceWriteError(t, errors.New("the store file could not be written"))
	clonePath := m.marketplaceDir("market-a")
	stubMarketplaceRemovePathError(t, clonePath)

	_, err := m.AddMarketplace(ctx, "market-a", Source{Kind: SourceURL, URL: src})
	if err == nil {
		t.Fatal("AddMarketplace = nil, want the failed save reported")
	}
	if strings.Contains(err.Error(), clonePath) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "market-a") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// RemoveMarketplace's metadata save is attempted before the clone's own
// removal, so a save failure is a plain refusal - but its own error still
// names the store's path.
func TestRemoveMarketplaceSaveFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	src := makeMarketplaceRepo(t, "market-a")
	mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceURL, URL: src})

	path := m.marketplacesFile()
	stubMarketplaceWritePathError(t, path)

	err := m.RemoveMarketplace(ctx, "market-a")
	if err == nil {
		t.Fatal("RemoveMarketplace = nil, want the failed save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if _, statErr := os.Stat(m.marketplaceDir("market-a")); statErr != nil {
		t.Fatalf("the clone was removed after a failed save: %v", statErr)
	}
}

// Once RemoveMarketplace's save has landed, a failure removing the now
// orphaned clone is litter the caller cannot undo, reported as an error that
// must not carry os.RemoveAll's own path.
func TestRemoveMarketplaceCloneRemovalFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	src := makeMarketplaceRepo(t, "market-a")
	mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceURL, URL: src})

	clonePath := m.marketplaceDir("market-a")
	stubMarketplaceRemovePathError(t, clonePath)

	err := m.RemoveMarketplace(ctx, "market-a")
	if err == nil {
		t.Fatal("RemoveMarketplace = nil, want the failed clone removal reported")
	}
	if strings.Contains(err.Error(), clonePath) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !errors.Is(err, ErrMarketplaceUnregisteredCloneRemains) {
		t.Fatalf("err = %v, want errors.Is(err, ErrMarketplaceUnregisteredCloneRemains): a caller must be able to tell this applied-with-litter outcome from a plain refusal", err)
	}
	list, listErr := m.ListMarketplaces(ctx)
	if listErr != nil {
		t.Fatalf("ListMarketplaces: %v", listErr)
	}
	if _, ok := list["market-a"]; ok {
		t.Fatalf("marketplace still listed after its save-then-remove: %v", list)
	}
}

// A retry after the litter above finds no entry for "market-a" in
// known_marketplaces.json (the unregister save already landed), so it reads
// as a plain lookup miss - ErrMarketplaceNotFound, exactly as a name that was
// never registered at all. RemoveMarketplace does not touch the filesystem
// on a miss to tell the two apart: name is caller-controlled here, and
// deriving m.marketplaceDir(name) from an unvalidated name to stat or remove
// it would let "", "..", or "../x" reach outside the marketplace it was
// never validated against (see
// TestRemoveMarketplace_LookupMissTouchesNothingOnDisk). Whoever wants the
// litter cleaned up retries some other way.
func TestRemoveMarketplaceRetryAfterCloneRemovalFailureReportsNotFound(t *testing.T) {
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	src := makeMarketplaceRepo(t, "market-a")
	mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceURL, URL: src})

	clonePath := m.marketplaceDir("market-a")
	stubMarketplaceRemovePathError(t, clonePath)

	if err := m.RemoveMarketplace(ctx, "market-a"); !errors.Is(err, ErrMarketplaceUnregisteredCloneRemains) {
		t.Fatalf("first RemoveMarketplace = %v, want ErrMarketplaceUnregisteredCloneRemains", err)
	}
	mustExist(t, clonePath)

	// The retry: the entry is already gone from known_marketplaces.json, so
	// this is a plain lookup miss.
	err := m.RemoveMarketplace(ctx, "market-a")
	if !errors.Is(err, ErrMarketplaceNotFound) {
		t.Fatalf("retry RemoveMarketplace = %v, want ErrMarketplaceNotFound", err)
	}
	mustExist(t, clonePath) // the retry never touches the filesystem on a miss
}

// RemoveMarketplace derives m.marketplaceDir(name) from name without
// validating it first. A miss must never reach the filesystem with that
// unvalidated name: "" resolves to the marketplaces directory itself, and
// ".." to its parent - either one handed to marketplaceRemoveAll on a
// caller-controlled miss would delete far more than a leftover clone.
func TestRemoveMarketplace_LookupMissTouchesNothingOnDisk(t *testing.T) {
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	src := makeMarketplaceRepo(t, "market-a")
	mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceURL, URL: src})

	var removed []string
	origRemove := marketplaceRemoveAll
	t.Cleanup(func() { marketplaceRemoveAll = origRemove })
	marketplaceRemoveAll = func(p string) error {
		removed = append(removed, p)
		return nil
	}

	for _, name := range []string{"", "..", "../x", "does-not-exist"} {
		err := m.RemoveMarketplace(ctx, name)
		if !errors.Is(err, ErrMarketplaceNotFound) {
			t.Fatalf("RemoveMarketplace(%q) = %v, want ErrMarketplaceNotFound", name, err)
		}
	}
	if len(removed) != 0 {
		t.Fatalf("marketplaceRemoveAll called on a lookup miss: %v", removed)
	}
	if _, err := os.Stat(m.marketplacesDir()); err != nil {
		t.Fatalf("the marketplaces directory itself was touched: %v", err)
	}
	mustExist(t, m.marketplaceDir("market-a"))
}

// RefreshMarketplace's save failure, after a directory-source refresh (which
// touches no disk beyond LastUpdated), is a plain metadata-save failure.
func TestRefreshMarketplaceSaveFailureNamesNoPath(t *testing.T) {
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceDirectory, Path: makeMarketplaceRepoDirNoGit(t, "market-a")})

	path := m.marketplacesFile()
	stubMarketplaceWritePathError(t, path)

	err := m.RefreshMarketplace(ctx, "market-a")
	if err == nil {
		t.Fatal("RefreshMarketplace = nil, want the failed save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
}

// EditMarketplace's fail closure returns the save error unchanged when the
// outer rollback (undoSwap/runUndo) succeeds - the common case for a
// re-source's save failing after the swap-in. saveMarketplaces' error is
// atomicWriteFile's own *fs.PathError, naming this machine's absolute
// plugin-store path directly.
func TestEditMarketplaceSaveFailureRollbackSucceedsNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})

	path := m.marketplacesFile()
	stubMarketplaceWritePathError(t, path)

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the save to fail")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name %s", err, marketplacesFileName)
	}
}

// EditMarketplace's fail closure scrubs every failure that is not already
// path-free. This covers the branch where the closure's own outer rollback
// (undoSwap/runUndo) also fails - a re-source's swap-in succeeding but the
// save after it failing, and the swap's own undo failing too.
func TestEditMarketplaceRollbackFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})

	swappedIn := m.marketplaceDir("acme")
	stubMarketplaceWriteError(t, errors.New("boom"))
	stubMarketplaceRemovePathError(t, swappedIn)

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the save to fail")
	}
	if strings.Contains(err.Error(), swappedIn) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// An edit reads both store files before it decides anything. A read failure
// is built as "reading <absolute path>: ...", so it must be scrubbed like the
// write side is (#1854).
func TestEditMarketplaceUnreadableMarketplacesFileNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if err := os.WriteFile(m.marketplacesFile(), []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the marketplaces read to fail")
	}
	if strings.Contains(err.Error(), m.marketplacesFile()) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name %s", err, marketplacesFileName)
	}
}

func TestEditMarketplaceUnreadableRegistryFileNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if err := os.WriteFile(m.registryPath(), []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the registry read to fail")
	}
	if strings.Contains(err.Error(), m.registryPath()) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), registryFileName) {
		t.Fatalf("err = %v, want it to name %s", err, registryFileName)
	}
}

// Scrubbing must not cost a caller the identity it acts on: a cancelled
// request still has to read as context.Canceled even though the lock error it
// came from named the lock file's absolute path (#1854).
func TestEditMarketplaceCancellationKeepsIdentity(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"})
	if err == nil {
		t.Fatal("expected the cancelled edit to fail")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want errors.Is(err, context.Canceled)", err)
	}
}

// A store that cannot be used at all is not a failure to hide behind "see the
// hub's log": the client has to be told to fix the store root, not to retry,
// and that reason carries no path (#1854).
func TestEditMarketplaceStoreRootFailureKeepsItsReason(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	m.Root = ""

	_, err := m.EditMarketplace(context.Background(), "acme", "", &Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"})
	if err == nil {
		t.Fatal("expected the missing store root to fail the edit")
	}
	if !errors.Is(err, errStoreRootUnset) {
		t.Fatalf("err = %v, want errors.Is(err, errStoreRootUnset)", err)
	}
}

// Lock contention is transient and actionable - retry shortly - and only the
// lock file's path needs scrubbing, so the reason survives path-free.
func TestEditFailureIdentityPreservesLockContention(t *testing.T) {
	err := fmt.Errorf("wrapped: %w (locked: /some/absolute/path)", errLockContention)
	got := editFailureIdentity(err)
	if !errors.Is(got, errLockContention) {
		t.Fatalf("editFailureIdentity = %v, want errors.Is(..., errLockContention)", got)
	}
	if strings.Contains(got.Error(), "/some/absolute/path") {
		t.Fatalf("editFailureIdentity = %v, want no path", got)
	}
}

// The lock EditMarketplace takes runs the name migration, so a save failure
// there arrives already scrubbed and naming the store file that failed.
// Scrubbing it again would tell the client less than the identical failure
// reports through ListMarketplaces (#1854).
func TestEditMarketplaceMigrationSaveFailureNamesTheStoreFile(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")

	path := m.marketplacesFile()
	stubMarketplaceWritePathErrorFor(t, path)

	_, err := m.EditMarketplace(context.Background(), "a/b", "", nil)
	if err == nil {
		t.Fatal("expected the migration's save to fail the edit")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name %s", err, marketplacesFileName)
	}
}

// A path-free error joined with a path-bearing one is not itself path-free:
// the migration joins saveFailed's error with its rollback and marker
// failures, and passing that composite through would leak the siblings' paths.
func TestEditFailedScrubsACompositeHoldingAPathFreeCause(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	joined := errors.Join(
		&pathFreeError{fmt.Errorf("marketplace %q: saving %s failed; see the hub's log for detail", "a/b", marketplacesFileName)},
		fmt.Errorf("restoring marketplace clone %s: boom", m.marketplaceDir("beta")),
	)

	got := m.editFailed("a/b", joined)
	if strings.Contains(got.Error(), m.marketplaceDir("beta")) {
		t.Fatalf("editFailed = %v, want no absolute path in the client-facing error", got)
	}
}

// The decision must not depend on the store root's spelling: a root kept with
// a trailing "." still derives normalized paths, so a text comparison against
// the literal root would wave the composite through (#1854).
func TestEditFailedScrubsACompositeUnderANonCanonicalRoot(t *testing.T) {
	base := t.TempDir()
	m := NewManager(base + "/.")
	m.Stderr = io.Discard
	path := filepath.Join(base, "marketplaces", "beta")
	joined := errors.Join(
		&pathFreeError{fmt.Errorf("marketplace %q: saving %s failed; see the hub's log for detail", "a/b", marketplacesFileName)},
		fmt.Errorf("restoring marketplace clone %s: boom", path),
	)

	got := m.editFailed("a/b", joined)
	if strings.Contains(got.Error(), path) {
		t.Fatalf("editFailed = %v, want no absolute path in the client-facing error", got)
	}
}

// A source kind this build does not accept is the caller's invalid input, not
// a store failure: its message carries no path, so it must reach the caller
// naming the kind and keep its sentinel for the wire classification (#1854).
func TestEditMarketplaceUnsupportedSourceKindKeepsItsReason(t *testing.T) {
	skipWithoutGit(t)
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	ctx := context.Background()
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: "bogus", URL: "https://example.invalid/repo.git"})
	if err == nil {
		t.Fatal("expected the unknown source kind to fail the edit")
	}
	if !errors.Is(err, ErrMarketplaceSourceUnsupported) {
		t.Fatalf("err = %v, want errors.Is(err, ErrMarketplaceSourceUnsupported)", err)
	}
	if !strings.Contains(err.Error(), `unsupported marketplace source "bogus"`) {
		t.Fatalf("err = %v, want it to name the source kind", err)
	}
}

// A lock holder's migration reads its marker and its record before it can name
// a marketplace, so those failures reach the wire without ever passing
// migrationFailed. They must be scrubbed at the lock boundary too (#1854).
func TestLockHolderMigrationReadFailureNamesNoPath(t *testing.T) {
	for _, tc := range []struct{ name, file string }{
		{"rename marker", renameMarkerFileName},
		{"migration record", migrationRecordFileName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			m.Stderr = io.Discard
			plantLegacyMarketplace(t, m, "a/b", "widget")
			path, err := m.storePath(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			origRead := marketplaceReadFile
			t.Cleanup(func() { marketplaceReadFile = origRead })
			marketplaceReadFile = func(p string) ([]byte, error) {
				if p == path {
					return nil, &fs.PathError{Op: "read", Path: p, Err: errors.New("permission denied")}
				}
				return origRead(p)
			}

			_, err = m.ListMarketplaces(context.Background())
			marketplaceReadFile = origRead
			if err == nil {
				t.Fatal("expected the migration read to fail")
			}
			if strings.Contains(err.Error(), path) {
				t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
			}
		})
	}
}

// The wire error drops the rejected root's text, but the local diagnostics a
// doctor run uses still have to show which root was refused (#1854).
func TestStoreRootErrorNamesTheRejectedRoot(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Root = "relative/store"

	err := m.storeRootError()
	if !errors.Is(err, errStoreRootNotAbsolute) {
		t.Fatalf("storeRootError = %v, want errors.Is(..., errStoreRootNotAbsolute)", err)
	}
	if !strings.Contains(err.Error(), "relative/store") {
		t.Fatalf("storeRootError = %v, want it to name the rejected root", err)
	}
}

// A re-source fetches into a staging directory under the store before any
// rollback machinery exists, so its failure names that absolute path too. It
// must be scrubbed like every later step's (#1854).
func TestEditMarketplaceFetchFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})

	staging := m.marketplaceDir(stagingCloneName)
	orig := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = orig })
	marketplaceGitClone = func(_ context.Context, _, _, _, _ string) error {
		return &fs.PathError{Op: "clone", Path: staging, Err: errors.New("permission denied")}
	}

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the fetch to fail")
	}
	if strings.Contains(err.Error(), staging) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// The swap's first rename moves an existing install location aside. When that
// rename itself is refused, nothing has been displaced yet, so the store is
// unchanged - but the failure is still os.Rename's own, naming the destination
// directly (#1854).
func TestEditMarketplaceAsideMoveFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})

	dest := m.marketplaceDir("acme")
	aside := m.marketplaceDir(asideCloneName)
	stubMarketplaceRenamePathError(t, dest, func(from, to string) bool { return from == dest && to == aside })

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the aside move to fail")
	}
	if strings.Contains(err.Error(), dest) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// A clone rename can fail before any store write. Its filesystem error must
// stay out of the client-facing message while the published cache stays fixed.
func TestEditMarketplaceCloneRenameFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}

	clone := m.marketplaceDir(name)
	stubMarketplaceRenamePathError(t, clone, func(from, _ string) bool { return from == clone })

	_, err := m.EditMarketplace(ctx, name, "beta", nil)
	if err == nil {
		t.Fatal("expected the clone rename to fail")
	}
	if strings.Contains(err.Error(), clone) || strings.Contains(err.Error(), m.marketplaceDir("beta")) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), name) {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// A directory-source marketplace keeps no clone under the store's name, so a
// re-source to git installs the fresh clone without moving anything aside -
// the swap's install rename is the first primitive it runs and there is no
// rollback to carry. The rename's own *fs.PathError names the destination
// directly, so the failure must be scrubbed even though nothing was left
// changed (#1854).
func TestEditMarketplaceInstallFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	dir := makeDirectoryMarketplace(t, "acme", "widget")
	repo := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})

	dest := m.marketplaceDir("acme")
	stubMarketplaceRenamePathError(t, dest, func(_, to string) bool { return to == dest })

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repo})
	if err == nil {
		t.Fatal("expected the install to fail")
	}
	if strings.Contains(err.Error(), dest) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// A re-source's swap renames the old clone aside before it installs the new
// one, so restarting the install and restoring the old clone are both
// renames. When the restore fails too the store is left without an install
// location, and the rename failures' own *fs.PathError text names this
// machine's absolute plugin-store paths. The caller must get the marketplace
// name instead; the paths are the hub's log's, and
// errRenameRollbackIncomplete still marks the state (#1854).
func TestEditMarketplaceSwapRollbackFailureNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})

	dest := m.marketplaceDir("acme")
	aside := m.marketplaceDir(asideCloneName)
	orig := marketplaceRename
	t.Cleanup(func() { marketplaceRename = orig })
	marketplaceRename = func(from, to string) error {
		switch {
		case from == aside:
			// Restoring the old clone the swap set aside fails.
			return &fs.PathError{Op: "rename", Path: aside, Err: errors.New("permission denied")}
		case to == dest:
			// Installing the freshly-fetched clone fails after the aside move.
			return &fs.PathError{Op: "rename", Path: dest, Err: errors.New("permission denied")}
		}
		return orig(from, to)
	}

	_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
	marketplaceRename = orig
	if err == nil {
		t.Fatal("expected the re-source's swap to fail")
	}
	if !errors.Is(err, errRenameRollbackIncomplete) {
		t.Fatalf("err = %v, want errors.Is(err, errRenameRollbackIncomplete)", err)
	}
	if strings.Contains(err.Error(), dest) || strings.Contains(err.Error(), aside) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
}

// The two tests above both re-source under the same name, so neither reaches
// saveRename (only a rename, renaming=true, calls it). saveRename saves the
// registry first, so a plain rename's registry-save failure must name
// installed_plugins.json, not known_marketplaces.json - the file that
// actually failed.
func TestEditMarketplaceRenameRegistrySaveFailureNamesRegistryFile(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}

	regPath := m.registryPath()
	stubInstallSavePathError(t, regPath)

	_, err := m.EditMarketplace(ctx, "acme", "beta", nil)
	if err == nil {
		t.Fatal("expected the registry save to fail")
	}
	if strings.Contains(err.Error(), regPath) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), registryFileName) {
		t.Fatalf("err = %v, want it to name %s", err, registryFileName)
	}
	if strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name the file that actually failed (%s), not %s", err, registryFileName, marketplacesFileName)
	}
}

// When saveRename's marketplaces save fails and the registry restore that
// follows also fails, the store is left between the two names -
// errStoreBetweenNames marks that state. The scrubbed error saveFailed
// returns for this branch must still carry that identity so a caller can
// errors.Is against it.
func TestEditMarketplaceRenameBetweenNamesErrorSurvivesIdentity(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}

	path := m.marketplacesFile()
	stubMarketplaceWritePathErrorFor(t, path)
	// The stub below lets the rekeyed first registry save land so the restore
	// it fails is a real second write, not a no-op.
	stubRegistrySaveFailingSecondWrite(t)

	_, err := m.EditMarketplace(ctx, "acme", "beta", nil)
	if err == nil {
		t.Fatal("expected both the marketplaces save and the registry restore to fail")
	}
	if !errors.Is(err, errStoreBetweenNames) {
		t.Fatalf("err = %v, want errors.Is(err, errStoreBetweenNames)", err)
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name %s", err, marketplacesFileName)
	}
}

// EditMarketplace's fail closure preserves errStoreBetweenNames when the
// outer directory rollback succeeds (the test above); this covers the other
// branch, where the outer rollback (undoSwap here) ALSO fails and fail
// returns storeChangeRollbackFailed instead of the scrubbed cause directly -
// that helper has to re-attach the sentinel itself, or the identity the
// first branch preserves is lost the moment a second thing goes wrong.
func TestEditMarketplaceRenameBetweenNamesRollbackFailureSurvivesIdentity(t *testing.T) {
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatalf("Install: %v", err)
	}

	path := m.marketplacesFile()
	swappedIn := m.marketplaceDir("beta")
	stubMarketplaceWritePathErrorFor(t, path)
	stubMarketplaceRemovePathError(t, swappedIn)
	// The stub below lets the rekeyed first registry save land so the restore
	// it fails is a real second write, not a no-op.
	stubRegistrySaveFailingSecondWrite(t)

	_, err := m.EditMarketplace(ctx, "acme", "beta", &Source{Kind: SourceURL, URL: repoB})
	if err == nil {
		t.Fatal("expected the marketplaces save, the registry restore, and the swap rollback to all fail")
	}
	if !errors.Is(err, errStoreBetweenNames) {
		t.Fatalf("err = %v, want errors.Is(err, errStoreBetweenNames)", err)
	}
	if strings.Contains(err.Error(), path) || strings.Contains(err.Error(), swappedIn) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
}

// A ListMarketplaces call that finds a legacy-named marketplace reaches
// saveRename through the migration barrier (migrateMarketplaceName), not
// through EditMarketplace - and its error surfaces to an RPC caller just as
// directly. saveRename's own scrub has to cover this caller too, not only
// EditMarketplace's.
func TestMigrationTriggeredSaveFailureNamesNoPath(t *testing.T) {
	m, _ := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")

	path := m.marketplacesFile()
	stubMarketplaceWritePathErrorFor(t, path)

	_, err := m.ListMarketplaces(context.Background())
	if err == nil {
		t.Fatal("ListMarketplaces = nil, want the migration's failed save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name %s", err, marketplacesFileName)
	}
}

// Browse parses the registered marketplace's catalog through ParseCatalog,
// which builds "parsing <absolute path>: ..." - naming this machine's
// plugin-store path directly. That is the read-side counterpart of every
// write-path leak above (#1700), reached on the Browse RPC.
func TestBrowseCorruptCatalogNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	src := makeMarketplaceRepo(t, "acme")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: src})
	clone := m.marketplaceDir("acme")
	if err := os.WriteFile(filepath.Join(clone, ".claude-plugin", "marketplace.json"), []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := m.Browse(ctx, "acme")
	if err == nil {
		t.Fatal("Browse = nil, want the corrupt catalog reported")
	}
	if strings.Contains(err.Error(), clone) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Fatalf("err = %v, want the marketplace named", err)
	}
	if !strings.Contains(err.Error(), "marketplace.json") {
		t.Fatalf("err = %v, want it to name marketplace.json", err)
	}
}

// AddMarketplace parses the freshly-fetched clone before it registers it, so a
// corrupt catalog there names the staging directory under the store - the same
// read-side leak on the AddMarketplace RPC.
func TestAddMarketplaceCorruptCatalogNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	dir := filepath.Join(t.TempDir(), "corrupt-acme")
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGitRepo(t, dir, "README.md", "mkt")

	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	_, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: dir})
	if err == nil {
		t.Fatal("AddMarketplace = nil, want the corrupt catalog reported")
	}
	if strings.Contains(err.Error(), m.marketplaceDir(stagingCloneName)) || strings.Contains(err.Error(), m.marketplacesDir()) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "marketplace.json") {
		t.Fatalf("err = %v, want it to name marketplace.json", err)
	}
}

// catalogPlugin parses the marketplace's catalog on Install and Upgrade, so a
// corrupt catalog there is the same read-side leak on those RPCs.
func TestUpgradeCorruptCatalogNamesNoPath(t *testing.T) {
	skipWithoutGit(t)
	mktRepo, name := makeInstallableMarketplace(t)
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: mktRepo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	clone := m.marketplaceDir(name)
	if err := os.WriteFile(filepath.Join(clone, ".claude-plugin", "marketplace.json"), []byte("{ not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := m.Upgrade(ctx, "widget", name)
	if err == nil {
		t.Fatal("Upgrade = nil, want the corrupt catalog reported")
	}
	if strings.Contains(err.Error(), clone) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), "marketplace.json") {
		t.Fatalf("err = %v, want it to name marketplace.json", err)
	}
}

// migrationFailedErr hands a lock holder's failure to its caller scrubbed:
// a raw error naming store paths becomes path-free, while the sentinels a
// caller can still act on survive errors.Is.
func TestMigrationFailedErrScrubsPathsAndKeepsSentinels(t *testing.T) {
	t.Parallel()
	m, _ := newQuietManager(t)

	raw := fmt.Errorf("open %s: %w", filepath.Join(m.Root, "marker"), errStoreBetweenNames)
	scrubbed := m.migrationFailedErr(raw)
	if !errors.Is(scrubbed, errStoreBetweenNames) {
		t.Fatalf("scrubbed migration error lost the between-names sentinel: %v", scrubbed)
	}
	if !alreadyPathFree(scrubbed) {
		t.Fatal("scrubbed migration error is not marked path-free")
	}

	plain := m.migrationFailedErr(errors.New("open marker: no such file"))
	if !alreadyPathFree(plain) {
		t.Fatal("a migration failure without sentinels is not marked path-free")
	}
	if errors.Is(plain, errStoreBetweenNames) {
		t.Fatal("an unrelated migration failure claims the between-names sentinel")
	}
}

// AddMarketplace reads the registry before anything else, so a registry that
// cannot be parsed fails the add without touching the staging area.
func TestAddMarketplaceReportsAnUnreadableRegistry(t *testing.T) {
	t.Parallel()
	m, ctx := newQuietManager(t)
	if err := os.WriteFile(filepath.Join(m.Root, marketplacesFileName), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddMarketplace(ctx, "acme", Source{}); err == nil {
		t.Fatal("an add over an unreadable marketplace registry succeeded")
	}
}

// managerWithEditRepos builds a quiet store holding acme from a git marketplace
// and returns the source an edit replaces it with.
func managerWithEditRepos(t *testing.T) (*Manager, context.Context, string) {
	t.Helper()
	skipWithoutGit(t)
	repoA := makeMarketplaceRepoWithPlugin(t, "acme", "widget")
	repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repoA})
	return m, ctx, repoB
}

// managerWithInstalledAcme builds a quiet store with acme's widget installed.
func managerWithInstalledAcme(t *testing.T) (*Manager, context.Context, string) {
	t.Helper()
	skipWithoutGit(t)
	repo, name := makeInstallableMarketplace(t)
	m, ctx := newQuietManager(t)
	mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: repo})
	if _, err := m.Install(ctx, "widget", name); err != nil {
		t.Fatalf("Install: %v", err)
	}
	return m, ctx, name
}

// quietMarketRepoManager builds a quiet store and a git marketplace repo.
func quietMarketRepoManager(t *testing.T) (*Manager, context.Context, string) {
	t.Helper()
	skipWithoutGit(t)
	m, ctx := newQuietManager(t)
	return m, ctx, makeMarketplaceRepo(t, "market-a")
}

// legacyAcmeManager builds a quiet store holding a legacy-named marketplace.
func legacyAcmeManager(t *testing.T) (*Manager, context.Context) {
	t.Helper()
	m, ctx := newQuietManager(t)
	plantLegacyMarketplace(t, m, "a/b", "widget")
	return m, ctx
}

// noPathCase drives one operation whose error must stay path-free.
type noPathCase struct {
	name string
	// setup prepares the store and returns the failing call plus an optional
	// post-check on the returned error.
	setup func(t *testing.T) (m *Manager, run func() error, check func(t *testing.T, err error))
	// paths returns the absolute paths the error must not name.
	paths func(t *testing.T, m *Manager) []string
	// want and forbid are substrings the error must name and must not name.
	want, forbid []string
	// wantIs lists sentinels errors.Is must match.
	wantIs []error
}

// TestMarketplaceErrorsNameNoPath forces a store read, write, rename, or
// remove primitive to fail with a real *fs.PathError naming this machine's
// absolute plugin-store path, and asserts each caller's wire error names the
// file or marketplace instead and carries none of the path. Every entry also
// pins whichever sentinel or post-state the old longhand test checked.
func TestMarketplaceErrorsNameNoPath(t *testing.T) {
	cases := []noPathCase{
		{
			name: "ensure-fetched-save-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx := newQuietManager(t)
				if err := m.saveMarketplaces(Marketplaces{"market-a": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"}}}); err != nil {
					t.Fatal(err)
				}
				origClone := marketplaceGitClone
				t.Cleanup(func() { marketplaceGitClone = origClone })
				marketplaceGitClone = func(_ context.Context, _, dest, _, _ string) error { return os.MkdirAll(dest, 0o755) }
				stubMarketplaceWritePathError(t, m.marketplacesFile())
				return m, func() error {
					_, err := m.Browse(ctx, "market-a")
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
			want:  []string{"market-a"},
		},
		{
			name: "add-marketplace-save-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, src := quietMarketRepoManager(t)
				stubMarketplaceWritePathError(t, m.marketplacesFile())
				run := func() error {
					_, err := m.AddMarketplace(ctx, "market-a", Source{Kind: SourceURL, URL: src})
					return err
				}
				check := func(t *testing.T, _ error) {
					if _, statErr := os.Stat(m.marketplaceDir("market-a")); !os.IsNotExist(statErr) {
						t.Fatalf("clone survived a rolled-back Add: %v", statErr)
					}
				}
				return m, run, check
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
		},
		{
			name: "add-marketplace-rollback-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, src := quietMarketRepoManager(t)
				stubMarketplaceWriteError(t, errors.New("the store file could not be written"))
				stubMarketplaceRemovePathError(t, m.marketplaceDir("market-a"))
				run := func() error {
					_, err := m.AddMarketplace(ctx, "market-a", Source{Kind: SourceURL, URL: src})
					return err
				}
				return m, run, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("market-a")} },
			want:  []string{"market-a"},
		},
		{
			name: "remove-marketplace-save-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, src := quietMarketRepoManager(t)
				mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceURL, URL: src})
				stubMarketplaceWritePathError(t, m.marketplacesFile())
				run := func() error { return m.RemoveMarketplace(ctx, "market-a") }
				check := func(t *testing.T, _ error) {
					if _, statErr := os.Stat(m.marketplaceDir("market-a")); statErr != nil {
						t.Fatalf("the clone was removed after a failed save: %v", statErr)
					}
				}
				return m, run, check
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
		},
		{
			name: "remove-marketplace-clone-removal-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, src := quietMarketRepoManager(t)
				mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceURL, URL: src})
				stubMarketplaceRemovePathError(t, m.marketplaceDir("market-a"))
				run := func() error { return m.RemoveMarketplace(ctx, "market-a") }
				check := func(t *testing.T, _ error) {
					list, listErr := m.ListMarketplaces(ctx)
					if listErr != nil {
						t.Fatalf("ListMarketplaces: %v", listErr)
					}
					if _, ok := list["market-a"]; ok {
						t.Fatalf("marketplace still listed after its save-then-remove: %v", list)
					}
				}
				return m, run, check
			},
			paths:  func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("market-a")} },
			wantIs: []error{ErrMarketplaceUnregisteredCloneRemains},
		},
		{
			name: "refresh-marketplace-save-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx := newQuietManager(t)
				mustAddMarketplace(ctx, t, m, "market-a", Source{Kind: SourceDirectory, Path: makeMarketplaceRepoDirNoGit(t, "market-a")})
				stubMarketplaceWritePathError(t, m.marketplacesFile())
				return m, func() error { return m.RefreshMarketplace(ctx, "market-a") }, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
		},
		{
			name: "edit-save-failure-rollback-succeeds",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				stubMarketplaceWritePathError(t, m.marketplacesFile())
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
			want:  []string{"acme", marketplacesFileName},
		},
		{
			name: "edit-rollback-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				stubMarketplaceWriteError(t, errors.New("boom"))
				stubMarketplaceRemovePathError(t, m.marketplaceDir("acme"))
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("acme")} },
			want:  []string{"acme"},
		},
		{
			name: "edit-unreadable-marketplaces-file",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				if err := os.WriteFile(m.marketplacesFile(), []byte("{ not json"), 0o644); err != nil {
					t.Fatal(err)
				}
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
			want:  []string{marketplacesFileName},
		},
		{
			name: "edit-unreadable-registry-file",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				if err := os.WriteFile(m.registryPath(), []byte("{ not json"), 0o644); err != nil {
					t.Fatal(err)
				}
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.registryPath()} },
			want:  []string{registryFileName},
		},
		{
			name: "edit-migration-save-failure-names-store-file",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx := legacyAcmeManager(t)
				stubMarketplaceWritePathErrorFor(t, m.marketplacesFile())
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "a/b", "", nil)
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
			want:  []string{marketplacesFileName},
		},
		{
			name: "edit-fetch-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				staging := m.marketplaceDir(stagingCloneName)
				orig := marketplaceGitClone
				t.Cleanup(func() { marketplaceGitClone = orig })
				marketplaceGitClone = func(_ context.Context, _, _, _, _ string) error {
					return &fs.PathError{Op: "clone", Path: staging, Err: errors.New("permission denied")}
				}
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir(stagingCloneName)} },
			want:  []string{"acme"},
		},
		{
			name: "edit-aside-move-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				dest := m.marketplaceDir("acme")
				aside := m.marketplaceDir(asideCloneName)
				stubMarketplaceRenamePathError(t, dest, func(from, to string) bool { return from == dest && to == aside })
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("acme")} },
			want:  []string{"acme"},
		},
		{
			name: "edit-clone-rename-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, name := managerWithInstalledAcme(t)
				clone := m.marketplaceDir(name)
				stubMarketplaceRenamePathError(t, clone, func(from, _ string) bool { return from == clone })
				return m, func() error {
					_, err := m.EditMarketplace(ctx, name, "beta", nil)
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{m.marketplaceDir("acme"), m.marketplaceDir("beta")}
			},
			want: []string{"acme"},
		},
		{
			name: "edit-install-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				skipWithoutGit(t)
				dir := makeDirectoryMarketplace(t, "acme", "widget")
				repo := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
				m, ctx := newQuietManager(t)
				mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceDirectory, Path: dir})
				dest := m.marketplaceDir("acme")
				stubMarketplaceRenamePathError(t, dest, func(_, to string) bool { return to == dest })
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repo})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("acme")} },
			want:  []string{"acme"},
		},
		{
			name: "edit-swap-rollback-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, repoB := managerWithEditRepos(t)
				dest := m.marketplaceDir("acme")
				aside := m.marketplaceDir(asideCloneName)
				orig := marketplaceRename
				t.Cleanup(func() { marketplaceRename = orig })
				marketplaceRename = func(from, to string) error {
					switch {
					case from == aside:
						// Restoring the old clone the swap set aside fails.
						return &fs.PathError{Op: "rename", Path: aside, Err: errors.New("permission denied")}
					case to == dest:
						// Installing the freshly-fetched clone fails after the aside move.
						return &fs.PathError{Op: "rename", Path: dest, Err: errors.New("permission denied")}
					}
					return orig(from, to)
				}
				return m, func() error {
					_, err := m.EditMarketplace(ctx, "acme", "", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{m.marketplaceDir("acme"), m.marketplaceDir(asideCloneName)}
			},
			want:   []string{"acme"},
			wantIs: []error{errRenameRollbackIncomplete},
		},
		{
			name: "rename-registry-save-failure-names-registry-file",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, name := managerWithInstalledAcme(t)
				stubInstallSavePathError(t, m.registryPath())
				return m, func() error {
					_, err := m.EditMarketplace(ctx, name, "beta", nil)
					return err
				}, nil
			},
			paths:  func(_ *testing.T, m *Manager) []string { return []string{m.registryPath()} },
			want:   []string{registryFileName},
			forbid: []string{marketplacesFileName},
		},
		{
			name: "rename-between-names-error-survives-identity",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, name := managerWithInstalledAcme(t)
				stubMarketplaceWritePathErrorFor(t, m.marketplacesFile())
				// The stub below lets the rekeyed first registry save land so the restore
				// it fails is a real second write, not a no-op.
				stubRegistrySaveFailingSecondWrite(t)
				return m, func() error {
					_, err := m.EditMarketplace(ctx, name, "beta", nil)
					return err
				}, nil
			},
			paths:  func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
			want:   []string{marketplacesFileName},
			wantIs: []error{errStoreBetweenNames},
		},
		{
			name: "rename-between-names-rollback-failure-survives-identity",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, name := managerWithInstalledAcme(t)
				repoB := makeMarketplaceRepoWithPlugin(t, "acme", "gadget")
				stubMarketplaceWritePathErrorFor(t, m.marketplacesFile())
				stubMarketplaceRemovePathError(t, m.marketplaceDir("beta"))
				// The stub below lets the rekeyed first registry save land so the restore
				// it fails is a real second write, not a no-op.
				stubRegistrySaveFailingSecondWrite(t)
				return m, func() error {
					_, err := m.EditMarketplace(ctx, name, "beta", &Source{Kind: SourceURL, URL: repoB})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{m.marketplacesFile(), m.marketplaceDir("beta")}
			},
			wantIs: []error{errStoreBetweenNames},
		},
		{
			name: "migration-triggered-save-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx := legacyAcmeManager(t)
				stubMarketplaceWritePathErrorFor(t, m.marketplacesFile())
				return m, func() error {
					_, err := m.ListMarketplaces(ctx)
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplacesFile()} },
			want:  []string{marketplacesFileName},
		},
		{
			name: "browse-corrupt-catalog",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				skipWithoutGit(t)
				src := makeMarketplaceRepo(t, "acme")
				m, ctx := newQuietManager(t)
				mustAddMarketplace(ctx, t, m, "", Source{Kind: SourceURL, URL: src})
				clone := m.marketplaceDir("acme")
				if err := os.WriteFile(filepath.Join(clone, ".claude-plugin", "marketplace.json"), []byte("{ not json"), 0o644); err != nil {
					t.Fatal(err)
				}
				return m, func() error {
					_, err := m.Browse(ctx, "acme")
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("acme")} },
			want:  []string{"acme", "marketplace.json"},
		},
		{
			name: "add-corrupt-catalog",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				dir := filepath.Join(t.TempDir(), "corrupt-acme")
				if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte("{ not json"), 0o644); err != nil {
					t.Fatal(err)
				}
				makeGitRepo(t, dir, "README.md", "mkt")
				m := NewManager(t.TempDir())
				m.Stderr = io.Discard
				return m, func() error {
					_, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: dir})
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{m.marketplaceDir(stagingCloneName), m.marketplacesDir()}
			},
			want: []string{"marketplace.json"},
		},
		{
			name: "upgrade-corrupt-catalog",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx, name := managerWithInstalledAcme(t)
				clone := m.marketplaceDir(name)
				if err := os.WriteFile(filepath.Join(clone, ".claude-plugin", "marketplace.json"), []byte("{ not json"), 0o644); err != nil {
					t.Fatal(err)
				}
				return m, func() error {
					_, err := m.Upgrade(ctx, "widget", name)
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{m.marketplaceDir("acme")} },
			want:  []string{"marketplace.json"},
		},
	}
	// Lock holders and migrations read the marker and record before they can
	// name a marketplace, so those failures must be scrubbed at that boundary
	// too.
	for _, tc := range []struct{ name, file string }{
		{"lock-holder-migration-rename-marker-read-failure", renameMarkerFileName},
		{"lock-holder-migration-record-read-failure", migrationRecordFileName},
	} {
		tc := tc
		cases = append(cases, noPathCase{
			name: tc.name,
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx := legacyAcmeManager(t)
				path, err := m.storePath(tc.file)
				if err != nil {
					t.Fatal(err)
				}
				origRead := marketplaceReadFile
				t.Cleanup(func() { marketplaceReadFile = origRead })
				marketplaceReadFile = func(p string) ([]byte, error) {
					if p == path {
						return nil, &fs.PathError{Op: "read", Path: p, Err: errors.New("permission denied")}
					}
					return origRead(p)
				}
				return m, func() error {
					_, err := m.ListMarketplaces(ctx)
					return err
				}, nil
			},
			paths: func(t *testing.T, m *Manager) []string {
				path, err := m.storePath(tc.file)
				if err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
		})
	}
	// A fresh migration writes its marker and record first, then moves the
	// clone and cache and saves; each failure must stay path-free.
	cases = append(cases,
		noPathCase{
			name: "migration-recovery-move-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m := NewManager(t.TempDir())
				var stderr bytes.Buffer
				m.Stderr = &stderr
				plantLegacyMarketplace(t, m, "a/b", "widget")
				plantRenameMarker(t, m, "a/b", "a-b")
				oldDir, newDir := m.marketplaceDir("a/b"), m.marketplaceDir("a-b")
				orig := marketplaceRename
				t.Cleanup(func() { marketplaceRename = orig })
				marketplaceRename = func(from, to string) error {
					if from == oldDir && to == newDir {
						return &fs.PathError{Op: "rename", Path: oldDir, Err: errors.New("permission denied")}
					}
					return orig(from, to)
				}
				run := func() error {
					_, err := m.ListMarketplaces(context.Background())
					return err
				}
				check := func(t *testing.T, _ error) {
					mustExist(t, renameMarkerFile(m))
					if !strings.Contains(stderr.String(), oldDir) {
						t.Fatalf("recovery log = %q, want the raw failing path %q", stderr.String(), oldDir)
					}
				}
				return m, run, check
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{m.Root, m.marketplaceDir("a/b"), m.marketplaceDir("a-b")}
			},
			want: []string{`"a/b"`, `"a-b"`},
		},
		noPathCase{
			name: "migration-save-failure-own-rollback-fails",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, _ := legacyAcmeManager(t)
				oldDir, oldCache := m.marketplaceDir("a/b"), filepath.Join(m.cacheDir(), "a", "b")
				stubMarketplaceRenameError(t, errors.New("boom"), func(_, to string) bool {
					return to == oldDir || to == oldCache
				})
				stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))
				run := func() error {
					_, err := m.ListMarketplaces(context.Background())
					return err
				}
				check := func(t *testing.T, _ error) { mustExist(t, renameMarkerFile(m)) }
				return m, run, check
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{
					m.marketplaceDir("a/b"), m.marketplaceDir("a-b"),
					filepath.Join(m.cacheDir(), "a", "b"), filepath.Join(m.cacheDir(), "a-b"),
				}
			},
		},
		noPathCase{
			name: "migration-recovery-rollback-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, _ := legacyAcmeManager(t)
				plantRenameMarker(t, m, "a/b", "a-b")
				oldDir, oldCache := m.marketplaceDir("a/b"), filepath.Join(m.cacheDir(), "a", "b")
				stubMarketplaceRenameError(t, errors.New("boom"), func(_, to string) bool {
					return to == oldDir || to == oldCache
				})
				stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))
				run := func() error { return m.migrateStore(context.Background()) }
				check := func(t *testing.T, _ error) { mustExist(t, renameMarkerFile(m)) }
				return m, run, check
			},
			paths: func(_ *testing.T, m *Manager) []string {
				return []string{
					m.marketplaceDir("a/b"), m.marketplaceDir("a-b"),
					filepath.Join(m.cacheDir(), "a", "b"), filepath.Join(m.cacheDir(), "a-b"),
				}
			},
		},
		noPathCase{
			name: "migration-marker-write-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, _ := legacyAcmeManager(t)
				path := renameMarkerFile(m)
				stubMarketplaceWriteFailingFile(t, renameMarkerFileName, &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")})
				return m, func() error {
					_, err := m.ListMarketplaces(context.Background())
					return err
				}, nil
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{renameMarkerFile(m)} },
			want:  []string{renameMarkerFileName},
		},
		noPathCase{
			name: "migration-record-write-failure",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, _ := legacyAcmeManager(t)
				path, err := m.storePath(migrationRecordFileName)
				if err != nil {
					t.Fatal(err)
				}
				stubMarketplaceWriteFailingFile(t, migrationRecordFileName, &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")})
				return m, func() error {
					_, err := m.ListMarketplaces(context.Background())
					return err
				}, nil
			},
			paths: func(t *testing.T, m *Manager) []string {
				path, err := m.storePath(migrationRecordFileName)
				if err != nil {
					t.Fatal(err)
				}
				return []string{path}
			},
			want: []string{migrationRecordFileName},
		},
		noPathCase{
			name: "migration-merge-save-failure-keeps-marker",
			setup: func(t *testing.T) (*Manager, func() error, func(*testing.T, error)) {
				m, ctx := newQuietManager(t)
				plantInterruptedMerge(t, m, "a/b")
				stubMarketplaceWriteFailingFile(t, marketplacesFileName, errors.New("boom"))
				run := func() error {
					_, err := m.ListMarketplaces(ctx)
					return err
				}
				check := func(t *testing.T, _ error) { mustExist(t, renameMarkerFile(m)) }
				return m, run, check
			},
			paths: func(_ *testing.T, m *Manager) []string { return []string{renameMarkerFile(m)} },
			want:  []string{`"a/b"`, `"a-b"`},
		},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, run, check := tc.setup(t)
			err := run()
			if err == nil {
				t.Fatal("operation succeeded, want the failure reported")
			}
			for _, path := range tc.paths(t, m) {
				if strings.Contains(err.Error(), path) {
					t.Fatalf("err = %v, want no absolute path %q in the client-facing error", err, path)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want it to name %q", err, want)
				}
			}
			for _, forbid := range tc.forbid {
				if strings.Contains(err.Error(), forbid) {
					t.Fatalf("err = %v, want it not to name %q", err, forbid)
				}
			}
			for _, sentinel := range tc.wantIs {
				if !errors.Is(err, sentinel) {
					t.Fatalf("err = %v, want errors.Is(err, %v)", err, sentinel)
				}
			}
			if check != nil {
				check(t, err)
			}
		})
	}
}

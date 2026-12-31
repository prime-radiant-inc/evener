package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// OpenSessionScratch creates, or reopens, sessionID's scratch in rootID's tree,
// <base>/evener-<uid>/scratch/<rootID>/<sessionID>, using the temp dir when base
// is empty, and holds its lease until Retain or Cleanup. The path depends only
// on the base and the two IDs, so a resumed session or delegate reopens the
// directory it had, in an older tree (olderScratchTreePrefix) if that is the only
// one that holds it. A directory on the way that is a symlink or owned by another
// user is refused: the temp base is shared. A root tree goes when the hub
// archives or deletes its root; a permanently disposed delegate removes its own
// named scratch immediately; and the crashed-scratch sweep reclaims aged,
// unlocked, empty named scratch directories.
func OpenSessionScratch(base, rootID, sessionID string) (*SessionScratch, error) {
	if !safeScratchName(rootID) || !safeScratchName(sessionID) {
		return nil, fmt.Errorf("sandbox: unsafe session scratch identity %q/%q", rootID, sessionID)
	}
	cleanBase, err := resolveScratchBase(base)
	if err != nil {
		return nil, err
	}
	const openAttempts = 3
	for attempt := range openAttempts {
		dir := sessionScratchDirIn(cleanBase, rootID, sessionID)
		tree := filepath.Dir(dir)
		if !isOlderScratchTree(tree) {
			if _, err := ensureUserTempTree(cleanBase, scratchTreeName, 0o700); err != nil {
				return nil, err
			}
		}
		if err := ensureOwnedDir(tree, 0o700); err != nil {
			if errors.Is(err, os.ErrNotExist) && attempt < openAttempts-1 {
				continue
			}
			return nil, err
		}
		if err := ensureOwnedDir(dir, 0o700); err != nil {
			if errors.Is(err, os.ErrNotExist) && attempt < openAttempts-1 {
				continue
			}
			return nil, err
		}
		leasePath := filepath.Join(dir, sessionScratchLeaseName)
		lease, contended, err := acquireScratchLease(leasePath)
		if errors.Is(err, os.ErrNotExist) && attempt < openAttempts-1 {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox: acquire session scratch lease: %w", err)
		}
		if contended {
			return nil, fmt.Errorf("sandbox: session scratch %q is in use by another process", dir)
		}
		if !lease.StillNamedBy(leasePath) {
			_ = lease.Release()
			if attempt < openAttempts-1 {
				continue
			}
			return nil, fmt.Errorf("sandbox: session scratch %q was removed while opening", dir)
		}
		return &SessionScratch{Dir: dir, base: tree, lease: lease}, nil
	}
	return nil, fmt.Errorf("sandbox: session scratch %q/%q could not be opened", rootID, sessionID)
}

// sessionScratchDirIn returns the directory OpenSessionScratch opens in base: the
// one the session has in an older tree when it has no other there, else
// SessionScratchDirPath.
func sessionScratchDirIn(base, rootID, sessionID string) string {
	dir := SessionScratchDirPath(base, rootID, sessionID)
	if older := olderSessionScratchDirPath(base, rootID, sessionID); !SessionScratchDirOwned(dir) && SessionScratchDirOwned(older) {
		return older
	}
	return dir
}

// HeldSessionScratchDir returns the named scratch a session already has, or "":
// the first in SessionScratchTreeBases(extraBases...) that SessionScratchDirOwned
// accepts, and only when there is none, the first in an older tree.
func HeldSessionScratchDir(rootID, sessionID string, extraBases ...string) string {
	for _, base := range SessionScratchTreeBases(extraBases...) {
		if dir := SessionScratchDirPath(base, rootID, sessionID); SessionScratchDirOwned(dir) {
			return dir
		}
	}
	for _, base := range olderScratchBases(extraBases...) {
		if dir := olderSessionScratchDirPath(base, rootID, sessionID); SessionScratchDirOwned(dir) {
			return dir
		}
	}
	return ""
}

// SessionScratchDirPath composes the directory a session's named scratch
// occupies in rootID's tree under base — the path OpenSessionScratch gives a new
// one — without touching the filesystem, so another process can name
// the directory a session's meta describes. Empty when the base or either id
// cannot name one.
func SessionScratchDirPath(base, rootID, sessionID string) string {
	if strings.TrimSpace(base) == "" {
		return ""
	}
	if !safeScratchName(rootID) || !safeScratchName(sessionID) {
		return ""
	}
	return filepath.Join(UserTempDir(base), scratchTreeName, rootID, sessionID)
}

// SessionScratchBaseOf reports the temp base the named session scratch
// directory dir was allocated in — the base a hub serving the session's
// documents must search first — or "" for a disposable scratch, which belongs
// to no tree and no other process serves.
func SessionScratchBaseOf(dir string) string {
	tree := scratchTreeOf(dir)
	if tree == "" {
		return ""
	}
	return filepath.Dir(scratchTreeDirs(tree)[0])
}

// SessionScratchOwnerOf reports the session the named session scratch
// directory dir belongs to — the directory's own name, which the allocator
// derives from the session's ID — or "" for a disposable scratch, which no
// session's tree holds.
func SessionScratchOwnerOf(dir string) string {
	if scratchTreeOf(dir) == "" {
		return ""
	}
	return filepath.Base(dir)
}

// SessionScratchTreeRootOf reports the root session whose tree the named
// session scratch directory dir occupies, or "" for a disposable scratch,
// which belongs to no tree.
func SessionScratchTreeRootOf(dir string) string {
	tree := scratchTreeOf(dir)
	if tree == "" {
		return ""
	}
	if isOlderScratchTree(tree) {
		return strings.TrimPrefix(filepath.Base(tree), olderScratchTreePrefix)
	}
	return filepath.Base(tree)
}

// SessionScratchDirOwned reports whether dir, a named session scratch directory,
// is a real directory this process's user owns, together with every directory
// above it up to the temp base (scratchTreeDirs). Allocation (OpenSessionScratch) and removal
// (RemoveSessionScratchTree) touch only such directories — the temp base is
// shared — and a hub serving a session's documents from them must accept nothing
// looser.
func SessionScratchDirOwned(dir string) bool {
	tree := scratchTreeOf(dir)
	if tree == "" {
		return false
	}
	return ownedDirs(append(scratchTreeDirs(tree), dir)...)
}

// Named reports whether this scratch lives in a session's tree
// (OpenSessionScratch) rather than being a disposable one (NewSessionScratch).
// A named scratch survives End (so idle release and resume reopen it), though
// permanent delegate disposal, root archive, or aged-empty sweep can remove it;
// a disposable one is removed by End.
//
// The answer is fixed at allocation: s.Dir is set once by the allocator and
// never re-read from disk, and scratchTreeOf is purely lexical, so renaming the
// directory on disk cannot change it.
func (s *SessionScratch) Named() bool {
	return s != nil && scratchTreeOf(s.Dir) != ""
}

// scratchTreeDirs returns the directories from a root session's scratch tree up
// to the temp base, outermost first and the tree last, or nil when tree is not
// one.
func scratchTreeDirs(tree string) []string {
	scratch := filepath.Dir(tree)
	switch {
	case isUserTempTree(scratch, scratchTreeName):
		return []string{filepath.Dir(scratch), scratch, tree}
	case isOlderScratchTree(tree):
		return []string{tree}
	}
	return nil
}

// scratchTreeOf returns the root session's scratch tree that holds scratchDir,
// or "" for a disposable scratch, which belongs to no tree.
func scratchTreeOf(scratchDir string) string {
	tree := filepath.Dir(scratchDir)
	if scratchTreeDirs(tree) == nil {
		return ""
	}
	return tree
}

// End settles the scratch at its session's end: a named scratch is kept for the
// session's next resume with its lease released, and a disposable one is removed.
func (s *SessionScratch) End() error {
	if s.Named() {
		return s.Retain()
	}
	return s.Cleanup()
}

// sessionScratchTrees returns every candidate scratch tree path for rootID
// across current and older temp bases.
func sessionScratchTrees(rootID string, extraBases ...string) []string {
	var trees []string
	for _, base := range SessionScratchTreeBases(extraBases...) {
		trees = append(trees, filepath.Join(UserTempDir(base), scratchTreeName, rootID))
	}
	for _, base := range olderScratchBases(extraBases...) {
		trees = append(trees, filepath.Join(base, olderScratchTreePrefix+rootID))
	}
	return trees
}

// RemoveSessionScratchTree removes rootID's whole scratch tree — the root's and
// every child's scratch — from every temp base a session may have used, in the
// current layout and in older trees. An absent tree is not an error; one that is a
// symlink or owned by another user is left alone. extraBases are further bases to look in: the temp dir a session's
// daemon recorded, when it may differ from this process's.
func RemoveSessionScratchTree(rootID string, extraBases ...string) error {
	if !safeScratchName(rootID) {
		return fmt.Errorf("sandbox: unsafe session scratch identity %q", rootID)
	}
	var errs []error
	for _, tree := range sessionScratchTrees(rootID, extraBases...) {
		// An absent tree fails this too, and there is nothing to remove in it.
		if ownedDirs(scratchTreeDirs(tree)...) {
			errs = append(errs, removeReleasedSessionScratch(tree))
		}
	}
	return errors.Join(errs...)
}

// RemoveSessionScratch removes a single sessionID scratch directory inside
// rootID's scratch tree across every temp base a session may have used, in the
// current layout and in older trees, skipping it if its lease is still held.
// Symlinks, non-directories, absent entries, and dot-prefixed names are left
// alone. An emptied root tree is removed too.
func RemoveSessionScratch(rootID, sessionID string, extraBases ...string) error {
	if !safeScratchName(rootID) || !safeScratchName(sessionID) || strings.HasPrefix(sessionID, ".") {
		return fmt.Errorf("sandbox: unsafe session scratch identity %q/%q", rootID, sessionID)
	}
	var errs []error
	for _, tree := range sessionScratchTrees(rootID, extraBases...) {
		if !ownedDirs(scratchTreeDirs(tree)...) {
			continue
		}
		errs = append(errs,
			removeReleasedSessionScratchTombstone(tree, sessionScratchTombstonePrefix+sessionID),
			removeReleasedSessionScratchEntry(tree, sessionID),
		)
		removeEmptySessionScratchTree(tree)
	}
	return errors.Join(errs...)
}

// ScratchBase picks the temp base for the scratch of a session sandboxed by rp,
// nil for none: the first of SessionScratchTreeBases, requested ahead of the
// rest, in which neither the session's named scratch nor a disposable one would
// lie inside a root the sandbox can write (CheckSessionDir), and in which this
// user's directory can be made or already is one this user owns. The base of the
// scratch the session already has (HeldSessionScratchDir) is tried before the
// others, so a session that starts again finds its files. A base inside another
// session's directory is the last choice for named scratch, which would go with
// that session. recorded is the base its last run recorded, "" for none, and is
// only looked in for that scratch.
func (rp *ResolvedPolicy) ScratchBase(requested, recorded, rootID, sessionID string) (string, error) {
	failures := []error{errors.New("sandbox: no temp base can hold the session's scratch")}
	bases := SessionScratchTreeBases(requested)
	if rootID != "" {
		bases = lastingBasesFirst(bases)
	}
	if held := HeldSessionScratchDir(rootID, sessionID, requested, recorded); held != "" {
		bases = append([]string{SessionScratchBaseOf(held)}, bases...)
	}
	for _, base := range bases {
		err := errors.Join(
			rp.CheckSessionDir(sessionScratchDirIn(base, rootID, sessionID)),
			rp.CheckSessionDir(filepath.Join(UserTempDir(base), disposableTreeName, "new")),
		)
		// Making the user's directory never makes the base.
		if err == nil {
			base, err = resolveScratchBase(base)
		}
		if err == nil {
			err = ensureUserTempDir(base)
		}
		if err == nil {
			return base, nil
		}
		failures = append(failures, err)
	}
	// A malformed variable is why the world temp bases were not tried.
	_, malformed := worldTempBaseCandidates()
	return "", errors.Join(append(failures, malformed)...)
}

// lastingBasesFirst moves the bases another session removes (IsSessionScopedPath)
// behind the others.
func lastingBasesFirst(bases []string) []string {
	scoped := slices.DeleteFunc(slices.Clone(bases), func(b string) bool { return !IsSessionScopedPath(b) })
	return append(slices.DeleteFunc(bases, IsSessionScopedPath), scoped...)
}

type scratchTreeDirectory interface {
	ReadDir(int) ([]os.DirEntry, error)
	Close() error
}

var openScratchTreeDirectory = func(dir string) (scratchTreeDirectory, error) { return os.Open(dir) }

// SessionScratchTreeRootIDs lists the root sessions whose scratch trees exist
// in any base a session may have used, or in extraBases, each once. A cancelled
// or incomplete scan yields no unverified candidates from that pass.
func SessionScratchTreeRootIDs(ctx context.Context, extraBases ...string) []string {
	if ctx.Err() != nil {
		return nil
	}
	type listing struct{ dir, prefix string }
	var listings []listing
	for _, base := range SessionScratchTreeBases(extraBases...) {
		user := UserTempDir(base)
		if scratch := filepath.Join(user, scratchTreeName); ownedDirs(user, scratch) {
			listings = append(listings, listing{dir: scratch})
		}
	}
	for _, base := range olderScratchBases(extraBases...) {
		listings = append(listings, listing{dir: base, prefix: olderScratchTreePrefix})
	}
	var ids []string
	for _, l := range listings {
		if ctx.Err() != nil {
			return nil
		}
		dir, err := openScratchTreeDirectory(l.dir)
		if err != nil {
			continue
		}
		baseIDs, complete := readScratchTreeRootIDs(ctx, dir, l.prefix)
		if ctx.Err() != nil {
			return nil
		}
		if !complete {
			continue
		}
		for _, id := range baseIDs {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// readScratchTreeRootIDs returns only a complete scan of dir, whose trees are
// named by prefix and root ID. The directory is closed even when the context ends
// inside a batch or a read fails.
func readScratchTreeRootIDs(ctx context.Context, dir scratchTreeDirectory, prefix string) ([]string, bool) {
	defer func() { _ = dir.Close() }()
	var ids []string
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		entries, err := dir.ReadDir(32)
		if ctx.Err() != nil {
			return nil, false
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return nil, false
			}
			id, isTree := strings.CutPrefix(entry.Name(), prefix)
			if isTree && entry.IsDir() && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if errors.Is(err, io.EOF) {
			return ids, true
		}
		if err != nil {
			return nil, false
		}
	}
}

// sessionScratchTombstonePrefix marks a session scratch renamed out of its
// session's path for removal. Session IDs never start with a dot.
const sessionScratchTombstonePrefix = ".removing-"

// removeReleasedSessionScratch removes each session scratch in tree whose lease
// it can take, and then the tree if nothing is left. A session whose lease is
// held is still running, so its scratch and the tree stay for a later removal.
//
// Under the held lease the scratch is first renamed to a tombstone. A session
// reopening its scratch at that moment then creates a fresh directory at its
// path instead of locking a lease file this removal is about to delete. A
// tombstone left by a removal that crashed is removed on the next one.
func removeReleasedSessionScratch(tree string) error {
	entries, err := os.ReadDir(tree)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		dir := filepath.Join(tree, entry.Name())
		switch {
		case !entry.IsDir():
			errs = append(errs, os.Remove(dir))
			continue
		case strings.HasPrefix(entry.Name(), sessionScratchTombstonePrefix):
			errs = append(errs, removeReleasedSessionScratchTombstone(tree, entry.Name()))
			continue
		}
		errs = append(errs, removeReleasedSessionScratchEntry(tree, entry.Name()))
	}
	removeEmptySessionScratchTree(tree)
	return errors.Join(errs...)
}

// withReleasedScratchDir acquires dir's lease only if it is a real, user-owned
// directory, re-verifies identity and ownership under the held lease (plus any
// optional extra check), and runs action before releasing the lease. Contended
// or concurrently removed entries return (false, nil).
func withReleasedScratchDir(dir string, before os.FileInfo, check func(after os.FileInfo) bool, action func(lease scratchLease) error) (bool, error) {
	if before == nil {
		var err error
		before, err = os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
	}
	if !before.IsDir() || checkOwnedDir(dir) != nil {
		return false, nil //nolint:nilerr // leave foreign or non-directory entries untouched
	}
	lease, contended, err := acquireScratchLease(filepath.Join(dir, sessionScratchLeaseName))
	if contended || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = lease.Release() }()
	after, statErr := os.Lstat(dir)
	if statErr != nil || !after.IsDir() || !os.SameFile(before, after) || checkOwnedDir(dir) != nil {
		return false, nil //nolint:nilerr // directory vanished, changed identity, or changed owner; skip it
	}
	if check != nil && !check(after) {
		return false, nil
	}
	return true, action(lease)
}

// removeReleasedSessionScratchTombstone removes a leftover tombstone directory
// only if owned by this user and its lease is free, keeping the lease held
// through removeTree.
func removeReleasedSessionScratchTombstone(tree, name string) error {
	tombstone := filepath.Join(tree, name)
	_, err := withReleasedScratchDir(tombstone, nil, nil, func(scratchLease) error {
		return removeTree(tombstone)
	})
	return err
}

// renameAndRemoveUnderLease renames dir to its tombstone and removes the
// tombstone while the caller holds lease, ignoring concurrent removal (ENOENT).
func renameAndRemoveUnderLease(tree, name string) error {
	dir := filepath.Join(tree, name)
	tombstone := filepath.Join(tree, sessionScratchTombstonePrefix+name)
	if err := os.Rename(dir, tombstone); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return removeTree(tombstone)
}

// removeReleasedSessionScratchEntry removes one session scratch directory in
// tree if it is a real, user-owned directory and its lease is not held,
// re-verifying identity under the lease and keeping the lease held through
// tombstone removal.
func removeReleasedSessionScratchEntry(tree, name string) error {
	_, err := withReleasedScratchDir(filepath.Join(tree, name), nil, nil, func(scratchLease) error {
		return renameAndRemoveUnderLease(tree, name)
	})
	return err
}

// sweepEmptyNamedSessionScratch reclaims aged, unlocked, empty named scratch
// directories (containing nothing besides a regular lease file) and prunes
// emptied root trees in base's current scratch layout.
func sweepEmptyNamedSessionScratch(base string) error {
	scratchRoot, err := existingUserTempTree(base, scratchTreeName)
	if scratchRoot == "" {
		return err
	}
	return sweepEmptyNamedScratchParent(scratchRoot, "")
}

// sweepEmptyOlderNamedSessionScratch applies the same aged-empty sweep to the
// older <base>/evener-scratch-<root>/<session> layout.
func sweepEmptyOlderNamedSessionScratch(base string) error {
	return sweepEmptyNamedScratchParent(base, olderScratchTreePrefix)
}

// sweepEmptyNamedScratchParent sweeps every real, user-owned root tree under
// parent whose name starts with prefix (empty matches all trees).
func sweepEmptyNamedScratchParent(parent, prefix string) error {
	rootEntries, err := sessionScratchReadDir(parent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	cutoff := time.Now().Add(-crashedSessionScratchMaxAge)
	var errs []error
	for _, rootEntry := range rootEntries {
		if rootEntry.Type()&fs.ModeSymlink != 0 || !rootEntry.IsDir() {
			continue
		}
		if prefix != "" && !strings.HasPrefix(rootEntry.Name(), prefix) {
			continue
		}
		tree := filepath.Join(parent, rootEntry.Name())
		if !ownedDirs(scratchTreeDirs(tree)...) {
			continue
		}
		if err := sweepEmptyNamedScratchTree(tree, cutoff); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sweepEmptyNamedScratchTree reclaims aged, unlocked, empty named scratch
// directories and aged tombstones in one root tree, pruning the tree if empty.
// Fresh directories, live leases, and directories holding any file or
// non-regular lease are left untouched. Concurrent sweepers racing on the same
// entry treat os.ErrNotExist as already reclaimed.
func sweepEmptyNamedScratchTree(tree string, cutoff time.Time) error {
	entries, err := sessionScratchReadDir(tree)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var errs []error
	removed := false
	for _, entry := range entries {
		name := entry.Name()
		dir := filepath.Join(tree, name)
		before, err := os.Lstat(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if !before.IsDir() || !before.ModTime().Before(cutoff) || checkOwnedDir(dir) != nil {
			continue
		}
		if strings.HasPrefix(name, sessionScratchTombstonePrefix) {
			if err := removeReleasedSessionScratchTombstone(tree, name); err != nil {
				errs = append(errs, err)
			} else {
				removed = true
			}
			continue
		}
		if !isOlderScratchTree(tree) && hasOwnedOlderSessionScratch(filepath.Base(tree), name, SessionScratchBaseOf(dir)) {
			continue
		}
		if !isEmptySessionScratchDir(dir) {
			continue
		}
		hadLease := hasRegularScratchLease(dir)
		// Re-verify identity, ownership, age, and emptiness under the held
		// lease so a session that just resumed and wrote a file is never
		// evicted. When the dir had no lease file before locking, creating
		// one bumps dir's mtime, so rely on SameFile + emptiness instead.
		ran, err := withReleasedScratchDir(dir, before, func(after os.FileInfo) bool {
			return (!hadLease || after.ModTime().Before(cutoff)) && isEmptySessionScratchDir(dir)
		}, func(scratchLease) error {
			return renameAndRemoveUnderLease(tree, name)
		})
		if err != nil {
			errs = append(errs, err)
		} else if ran {
			removed = true
		}
	}
	// Prune only when this pass removed an entry or when the tree itself is
	// already empty and aged, so a newly created root tree survives while
	// OpenSessionScratch creates its first session subdirectory.
	if removed {
		removeEmptySessionScratchTree(tree)
	} else if len(entries) == 0 {
		if treeInfo, statErr := os.Lstat(tree); statErr == nil && treeInfo.IsDir() && treeInfo.ModTime().Before(cutoff) && checkOwnedDir(tree) == nil {
			removeEmptySessionScratchTree(tree)
		}
	}
	return errors.Join(errs...)
}

// hasOwnedOlderSessionScratch reports whether sessionID has an owned scratch
// directory in any older-layout base, matching HeldSessionScratchDir.
func hasOwnedOlderSessionScratch(rootID, sessionID, extraBase string) bool {
	for _, base := range olderScratchBases(extraBase) {
		if older := olderSessionScratchDirPath(base, rootID, sessionID); older != "" && SessionScratchDirOwned(older) {
			return true
		}
	}
	return false
}

// isEmptySessionScratchDir reports whether dir holds zero entries or only a
// regular session lease file, stopping after reading at most two entries.
func isEmptySessionScratchDir(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(2)
	if len(entries) == 0 {
		return errors.Is(err, io.EOF)
	}
	if len(entries) > 1 {
		return false
	}
	entry := entries[0]
	if entry.Name() != sessionScratchLeaseName || !entry.Type().IsRegular() {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	if err != nil {
		return false
	}
	next, nextErr := f.ReadDir(1)
	return len(next) == 0 && errors.Is(nextErr, io.EOF)
}

// removeEmptySessionScratchTree removes tree when no session scratch is left
// in it. A tree something was just created in stays.
func removeEmptySessionScratchTree(tree string) {
	if rest, err := os.ReadDir(tree); err == nil && len(rest) == 0 {
		_ = os.Remove(tree)
	}
}

// ProcessScratchTempDir is this process's temp dir as an absolute path, where
// its sessions' scratch trees live. os.TempDir returns a relative TMPDIR as
// given; it is resolved against the working directory, so another process
// (the hub) can find it. Empty when there is none to resolve.
func ProcessScratchTempDir() string {
	dir := sessionScratchTempDir()
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	return abs
}

// SessionScratchTreeBases are the temp bases scratch may live in: the recorded
// extra bases first — a hub serving session scratch must prefer the base the
// session's meta records over its own, or a retained old directory there would
// shadow the resumed session's current one — then this process's temp dir, then
// the world temp bases a sandboxed session falls back to (ScratchBase).
// Allocation, serving, removal and the sweep read this one list, so none of them
// misses a base another uses.
func SessionScratchTreeBases(extra ...string) []string {
	// A recorded extra base names another process's dir, so a relative one
	// has no meaning here and is skipped.
	var candidates []string
	for _, dir := range extra {
		if filepath.IsAbs(dir) {
			candidates = append(candidates, dir)
		}
	}
	if dir := ProcessScratchTempDir(); dir != "" {
		candidates = append(candidates, dir)
	}
	// A malformed variable adds no base here; NewSessionTmp and the startup
	// sweep report it.
	world, _ := worldTempBaseCandidates()
	for _, candidate := range world {
		if base, ok := validWorldTempBase(candidate); ok {
			candidates = append(candidates, base)
		}
	}
	var bases []string
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		bases = appendUnique(bases, resolvedPlace(dir))
	}
	return bases
}

// safeScratchName reports whether id can name one path component.
func safeScratchName(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	return !strings.ContainsAny(id, `/\`) && !strings.ContainsRune(id, 0)
}

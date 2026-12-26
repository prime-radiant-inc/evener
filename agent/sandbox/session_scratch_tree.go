package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// OpenSessionScratch creates, or reopens, sessionID's scratch in rootID's tree,
// <base>/evener-<uid>/scratch/<rootID>/<sessionID>, using the temp dir when base
// is empty, and holds its lease until Retain or Cleanup. The path depends only
// on the base and the two IDs, so a resumed session or delegate reopens the
// directory it had. A directory on the way that is a symlink or owned by another
// user is refused: the temp base is shared. A tree goes when the hub archives or
// deletes its root; the crashed-scratch sweep never touches one.
func OpenSessionScratch(base, rootID, sessionID string) (*SessionScratch, error) {
	if !safeScratchName(rootID) || !safeScratchName(sessionID) {
		return nil, fmt.Errorf("sandbox: unsafe session scratch identity %q/%q", rootID, sessionID)
	}
	cleanBase, err := resolveScratchBase(base)
	if err != nil {
		return nil, err
	}
	scratch, err := ensureUserTempTree(cleanBase, scratchTreeName, 0o700)
	if err != nil {
		return nil, err
	}
	tree := filepath.Join(scratch, rootID)
	if err := ensureOwnedDir(tree, 0o700); err != nil {
		return nil, err
	}
	dir := filepath.Join(tree, sessionID)
	if err := ensureOwnedDir(dir, 0o700); err != nil {
		return nil, err
	}
	lease, contended, err := acquireScratchLease(filepath.Join(dir, sessionScratchLeaseName))
	if err != nil {
		return nil, fmt.Errorf("sandbox: acquire session scratch lease: %w", err)
	}
	if contended {
		return nil, fmt.Errorf("sandbox: session scratch %q is in use by another process", dir)
	}
	return &SessionScratch{Dir: dir, base: tree, lease: lease}, nil
}

// SessionScratchDirPath composes the directory a session's named scratch
// occupies in rootID's tree under base — the same path OpenSessionScratch
// allocates — without touching the filesystem, so another process can name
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
	return filepath.Dir(filepath.Dir(filepath.Dir(tree)))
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
	return filepath.Base(tree)
}

// SessionScratchDirOwned reports whether dir — a named session scratch
// directory composed as <base>/evener-<uid>/scratch/<root>/<session> — is a real
// directory this process's user owns, together with every directory above it up
// to the per-user one. Allocation (OpenSessionScratch) and removal
// (RemoveSessionScratchTree) touch only such directories — the temp base is
// shared — and a hub serving a session's documents from them must accept nothing
// looser.
func SessionScratchDirOwned(dir string) bool {
	tree := scratchTreeOf(dir)
	if tree == "" {
		return false
	}
	scratch := filepath.Dir(tree)
	return ownedDirs(filepath.Dir(scratch), scratch, tree, dir)
}

// Named reports whether this scratch lives in a session's tree
// (OpenSessionScratch) rather than being a disposable one (NewSessionScratch).
// A named scratch outlives its session's end; a disposable one does not.
//
// The answer is fixed at allocation: s.Dir is set once by the allocator and
// never re-read from disk, and scratchTreeOf is purely lexical, so renaming the
// directory on disk cannot change it.
func (s *SessionScratch) Named() bool {
	return s != nil && scratchTreeOf(s.Dir) != ""
}

// isSessionScratchTree reports whether dir is a root session's scratch tree.
func isSessionScratchTree(dir string) bool {
	return isUserTempTree(filepath.Dir(dir), scratchTreeName)
}

// scratchTreeOf returns the root session's scratch tree that holds scratchDir,
// or "" for a disposable scratch, which belongs to no tree.
func scratchTreeOf(scratchDir string) string {
	tree := filepath.Dir(scratchDir)
	if !isSessionScratchTree(tree) {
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

// RemoveSessionScratchTree removes rootID's whole scratch tree — the root's and
// every child's scratch — from every temp base a session may have used. An
// absent tree is not an error; one that is a symlink or owned by another user is
// left alone. extraBases are further bases to look in: the temp dir a session's
// daemon recorded, when it may differ from this process's.
func RemoveSessionScratchTree(rootID string, extraBases ...string) error {
	if !safeScratchName(rootID) {
		return fmt.Errorf("sandbox: unsafe session scratch identity %q", rootID)
	}
	var errs []error
	for _, base := range SessionScratchTreeBases(extraBases...) {
		user := UserTempDir(base)
		scratch := filepath.Join(user, scratchTreeName)
		tree := filepath.Join(scratch, rootID)
		// An absent tree fails this too, and there is nothing to remove in it.
		if !ownedDirs(user, scratch, tree) {
			continue
		}
		errs = append(errs, removeReleasedSessionScratch(tree))
	}
	return errors.Join(errs...)
}

// ScratchBase picks the temp base for the scratch of a session sandboxed by rp,
// nil for none: the first of SessionScratchTreeBases, requested ahead of the
// rest, in which neither the session's named scratch nor a disposable one would
// lie inside a root the sandbox can write (CheckSessionDir), and in which this
// user's directory can be made or already is one this user owns. A base that
// already holds the session's named scratch is tried before the others, so a
// session that starts again finds its files.
func (rp *ResolvedPolicy) ScratchBase(requested, rootID, sessionID string) (string, error) {
	failures := []error{errors.New("sandbox: no temp base can hold the session's scratch")}
	bases := SessionScratchTreeBases(requested)
	if held := slices.IndexFunc(bases, func(base string) bool {
		return SessionScratchDirOwned(SessionScratchDirPath(base, rootID, sessionID))
	}); held > 0 {
		bases = SessionScratchTreeBases(bases[held], requested)
	}
	for _, base := range bases {
		err := errors.Join(
			rp.CheckSessionDir(SessionScratchDirPath(base, rootID, sessionID)),
			rp.CheckSessionDir(filepath.Join(UserTempDir(base), disposableTreeName, "new")),
		)
		// Making the user's directory never makes the base.
		if err == nil {
			base, err = resolveScratchBase(base)
		}
		if err == nil {
			err = ensureOwnedDir(UserTempDir(base), userTempDirMode)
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
	var ids []string
	for _, base := range SessionScratchTreeBases(extraBases...) {
		if ctx.Err() != nil {
			return nil
		}
		user := UserTempDir(base)
		scratch := filepath.Join(user, scratchTreeName)
		if !ownedDirs(user, scratch) {
			continue
		}
		dir, err := openScratchTreeDirectory(scratch)
		if err != nil {
			continue
		}
		baseIDs, complete := readScratchTreeRootIDs(ctx, dir)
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

// readScratchTreeRootIDs returns only a complete base scan. The directory is
// closed even when the context ends inside a batch or a read fails.
func readScratchTreeRootIDs(ctx context.Context, dir scratchTreeDirectory) ([]string, bool) {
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
			if id := entry.Name(); entry.IsDir() && !slices.Contains(ids, id) {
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
			errs = append(errs, removeTree(dir))
			continue
		}
		lease, contended, err := acquireScratchLease(filepath.Join(dir, sessionScratchLeaseName))
		if contended {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		tombstone := filepath.Join(tree, sessionScratchTombstonePrefix+entry.Name())
		renameErr := os.Rename(dir, tombstone)
		_ = lease.Release()
		if renameErr != nil {
			errs = append(errs, renameErr)
			continue
		}
		errs = append(errs, removeTree(tombstone))
	}
	removeEmptySessionScratchTree(tree)
	return errors.Join(errs...)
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

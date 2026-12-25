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

	"primeradiant.com/evener/execsupport/fsatomic"
)

// sessionScratchTreePrefix names a root session's scratch tree in a scratch
// base: <base>/evener-scratch-<rootSessionID>/<sessionID>/ holds the root's and
// each child's scratch side by side. The crashed-scratch sweep matches only
// sessionScratchPrefix, so it never touches a tree: a tree goes when the hub
// archives or deletes its root.
const sessionScratchTreePrefix = "evener-scratch-"

// The cache directories the sandbox's env floor points into a session's
// scratch under the session-private cache strategy, plus the two lint build
// cache directory names scripts/lib/lint-gocache.sh can select inside the
// scratch: the sibling of gocache and the fallback used when that sibling is
// not writable.
const (
	goCacheDirName     = "gocache"
	goCacheLintDirName = "gocache-lint"
	lintGoCacheDirName = "lint-gocache"
	goModCacheDirName  = "gomodcache"
	goPathDirName      = "gopath"
	npmCacheDirName    = "npm"
	cargoHomeDirName   = "cargo"
)

// SessionCacheDirNames are those cache directories. They are regenerable, so a
// session end prunes them while the rest of the scratch stays.
var SessionCacheDirNames = []string{goCacheDirName, goCacheLintDirName, lintGoCacheDirName, goModCacheDirName, goPathDirName, npmCacheDirName, cargoHomeDirName}

// OpenSessionScratch creates, or reopens, sessionID's scratch in rootID's tree
// in the first usable scratch base, and holds its lease until Retain or
// Cleanup. The path depends only on the two IDs, so a resumed session or
// delegate reopens the directory it had. A tree or scratch that is a symlink or
// owned by another user is refused: scratch bases are shared temp dirs.
func OpenSessionScratch(base, workspaceRoot, rootID, sessionID string) (*SessionScratch, error) {
	if !safeScratchName(rootID) || !safeScratchName(sessionID) {
		return nil, fmt.Errorf("sandbox: unsafe session scratch identity %q/%q", rootID, sessionID)
	}
	canonicalWorkspace, err := canonicalScratchRoot(workspaceRoot)
	if err != nil {
		return nil, err
	}
	cleanBase, err := sessionScratchBase(base, canonicalWorkspace)
	if err != nil {
		return nil, err
	}
	tree := filepath.Join(cleanBase, sessionScratchTreePrefix+rootID)
	if err := ensureOwnedScratchDir(tree); err != nil {
		return nil, err
	}
	dir := filepath.Join(tree, sessionID)
	if err := ensureOwnedScratchDir(dir); err != nil {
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
	return filepath.Join(filepath.Clean(base), sessionScratchTreePrefix+rootID, sessionID)
}

// SessionScratchBaseOf reports the scratch base the named session scratch
// directory dir was allocated in — the base a hub serving the session's
// documents must search first — or "" for a disposable scratch, which belongs
// to no tree and no other process serves.
func SessionScratchBaseOf(dir string) string {
	tree := scratchTreeOf(dir)
	if tree == "" {
		return ""
	}
	return filepath.Dir(tree)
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
	return strings.TrimPrefix(filepath.Base(tree), sessionScratchTreePrefix)
}

// SessionScratchDirOwned reports whether dir — a named session scratch
// directory composed as <base>/evener-scratch-<root>/<session> — is a real
// directory this process's user owns, together with the tree it occupies.
// Allocation (OpenSessionScratch) and removal (RemoveSessionScratchTree) touch
// only such directories — a scratch base is a shared temp dir where another
// local user can plant the same names once the real tree is gone — and a hub
// serving a session's documents from them must accept nothing looser.
func SessionScratchDirOwned(dir string) bool {
	tree := scratchTreeOf(dir)
	if tree == "" {
		return false
	}
	for _, entry := range []string{tree, dir} {
		info, err := os.Lstat(entry)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !scratchInfoOwnedByProcess(info) {
			return false
		}
	}
	return true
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

// isSessionScratchTree reports whether dir is named as a root session's scratch
// tree.
func isSessionScratchTree(dir string) bool {
	return strings.HasPrefix(filepath.Base(dir), sessionScratchTreePrefix)
}

// scratchTreeOf returns the root session's scratch tree that holds scratchDir
// (<base>/evener-scratch-<root>/<session>), or "" for a disposable scratch that
// belongs to no tree. A disposable scratch is recognized by the name its
// allocator gives it, so one created under a temp base that merely carries the
// tree prefix still belongs to no tree.
func scratchTreeOf(scratchDir string) string {
	if strings.HasPrefix(filepath.Base(scratchDir), sessionScratchPrefix) {
		return ""
	}
	tree := filepath.Dir(scratchDir)
	if !isSessionScratchTree(tree) {
		return ""
	}
	return tree
}

// PruneCaches removes the regenerable cache directories (SessionCacheDirNames)
// from the scratch and keeps everything else.
func (s *SessionScratch) PruneCaches() error {
	if s == nil || s.Dir == "" {
		return nil
	}
	var errs []error
	for _, name := range SessionCacheDirNames {
		errs = append(errs, removeTree(filepath.Join(s.Dir, name)))
	}
	return errors.Join(errs...)
}

// End settles the scratch at its session's end: a named scratch is kept for the
// session's next resume with its caches pruned and its lease released, and a
// disposable one is removed.
func (s *SessionScratch) End() error {
	if s.Named() {
		return errors.Join(s.PruneCaches(), s.Retain())
	}
	return s.Cleanup()
}

// RemoveSessionScratchTree removes rootID's whole scratch tree — the root's and
// every child's scratch — from every scratch base a session may have used. An
// absent tree is not an error; one that is a symlink or owned by another user is
// left alone. extraBases are further bases to look in: the temp dir a session's
// daemon recorded, when it may differ from this process's.
func RemoveSessionScratchTree(rootID string, extraBases ...string) error {
	if !safeScratchName(rootID) {
		return fmt.Errorf("sandbox: unsafe session scratch identity %q", rootID)
	}
	var errs []error
	for _, base := range SessionScratchTreeBases(extraBases...) {
		tree := filepath.Join(base, sessionScratchTreePrefix+rootID)
		info, err := os.Lstat(tree)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if owned, ownerErr := scratchEntryOwnedByProcess(tree); ownerErr != nil || !owned {
			continue
		}
		errs = append(errs, removeReleasedSessionScratch(tree))
	}
	return errors.Join(errs...)
}

type scratchTreeDirectory interface {
	ReadDir(int) ([]os.DirEntry, error)
	Close() error
}

var openScratchTreeDirectory = func(base string) (scratchTreeDirectory, error) { return os.Open(base) }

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
		dir, err := openScratchTreeDirectory(base)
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
			id, ok := strings.CutPrefix(entry.Name(), sessionScratchTreePrefix)
			if ok && entry.IsDir() && !slices.Contains(ids, id) {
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

// SessionScratchTreeBases are the bases a tree may live in: the recorded
// extra bases first — allocation prefers the base a session's daemon asked
// for, and a hub serving session scratch must prefer the base the session's
// meta records over its own defaults, or a retained old directory in a
// default base would shadow the resumed session's current one — then the temp
// dir and the user cache dir, the two OpenSessionScratch chooses between. A
// hub serving session scratch reads the same list, so the directory it
// serves from and the trees the removal path reclaims stay one answer.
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
	if dir, err := sessionScratchUserCacheDir(); err == nil {
		candidates = append(candidates, dir)
	}
	var bases []string
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		if !slices.Contains(bases, dir) {
			bases = append(bases, dir)
		}
	}
	return bases
}

// ensureOwnedScratchDir creates dir 0700 with its name on the disk, or accepts
// an existing real directory this process owns.
func ensureOwnedScratchDir(dir string) error {
	if err := fsatomic.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sandbox: create session scratch %q: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("sandbox: session scratch %q: %w", dir, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("sandbox: session scratch %q is not a directory", dir)
	}
	if owned, err := scratchEntryOwnedByProcess(dir); err != nil || !owned {
		return fmt.Errorf("sandbox: session scratch %q is not owned by this user", dir)
	}
	return nil
}

// safeScratchName reports whether id can name one path component. An id
// carrying the disposable-scratch prefix is refused too, so a named session's
// scratch can never be taken for a disposable one (see scratchTreeOf).
func safeScratchName(id string) bool {
	if id == "" || id == "." || id == ".." || strings.HasPrefix(id, sessionScratchPrefix) {
		return false
	}
	return !strings.ContainsAny(id, `/\`) && !strings.ContainsRune(id, 0)
}

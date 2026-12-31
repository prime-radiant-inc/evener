package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	sessionScratchTempDir = os.TempDir
	sessionScratchReadDir = os.ReadDir
	// sessionScratchRemoveTree removes a session directory's tree. A test swaps it
	// to model one this process cannot remove.
	sessionScratchRemoveTree = removeTree
)

// sessionScratchLeaseName is held for the lifetime of a live scratch owner.
const sessionScratchLeaseName = ".evener-session.lock"

// legacySessionScratchPrefix names disposable scratch directories left directly
// in a temp base by versions prior to the per-user layout.
const legacySessionScratchPrefix = "evener-sandbox-"

// IsSessionScopedPath reports whether path lies inside a directory Evener
// reclaims for a session: one of the trees of a per-user directory, an older
// scratch tree, or a directory an older evener names evener-sandbox-* and removes
// itself. A long-lived process must not keep such a path as its temp dir: it can be
// removed while the process still runs.
func IsSessionScopedPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if isUserTempTree(dir, scratchTreeName) || isUserTempTree(dir, disposableTreeName) || isUserTempTree(dir, tmpTreeName) {
			return true
		}
		if strings.HasPrefix(filepath.Base(dir), legacySessionScratchPrefix) || isOlderScratchTree(dir) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
	}
}

var crashedSessionScratchMaxAge = 24 * time.Hour

type scratchLease interface {
	Release() error
	StillNamedBy(path string) bool
}

// SessionScratch is one live session's private scratch directory.
type SessionScratch struct {
	Dir   string
	base  string
	lease scratchLease
}

// NewSessionScratch creates a disposable private directory in base, or in the
// temp dir when base is empty, and holds a process-released lease until Retain
// or Cleanup. The base must already exist.
func NewSessionScratch(base string) (*SessionScratch, error) {
	cleanBase, err := resolveScratchBase(base)
	if err != nil {
		return nil, err
	}
	disposable, err := ensureUserTempTree(cleanBase, disposableTreeName, 0o700)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(disposable, "*")
	if err != nil {
		return nil, fmt.Errorf("sandbox: create session scratch: %w", err)
	}
	dispose := func(cause error) (*SessionScratch, error) {
		_ = removeTree(dir)
		return nil, cause
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return dispose(fmt.Errorf("sandbox: secure session scratch: %w", err))
	}
	lease, contended, err := acquireScratchLease(filepath.Join(dir, sessionScratchLeaseName))
	if err != nil {
		return dispose(fmt.Errorf("sandbox: acquire session scratch lease: %w", err))
	}
	if contended {
		return dispose(errors.New("sandbox: new session scratch lease is already held"))
	}
	return &SessionScratch{Dir: dir, base: disposable, lease: lease}, nil
}

// Retain releases the live-session lease without removing the directory, for a
// directory that may still be in use: a live ownership move, or a detached
// command's TMPDIR. The crashed-scratch sweep reclaims it once it is old.
func (s *SessionScratch) Retain() error {
	if s == nil || s.lease == nil {
		return nil
	}
	err := s.lease.Release()
	s.lease = nil
	return err
}

// HasLease reports whether this scratch still owns its live lease. A scratch
// whose lease was released by Retain keeps its directory; one released by
// Cleanup is gone.
func (s *SessionScratch) HasLease() bool {
	return s != nil && s.lease != nil
}

// resolveScratchBase returns the canonical form of the temp base scratch is
// allocated in: requested, or the temp dir when the caller asked for none.
func resolveScratchBase(requested string) (string, error) {
	if strings.TrimSpace(requested) == "" {
		requested = ProcessScratchTempDir()
	}
	if requested == "" {
		return "", errors.New("sandbox: no temp dir for session scratch")
	}
	absolute, err := filepath.Abs(requested)
	if err != nil {
		return "", fmt.Errorf("sandbox: resolve session scratch base: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("sandbox: resolve session scratch base: %w", err)
	}
	return canonical, nil
}

// Cleanup releases the liveness lease and removes only the exact child recorded
// by the allocator, and only through real directories this user owns.
func (s *SessionScratch) Cleanup() error {
	if s == nil || s.Dir == "" {
		return nil
	}
	dir := filepath.Clean(s.Dir)
	base := filepath.Clean(s.base)
	above := scratchTreeDirs(base)
	if isUserTempTree(base, disposableTreeName) {
		above = []string{filepath.Dir(base), base}
	}
	if s.base == "" || filepath.Dir(dir) != base || above == nil {
		return fmt.Errorf("sandbox: refuse cleanup outside session scratch namespace: %q", s.Dir)
	}
	releaseErr := s.Retain()
	if _, err := removableDir(append(above, dir)...); err != nil {
		return errors.Join(releaseErr, err)
	}
	removeErr := removeTree(dir)
	if s.Named() {
		removeEmptySessionScratchTree(base)
	}
	return errors.Join(releaseErr, removeErr)
}

// SweepCrashedSessionScratch reclaims what sessions left behind: the disposable
// scratch, in every base scratch can live in, that a crashed session never
// removed or a live ownership move released; aged, unlocked, empty named
// scratch directories and their emptied root trees; the session temp directories
// in the world temp bases whose lock is free; and legacy evener-sandbox-<digits>
// directories (with an allocator lease) left directly in those bases or the
// user cache directory by earlier versions. It reports only the failures an
// operator can act on — an unreadable directory, a per-user directory it
// refuses, a directory it owned but could not remove — so it is best called
// once at process start, off the startup path.
func SweepCrashedSessionScratch() error {
	var failures []error
	var legacyBases []string
	for _, base := range SessionScratchTreeBases() {
		failures = append(failures, sweepDisposableSessionScratch(base), sweepEmptyNamedSessionScratch(base))
	}
	for _, base := range olderScratchBases() {
		failures = append(failures, sweepEmptyOlderNamedSessionScratch(base))
		legacyBases = appendUnique(legacyBases, base)
	}
	// Elsewhere the world temp bases are meaningless names, and walking them
	// would scan directories Evener never allocated in.
	if SessionTmpSupported {
		candidates, err := worldTempBaseCandidates()
		failures = append(failures, err)
		for _, candidate := range candidates {
			if base, ok := validWorldTempBase(candidate); ok {
				failures = append(failures, sweepSessionTmp(base))
				legacyBases = appendUnique(legacyBases, base)
			}
		}
	}
	for _, base := range legacyBases {
		if err := sweepCrashedSessionScratch(base, true); !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// sweepDisposableSessionScratch sweeps this user's disposable scratch in base.
func sweepDisposableSessionScratch(base string) error {
	disposable, err := existingUserTempTree(base, disposableTreeName)
	if disposable == "" {
		return err
	}
	return sweepCrashedSessionScratch(disposable, false)
}

// existingUserTempTree returns this user's named tree in base, or "" when there
// is none, with an error when a directory on the way is one this user must not
// reclaim through.
func existingUserTempTree(base, tree string) (string, error) {
	user := UserTempDir(base)
	dir := filepath.Join(user, tree)
	if present, err := removableDir(user, dir); err != nil || !present {
		return "", err
	}
	return dir, nil
}

// sweepSessionTmp removes this user's session temp directories in base that are
// old and whose lock is free, each with its lock, and old locks left without a
// directory.
func sweepSessionTmp(base string) error {
	tree, err := existingUserTempTree(base, tmpTreeName)
	if tree == "" {
		return err
	}
	entries, err := sessionScratchReadDir(tree)
	if err != nil {
		return fmt.Errorf("sandbox: read session temp tree %q: %w", tree, err)
	}
	cutoff := time.Now().Add(-crashedSessionScratchMaxAge)
	var failures []error
	for _, entry := range entries {
		path := filepath.Join(tree, entry.Name())
		dir, lock := path, path+sessionTmpLockSuffix
		if !entry.IsDir() {
			name, isLock := strings.CutSuffix(path, sessionTmpLockSuffix)
			if !isLock {
				continue
			}
			dir, lock = name, path
			if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
				continue // the directory's own entry decides
			}
		}
		if info, err := entry.Info(); err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		lease, contended, err := acquireSessionTmpLock(lock)
		if err != nil || contended {
			continue
		}
		// Look again under the lock: the name may have been freed and taken anew
		// since the directory listing.
		info, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			err = os.Remove(lock)
		case err == nil && info.IsDir() && info.ModTime().Before(cutoff):
			if err = sessionScratchRemoveTree(dir); err == nil {
				err = os.Remove(lock)
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("sandbox: remove session temp directory %q: %w", dir, err))
		}
		_ = lease.Release()
	}
	return errors.Join(failures...)
}

// crashedSessionScratchTombstoneSuffix marks the dot-prefixed tombstone a
// sweeper renames a candidate to before removing it.
const crashedSessionScratchTombstoneSuffix = ".reclaiming"

// crashedSessionScratchTombstone names the tombstone dir is renamed to
// before its removal. The dot prefix hides it from the sweep's candidate
// filter — enumerated by nobody, removed exactly once — and reclaims it
// under the same ownership, age, and lease gates.
func crashedSessionScratchTombstone(dir string) string {
	return filepath.Join(filepath.Dir(dir), "."+filepath.Base(dir)+crashedSessionScratchTombstoneSuffix)
}

// isCrashedSessionScratchTombstone reports whether an entry is the
// tombstone a sweeper renames a candidate to before removing it, so a sweep
// that crashed between the rename and the removal can be cleaned up by a
// later one.
func isCrashedSessionScratchTombstone(name string) bool {
	return strings.HasPrefix(name, ".") && strings.HasSuffix(name, crashedSessionScratchTombstoneSuffix)
}

// isLegacySessionScratchName reports whether name matches the numeric
// evener-sandbox-<digits> shape minted by pre-per-user-layout os.MkdirTemp.
func isLegacySessionScratchName(name string) bool {
	suffix, ok := strings.CutPrefix(name, legacySessionScratchPrefix)
	if !ok || suffix == "" {
		return false
	}
	for i := range len(suffix) {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}

// hasRegularScratchLease reports whether dir already holds an allocator lease
// file, so the legacy sweep never plants a lock inside an unrelated directory.
func hasRegularScratchLease(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, sessionScratchLeaseName))
	return err == nil && info.Mode().IsRegular()
}

// sweepCrashedSessionScratch removes old Evener-owned children of base (when
// legacy is true, only evener-sandbox-<digits> entries that already carry an
// allocator lease file), and only when their lease is currently acquirable. A
// candidate whose lease is held, or whose age cannot be read, is left untouched
// and is not an error: it is someone else's. Its identity is verified after the
// lease is acquired, and it is renamed to a tombstone before its removal.
func sweepCrashedSessionScratch(base string, legacy bool) error {
	entries, err := sessionScratchReadDir(base)
	if err != nil {
		return fmt.Errorf("sandbox: read session scratch base %q: %w", base, err)
	}
	cutoff := time.Now().Add(-crashedSessionScratchMaxAge)
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if isCrashedSessionScratchTombstone(entry.Name()) {
			if legacy {
				name, ok := strings.CutSuffix(strings.TrimPrefix(entry.Name(), "."), crashedSessionScratchTombstoneSuffix)
				if !ok || !isLegacySessionScratchName(name) {
					continue
				}
			}
			// A sweeper that crashed between its rename and the removal left this
			// behind, where the candidate filter can never enumerate it again.
			// Reclaim it under the same age, ownership, and lease gates — the
			// lease is what excludes a live remover mid-removal, whose held flock
			// a crashed one released. No second rename: a removal that fails
			// leaves the same tombstone for the next sweep to retry.
			info, infoErr := entry.Info()
			if infoErr != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			tombstone := filepath.Join(base, entry.Name())
			if checkOwnedDir(tombstone) != nil || (legacy && !hasRegularScratchLease(tombstone)) {
				continue
			}
			lease, contended, leaseErr := acquireScratchLease(filepath.Join(tombstone, sessionScratchLeaseName))
			if leaseErr != nil || contended {
				continue
			}
			if removeErr := sessionScratchRemoveTree(tombstone); removeErr != nil {
				failures = append(failures, fmt.Errorf("sandbox: remove crashed session scratch tombstone %q: %w", tombstone, removeErr))
			}
			_ = lease.Release()
			continue
		}
		if legacy && !isLegacySessionScratchName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		before, statErr := os.Stat(dir)
		if statErr != nil {
			continue
		}
		// Never touch a candidate this process does not own: acquiring our lease
		// inside someone else's directory and then removing it recursively would
		// destroy files that are not ours.
		if checkOwnedDir(dir) != nil || (legacy && !hasRegularScratchLease(dir)) {
			continue
		}
		lease, contended, err := acquireScratchLease(filepath.Join(dir, sessionScratchLeaseName))
		if err != nil || contended {
			continue
		}
		after, statErr := os.Stat(dir)
		if statErr != nil || !os.SameFile(before, after) {
			_ = lease.Release()
			continue
		}
		// Re-verify under the held lease: acquiring it creates a file in the
		// candidate, so a directory whose ownership changed between the two checks
		// must not be removed either.
		if checkOwnedDir(dir) != nil {
			_ = lease.Release()
			continue
		}
		// Rename before removing: the rename is atomic and size-independent, and
		// the tombstone branch above claims the dot-prefixed name first, so a
		// sweep that crashes mid-removal leaves something only that branch
		// reclaims. The directory lease is held through the removal.
		tombstone := crashedSessionScratchTombstone(dir)
		if renameErr := os.Rename(dir, tombstone); renameErr != nil {
			_ = lease.Release()
			// A candidate that vanished mid-sweep is not a failure; anything else
			// is, and the directory stays for a later sweep to retry.
			if !os.IsNotExist(renameErr) {
				failures = append(failures, fmt.Errorf("sandbox: rename crashed session scratch %q for reclamation: %w", dir, renameErr))
			}
			continue
		}
		if err := sessionScratchRemoveTree(tombstone); err != nil {
			// A failed removal must not leave the candidate renamed: an
			// unremovable directory stays at its original path, where the
			// operator expects it and a later sweep retries it. Only a
			// rename-back that itself fails leaves a tombstone, reported too.
			failures = append(failures, fmt.Errorf("sandbox: remove crashed session scratch %q: %w", dir, err))
			if backErr := os.Rename(tombstone, dir); backErr != nil {
				failures = append(failures, fmt.Errorf("sandbox: restore unremoved crashed session scratch %q from %q: %w", dir, tombstone, backErr))
			}
		}
		_ = lease.Release()
	}
	return errors.Join(failures...)
}

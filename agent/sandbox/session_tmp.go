package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/envvars"
)

const (
	// sessionTmpMode is /tmp's own contract: world-writable with the sticky bit,
	// so a command that drops privileges can create temp files and no uid can
	// remove or rename another's.
	sessionTmpMode = 0o777 | os.ModeSticky
	// sessionTmpLockSuffix names the lock file beside a temp directory. It sits
	// outside the directory, where no other uid can create or hold it.
	sessionTmpLockSuffix = ".lock"
	// unnamedSessionTmp names the temp directory of an environment with no
	// session.
	unnamedSessionTmp = "unnamed"
)

// defaultWorldTempBases are the host temp bases a session temp directory may be
// created in, in preference order. The temp dir comes first, and only where
// other users can walk to it: macOS's per-user one and a TMPDIR under a private
// home cannot serve. Nor can a session's own directory, which a run started by
// that session's command inherits: the session removes it, live locks and all.
func defaultWorldTempBases() []string {
	bases := []string{"/tmp", "/var/tmp"}
	if temp := ProcessScratchTempDir(); !IsSessionScopedPath(temp) && reachableByOthers(temp) {
		bases = slices.Compact(append([]string{temp}, bases...))
	}
	return bases
}

// testingWorldTempBases, when set, replaces the bases outright, ahead of the
// environment. See SetWorldTempBasesForTesting.
var testingWorldTempBases *[]string

// SetWorldTempBasesForTesting replaces the world-usable host temp bases temp
// directory provisioning walks, returning a restore func. It exists so a test can
// point provisioning at a base it owns — or at one that deliberately cannot serve — instead
// of depending on the machine's /tmp, which AGENTS.md's determinism rule forbids
// for a default test. It outranks EVENER_HOST_TEMP_BASES, which a test binary
// exports for the evener processes it starts. Production never calls it.
func SetWorldTempBasesForTesting(bases []string) (restore func()) {
	old := testingWorldTempBases
	replacement := append([]string(nil), bases...)
	testingWorldTempBases = &replacement
	return func() { testingWorldTempBases = old }
}

// worldTempBaseCandidates lists the host temp bases in force: a test's
// replacement, else the list EVENER_HOST_TEMP_BASES names, else the defaults.
// Each candidate still has to pass validWorldTempBase before it is used, exactly
// as a default does.
//
// A variable that is set but malformed is an error, never a quiet return to the
// defaults: the variable exists to keep a process's temp directories and its
// startup sweep out of the defaults, so a typo that sent them back there would
// defeat it silently. Set-but-empty is malformed too, rather than meaning "no
// bases": a process that should mint no temp directory anywhere has no use for it.
func worldTempBaseCandidates() ([]string, error) {
	if testingWorldTempBases != nil {
		return *testingWorldTempBases, nil
	}
	value, set := envvars.EVENERHostTempBases.LookupEnv()
	if !set {
		return defaultWorldTempBases(), nil
	}
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("sandbox: %s is set but names no base; unset it to use %s", envvars.EVENERHostTempBases.Name, strings.Join(defaultWorldTempBases(), ", "))
	}
	bases := filepath.SplitList(value)
	for _, base := range bases {
		if base == "" {
			return nil, fmt.Errorf("sandbox: %s=%q has an empty entry", envvars.EVENERHostTempBases.Name, value)
		}
		if !filepath.IsAbs(base) {
			return nil, fmt.Errorf("sandbox: %s entry %q is not an absolute path", envvars.EVENERHostTempBases.Name, base)
		}
	}
	return bases, nil
}

// SessionTmp is one session's temp directory, <base>/evener-<uid>/tmp/<name>,
// which spawned commands receive as TMPDIR, and the lock beside it. It holds a
// private .evener-cache directory, where the env floor redirects tool caches.
//
// Unlike SessionScratch it carries no retention pin and never participates in a
// scratch binding: it is disposable temp in a shared host namespace, not session
// data, so it is removed at the session's end, or by the 24h sweep.
type SessionTmp struct {
	// Dir is the directory handed to spawned commands as TMPDIR.
	Dir   string
	lease scratchLease
}

// NewSessionTmp creates sessionID's temp directory in the first world-usable
// host temp base that serves, holding its lock until Retain or Remove. An empty
// sessionID names no session. policy is the sandbox the session runs in, nil for
// none; a base that would put the directory inside one of its write roots does
// not serve (CheckSessionDir).
//
// The directory is always new: when <sessionID> exists, or its lock is held, the
// next of <sessionID>-2, <sessionID>-3 and so on is taken. A command left
// running by an earlier life of the session keeps its directory to itself.
//
// Every candidate base is attempted in turn: one can pass validation and still
// refuse, as when our per-user directory there belongs to another user. Only
// when no base serves does the call fail.
func NewSessionTmp(sessionID string, policy *ResolvedPolicy) (*SessionTmp, error) {
	name := sessionID
	if name == "" {
		name = unnamedSessionTmp
	}
	if !safeScratchName(name) {
		return nil, fmt.Errorf("sandbox: unsafe session temp identity %q", sessionID)
	}
	candidates, err := worldTempBaseCandidates()
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, candidate := range candidates {
		base, ok := validWorldTempBase(candidate)
		if !ok {
			failures = append(failures, fmt.Errorf("sandbox: %q is not a world-usable host temp base", candidate))
			continue
		}
		if err := policy.CheckSessionDir(filepath.Join(UserTempDir(base), tmpTreeName, name)); err != nil {
			failures = append(failures, err)
			continue
		}
		tmp, err := newSessionTmpInBase(base, name)
		if err == nil {
			return tmp, nil
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return nil, errors.New("sandbox: no world-usable host temp base is configured")
	}
	return nil, errors.Join(failures...)
}

// newSessionTmpInBase creates the directory inside one already-validated base.
// The lock is taken before the directory is made, so the sweep never meets a new
// directory whose lock is free.
func newSessionTmpInBase(base, name string) (*SessionTmp, error) {
	tree, err := ensureUserTempTree(base, tmpTreeName, userTempDirMode)
	if err != nil {
		return nil, err
	}
	for n := 1; ; n++ {
		dir := filepath.Join(tree, name)
		if n > 1 {
			dir += "-" + strconv.Itoa(n)
		}
		lease, contended, err := acquireSessionTmpLock(dir + sessionTmpLockSuffix)
		if contended {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox: lock session temp directory: %w", err)
		}
		if err := os.Mkdir(dir, 0o700); errors.Is(err, fs.ErrExist) {
			_ = lease.Release()
			continue
		} else if err != nil {
			_ = lease.Release()
			return nil, fmt.Errorf("sandbox: create session temp directory: %w", err)
		}
		tmp := &SessionTmp{Dir: dir, lease: lease}
		// The cache directory goes in while the temp directory is still private,
		// so it is always this user's own.
		if err := ensureOwnedDir(filepath.Join(dir, sessionCacheDirName), 0o700); err != nil {
			return nil, errors.Join(err, tmp.Remove())
		}
		// Mkdir's mode is masked by the umask.
		if err := os.Chmod(dir, sessionTmpMode); err != nil {
			return nil, errors.Join(fmt.Errorf("sandbox: open session temp directory: %w", err), tmp.Remove())
		}
		return tmp, nil
	}
}

// acquireSessionTmpLockFile is acquireScratchLease. A test swaps it to remove
// the lock file between the open and the check in acquireSessionTmpLock.
var acquireSessionTmpLockFile = acquireScratchLease

// acquireSessionTmpLock takes a temp directory's lock. Removing the directory
// deletes the lock file, so a lock taken on a file the path no longer names
// protects nothing and counts as contended.
func acquireSessionTmpLock(path string) (scratchLease, bool, error) {
	lease, contended, err := acquireSessionTmpLockFile(path)
	if err != nil || contended {
		return nil, contended, err
	}
	if !lease.StillNamedBy(path) {
		_ = lease.Release()
		return nil, true, nil
	}
	return lease, false, nil
}

// reachableByOthers reports whether every directory above path lets another
// user through.
func reachableByOthers(path string) bool {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for dir := filepath.Dir(canonical); ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm()&0o001 == 0 {
			return false
		}
		if dir == filepath.Dir(dir) {
			return true
		}
	}
}

// validWorldTempBase reports whether candidate is a directory any local user can
// reach and create in — the /tmp contract, all three parts of it: an existing
// directory, world-writable so we can create in it, world-EXECUTABLE so an
// arbitrary uid can traverse into it at all (a 1776-style base is writable yet
// unreachable, so it cannot serve), and sticky so another user cannot remove what
// we put there.
func validWorldTempBase(candidate string) (string, bool) {
	if strings.TrimSpace(candidate) == "" {
		return "", false
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return "", false
	}
	if info.Mode().Perm()&0o002 == 0 || info.Mode().Perm()&0o001 == 0 || info.Mode()&os.ModeSticky == 0 {
		return "", false
	}
	canonical, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", false
	}
	return canonical, true
}

// Retain releases the lock without removing the directory, the same handoff
// discipline a session scratch follows. A released directory is eligible for the
// 24h crashed-scratch reclaim, whose age counts from here: a detached command may
// have started long after the directory was made.
func (t *SessionTmp) Retain() error {
	if t == nil || t.lease == nil {
		return nil
	}
	var err error
	if checkOwnedDir(t.Dir) == nil {
		now := time.Now()
		err = os.Chtimes(t.Dir, now, now)
	}
	return errors.Join(err, t.release())
}

// release gives up the lock, if held.
func (t *SessionTmp) release() error {
	if t.lease == nil {
		return nil
	}
	err := t.lease.Release()
	t.lease = nil
	return err
}

// HasLease reports whether this directory still holds its live lock.
func (t *SessionTmp) HasLease() bool {
	return t != nil && t.lease != nil
}

// Remove deletes the directory and then its lock. It refuses a path outside a
// temp tree, or one reached through a directory that is a symlink or another
// user's, so it can never remove a directory Evener did not allocate. A lock
// released by Retain is taken again first; if something else holds it, the
// directory is left to the holder.
//
// The directory is world-writable, so it may hold a subtree this process cannot
// unlink. Both then stay, unlocked, for the 24h crashed-scratch sweep to retry.
func (t *SessionTmp) Remove() error {
	if t == nil || t.Dir == "" {
		return nil
	}
	tree := filepath.Dir(t.Dir)
	if !isUserTempTree(tree, tmpTreeName) {
		return fmt.Errorf("sandbox: refuse session temp removal outside a temp tree: %q", t.Dir)
	}
	if _, err := removableDir(filepath.Dir(tree), tree, t.Dir); err != nil {
		return errors.Join(err, t.release())
	}
	lock := t.Dir + sessionTmpLockSuffix
	if t.lease == nil {
		lease, contended, err := acquireSessionTmpLock(lock)
		if err != nil || contended {
			return err
		}
		t.lease = lease
	}
	err := sessionScratchRemoveTree(t.Dir)
	if err == nil {
		err = os.Remove(lock)
	}
	return errors.Join(err, t.release())
}

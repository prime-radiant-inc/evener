package worktree

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/identifier"
)

// Git writes a trailing newline the porcelain listing strips. Compare both
// identities, so another delegate of the same parent cannot be released.
func (expected Marker) matchesLock(contents []byte) bool {
	m, ok := ParseMarker(strings.TrimSpace(string(contents)))
	return ok && m == expected
}

// ReleaseClaimedLock reports whether it released the expected marker. It
// returns false if the lane is unlocked or the marker changed. An optional
// recheck runs with the verified claim in hand: a premise can go stale
// between planning and release. A false verdict puts the lock back.
//
// Confirming the marker and unlocking cannot be two steps: between a check and
// `git worktree unlock` the marker can be released (the documented manual
// recovery, or a second process on the same session id) and the lane taken by
// another session, whose lock the unlock would then remove. Git has no
// owner-checked unlock, so the lock file itself is claimed with a rename, which
// moves exactly the file that was there at that instant. The claimed content
// is then read: the expected marker is deleted (the lane is unlocked), anything
// else is put back without displacing a lock taken since. The lock file is
// read first, so a foreign lock is taken away only when it replaced the
// expected marker between that read and the claim, and then only until the
// restore.
//
// That instant is the floor, not an oversight: a filesystem has no
// compare-and-delete, so no protocol can keep git's lock effective across
// inspecting a file it is about to remove. Reaching it takes the expected
// marker being removed and another session's lock appearing between the read
// and the rename, and costs a foreign lane its lock only if a third process
// then collects it in those microseconds (or this process dies before the
// restore). Every other ordering leaves the foreign lock in place.
//
// The control policy's write authority applies exactly as it does to the
// sandboxed `git worktree remove` that follows: a session whose policy withholds
// registry writes is refused before the lock is touched (requireWritableDir).
func ReleaseClaimedLock(files execenv.FileMutator, lanePath string, expected Marker, beforeClaim func(string), recheck func() bool, warn func(string)) (released bool, err error) {
	entry, err := laneRegistryEntry(files, lanePath)
	if err != nil {
		return false, err
	}
	defer entry.Close()
	// Look before claiming: the claim briefly takes the lock away, so a lock
	// that is plainly not the expected one is never touched.
	reason, readErr := entry.read("locked")
	if os.IsNotExist(readErr) {
		return false, nil
	}
	if readErr != nil {
		return false, readErr
	}
	if !expected.matchesLock(reason) {
		return false, nil
	}
	if err := requireWritableDir(files, entry.path); err != nil {
		return false, err
	}
	if beforeClaim != nil {
		beforeClaim(lanePath)
	}
	claimPrefix := "locked.release"
	if expected.DelegateID != "" {
		claimPrefix = "locked.orphan-release"
	}
	claimed := claimPrefix + "-" + rand.Text()
	if err := entry.create(claimed, nil); err != nil {
		return false, err
	}
	if err := entry.rename("locked", claimed); err != nil {
		_ = entry.remove(claimed)
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	claimedReason, claimedErr := entry.read(claimed)
	if claimedErr == nil && expected.matchesLock(claimedReason) && (recheck == nil || recheck()) {
		// The lane is already unlocked; a leftover claim file is harmless to git.
		if rmErr := entry.remove(claimed); rmErr != nil {
			warn(fmt.Sprintf("removing the released lock claim %s failed: %v", entry.file(claimed), rmErr))
		}
		return true, nil
	}
	// Restore an unreadable or changed marker, or one that failed the live
	// recheck. Link leaves a newer lock in place if someone took it meanwhile.
	if linkErr := entry.link(claimed, "locked"); linkErr != nil && !os.IsExist(linkErr) {
		return false, fmt.Errorf("restoring the lock claimed from %s: %w", lanePath, linkErr)
	}
	_ = entry.remove(claimed)
	if claimedErr != nil {
		return false, fmt.Errorf("reading the claimed lock from %s: %w", lanePath, claimedErr)
	}
	return false, nil
}

// requireWritableDir proves, through the control environment's policy-checked
// file layer, that dir is writable under the control policy: it writes and
// removes a probe file there. For a worktree registry entry, the lock file
// itself is then edited through the entry's no-symlink descriptor
// (registryEntry), which has the exclusive-create and hard-link semantics the
// claim and restore depend on and the file layer does not offer.
func requireWritableDir(files execenv.FileMutator, dir string) error {
	probe := filepath.Join(dir, ".evener-write-probe")
	if err := files.WriteFileRaw(probe, nil, 0o644); err != nil {
		return err
	}
	return files.RemovePath(probe)
}

// laneGitDir is a lane's registry entry as its `.git` pointer file names it.
func laneGitDir(lanePath string) (string, error) {
	pointer, err := identifier.ReadGitPointerFile(filepath.Join(lanePath, ".git"))
	if err != nil {
		return "", err
	}
	gitdir, ok := identifier.PointerTarget(string(pointer), lanePath)
	if !ok {
		return "", fmt.Errorf("%s/.git is not a worktree pointer", lanePath)
	}
	return gitdir, nil
}

// laneRegistryEntry opens the registry entry that holds lanePath's lock. The
// common git dir above the registry is resolved once; the registry and the
// entry are then opened with no symlink, so either replaced by a link is
// refused. Under a control policy the common dir must be the policy's own.
func laneRegistryEntry(files execenv.FileMutator, lanePath string) (*registryEntry, error) {
	gitdir, err := laneGitDir(lanePath)
	if err != nil {
		return nil, err
	}
	registry := filepath.Dir(gitdir)
	if filepath.Base(registry) != "worktrees" {
		return nil, fmt.Errorf("%s/.git does not name a worktree registry entry", lanePath)
	}
	commonDir := identifier.ResolveClean(filepath.Dir(registry))
	if local, ok := files.(*execenv.LocalExecutionEnvironment); ok && local.Sandbox != nil &&
		local.Sandbox.Git.CommonDir != "" && commonDir != local.Sandbox.Git.CommonDir {
		return nil, fmt.Errorf("%s is not a worktree of %s", lanePath, local.Sandbox.Git.CommonDir)
	}
	return openRegistryEntry(filepath.Join(commonDir, "worktrees"), filepath.Base(gitdir))
}

// RestoreLockMarker writes a lock file carrying reason back onto a lane whose
// release was made for a collection that then failed, so a lane this pass
// could not collect keeps the protection it had. It writes the lock file
// directly, exactly as the release removed it: the failure may be the sweep
// request's own cancellation, and every git query on that request's runner
// would then fail the same way and leave the lane unlocked. Creating the file
// exclusively makes it a no-op when the lane is gone (a remove that succeeded
// before a later step failed has nothing left to lock) and when the lane was
// locked since — a newer lock is never displaced. what names the marker kind
// in warnings. Best-effort: a failure warns, and the lane is left as the
// failure found it.
func RestoreLockMarker(files execenv.FileMutator, lanePath, reason, what string, warn func(string)) {
	entry, err := laneRegistryEntry(files, lanePath)
	if os.IsNotExist(err) {
		return
	}
	if err == nil {
		defer entry.Close()
		err = entry.create("locked", []byte(reason+"\n"))
		if err == nil || os.IsExist(err) {
			return
		}
	}
	warn(fmt.Sprintf("re-locking %s worktree marker at %s after a failed collection failed: %v", what, lanePath, err))
}

// RewriteLaneLock replaces the lane lock file's marker without unlocking it:
// through the lane's registry entry descriptor (laneRegistryEntry), the
// expected marker is verified and then replaced in one step, so a competing git
// worktree lock sees the path occupied throughout and the edit stays in the
// entry it opened. The control policy's write authority is checked before
// anything is written.
func RewriteLaneLock(files execenv.FileMutator, lanePath, expected, marker string, beforeRewrite func(string)) error {
	entry, err := laneRegistryEntry(files, lanePath)
	if err != nil {
		return err
	}
	defer entry.Close()
	current, err := entry.read("locked")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(current)) != expected {
		return errors.New("lane lock is no longer the expected marker")
	}
	if err := requireWritableDir(files, entry.path); err != nil {
		return err
	}
	if beforeRewrite != nil {
		beforeRewrite(lanePath)
	}
	return entry.replace("locked", []byte(marker+"\n"))
}

package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// Everything Evener keeps for one user in a temp base lives in one per-user
// directory, <base>/evener-<uid>/, split by lifetime into these trees.
const (
	userTempDirPrefix = "evener-"
	// userTempDirMode lets another uid traverse to a world-usable directory
	// beneath the per-user one, but not list or create in it.
	userTempDirMode = 0o711

	// scratchTreeName holds each root session's named scratch directories.
	scratchTreeName = "scratch"
	// disposableTreeName holds scratch no session reopens.
	disposableTreeName = "disposable"
	// tmpTreeName holds temp directories handed to spawned commands.
	tmpTreeName = "tmp"
)

// scratchDirOwnedByProcess is the ownership rule for a directory Evener
// keeps in a temp base. A test swaps it to model another user's directory.
var scratchDirOwnedByProcess = scratchInfoOwnedByProcess

// UserTempDir is this user's directory in the temp base.
func UserTempDir(base string) string {
	return filepath.Join(base, userTempDirPrefix+strconv.Itoa(os.Getuid()))
}

// InUserTempDir reports whether path is beneath this user's directory in some
// temp base.
func InUserTempDir(path string) bool {
	return slices.Contains(RelComponents(filepath.Dir(filepath.Clean(path))), UserTempDir(""))
}

// isUserTempTree reports whether dir is the named tree of a per-user directory.
func isUserTempTree(dir, tree string) bool {
	return filepath.Base(dir) == tree && isUserTempDirName(filepath.Base(filepath.Dir(dir)))
}

// ensureUserTempTree creates, or accepts, this user's directory in base and the
// named tree inside it, and returns the tree. It runs on every open, so a
// deleted directory comes back.
func ensureUserTempTree(base, tree string, mode os.FileMode) (string, error) {
	if err := ensureUserTempDir(base); err != nil {
		return "", err
	}
	dir := filepath.Join(UserTempDir(base), tree)
	if err := ensureOwnedDir(dir, mode); err != nil {
		return "", err
	}
	return dir, nil
}

// ensureUserTempDir creates, or accepts, this user's directory in base. In a base
// inside a git checkout the directory ignores itself, so that git never lists or
// stages what sessions keep in it. It runs no command: a caller can hold a lock
// that a spawn would take.
func ensureUserTempDir(base string) error {
	user := UserTempDir(base)
	if err := ensureOwnedDir(user, userTempDirMode); err != nil {
		return err
	}
	if _, _, inCheckout := findGitEntry(base, nil); !inCheckout {
		return nil
	}
	ignore := filepath.Join(user, ".gitignore")
	if _, err := os.Lstat(ignore); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fsatomic.Write(ignore, []byte("*\n"), 0o644)
}

// ensureOwnedDir creates dir with its name on the disk, or accepts an existing
// real directory this user owns, and sets its mode.
func ensureOwnedDir(dir string, mode os.FileMode) error {
	if err := fsatomic.MkdirAll(dir, mode); err != nil {
		return fmt.Errorf("sandbox: create %q: %w", dir, err)
	}
	if err := checkOwnedDir(dir); err != nil {
		return err
	}
	// Mkdir's mode is masked by the umask.
	if err := os.Chmod(dir, mode); err != nil {
		return fmt.Errorf("sandbox: set mode of %q: %w", dir, err)
	}
	return nil
}

// checkOwnedDir accepts only a real directory, not a symlink to one, owned by
// this user. Temp bases are shared.
func checkOwnedDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("sandbox: check %q: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("sandbox: %q is not a directory", dir)
	}
	if !scratchDirOwnedByProcess(info) {
		return fmt.Errorf("sandbox: %q is not owned by this user", dir)
	}
	return nil
}

// ownedDirs reports whether every one of dirs passes checkOwnedDir. List them
// outermost first: a directory is only as trustworthy as those above it.
func ownedDirs(dirs ...string) bool {
	for _, dir := range dirs {
		if checkOwnedDir(dir) != nil {
			return false
		}
	}
	return true
}

// removableDir reports whether the last of dirs, listed outermost first, exists
// to be removed. A directory on the way that is a symlink or another user's is an
// error: removing through it would delete what is not ours.
func removableDir(dirs ...string) (bool, error) {
	for _, dir := range dirs {
		if err := checkOwnedDir(dir); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return true, nil
}

// CheckSessionDir refuses dir as a session's scratch or temp directory when it
// lies strictly inside a root rp's sandbox can write. The directory may itself be
// a write root, or contain one: a session can work inside its own scratch. A nil
// rp confines nothing and refuses nothing.
func (rp *ResolvedPolicy) CheckSessionDir(dir string) error {
	if rp == nil || dir == "" {
		return nil
	}
	if root := rootAround(rp.writableRoots(), dir, true); root != "" {
		return rp.refuse(RefusalDefinitive,
			fmt.Sprintf("the session directory %q is inside the writable root %q", dir, root))
	}
	return nil
}

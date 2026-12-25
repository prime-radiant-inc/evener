//go:build linux || darwin

package execenv

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
)

const (
	worktreeRemovalTool = "manage_worktree"
	// removedLaneName is what a lane is called inside its registry entry while
	// it is being deleted.
	removedLaneName = "evener-removed-lane"
)

// linkedWorktree is a repository's linked worktree, opened for removal. Its
// directories are opened beneath the sandbox's write roots without following a
// link, and everything is deleted relative to these descriptors, so a command
// rearranging the checkout meanwhile cannot redirect a deletion.
type linkedWorktree struct {
	fs *sandboxFS

	path   string // as git's registry spells it
	parent int    // the directory holding the lane, or -1 when that is gone
	lane   int    // -1 when the lane is gone

	registryPath string
	registry     int // -1 when the repository has no linked worktrees
	entryPath    string
	entry        int // the lane's registry entry, or -1 when that is gone
}

// CheckWorktreeRemovable reports what would stop RemoveWorktree deleting the
// linked worktree at lanePath, before anything is given up for the removal.
// Whether git holds it locked is left to the removal.
func (e *LocalExecutionEnvironment) CheckWorktreeRemovable(lanePath string) error {
	w, err := e.openLinkedWorktree(lanePath)
	if err != nil {
		return err
	}
	w.close()
	return nil
}

// RemoveWorktree deletes the linked worktree at lanePath and git's registry
// entry for it, from this process: the sandbox keeps the entry's pointer files
// read-only for commands, git included. It needs write roots over both, and
// deletes nothing unless the lane and exactly one entry name each other. confirm
// runs last before the deletion, with the entry's path, when the lane exists.
//
// The lane moves into its entry before it is deleted, and the entry goes last,
// so whatever an interruption leaves is an entry whose worktree is missing: git
// calls it prunable, and calling this again finishes it.
func (e *LocalExecutionEnvironment) RemoveWorktree(lanePath string, confirm func(entryPath string) error) error {
	w, err := e.openLinkedWorktree(lanePath)
	if err != nil {
		return err
	}
	defer w.close()
	if w.entry < 0 {
		return nil
	}
	var st unix.Stat_t
	switch err := unix.Fstatat(w.entry, "locked", &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return fmt.Errorf("the worktree %s is locked", w.path)
	case !errors.Is(err, unix.ENOENT):
		return err
	}
	if w.lane >= 0 {
		if err := confirm(w.entryPath); err != nil {
			return err
		}
		if err := w.removeLane(); err != nil {
			return fmt.Errorf("removing %s: %w", w.path, err)
		}
	}
	// gitdir is how the entry is found again.
	if err := w.fs.walkRemoveTreeFd(worktreeRemovalTool, w.entryPath, w.entry, true, "HEAD", "gitdir"); err != nil {
		return fmt.Errorf("%s is gone, but something in git's entry for it at %s cannot be deleted; make it deletable, then remove the worktree again to finish: %w", w.path, w.entryPath, err)
	}
	return secureUnlinkat(w.registry, filepath.Base(w.entryPath), unix.AT_REMOVEDIR)
}

// removeLane takes the lane away from its path, leaving at most a directory
// inside the entry.
func (w *linkedWorktree) removeLane() error {
	leaf := filepath.Base(w.path)
	grantOwnerAccess(w.lane) // moving a directory changes its ..
	err := secureRenameat(w.parent, leaf, w.entry, removedLaneName)
	if errors.Is(err, unix.EXDEV) {
		// Another file system. The pointer goes last, so what is left after an
		// interruption is still this worktree.
		if err := w.fs.walkRemoveTreeFd(worktreeRemovalTool, w.path, w.lane, true, ".git"); err != nil {
			return fmt.Errorf("stopped partway, at something that cannot be deleted: the rest is still a registered worktree, with the deleted files as uncommitted changes; make it deletable, then remove the worktree with force_dirty to finish: %w", err)
		}
		return secureUnlinkat(w.parent, leaf, unix.AT_REMOVEDIR)
	}
	if err != nil {
		return err
	}
	var opened, moved unix.Stat_t
	if err := errors.Join(
		unix.Fstat(w.lane, &opened),
		unix.Fstatat(w.entry, removedLaneName, &moved, unix.AT_SYMLINK_NOFOLLOW),
	); err != nil {
		return err
	}
	if opened.Dev != moved.Dev || opened.Ino != moved.Ino {
		return errors.Join(errors.New("another file took its place"),
			secureRenameat(w.entry, removedLaneName, w.parent, leaf))
	}
	return nil
}

func (w *linkedWorktree) close() {
	for _, fd := range []int{w.parent, w.lane, w.registry, w.entry} {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
	w.fs.release()
}

// openLinkedWorktree opens the lane at lanePath and its registry entry, either
// of which may be gone.
func (e *LocalExecutionEnvironment) openLinkedWorktree(lanePath string) (_ *linkedWorktree, err error) {
	target, err := e.fileTarget(worktreeRemovalTool, lanePath, targetWrite)
	if err != nil {
		return nil, err
	}
	w := &linkedWorktree{fs: target.sfs, parent: -1, lane: -1, registry: -1, entry: -1}
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	if w.fs == nil || w.fs.policy.Git.CommonDir == "" {
		return nil, errors.New("no sandboxed repository to remove a worktree from")
	}
	w.registryPath = filepath.Join(w.fs.policy.Git.CommonDir, "worktrees")
	if err := w.openLane(target.abs); err != nil {
		return nil, err
	}
	if err := w.openEntry(); err != nil {
		return nil, err
	}
	if w.lane >= 0 {
		// As git does before it removes a worktree.
		pointer, err := readPointerAt(w.lane, ".git")
		if err != nil {
			return nil, err
		}
		if to, _ := identifier.ParseGitdirPointer(pointer); w.entry < 0 || !w.samePath(w.path, to, w.entryPath) {
			return nil, fmt.Errorf("%s and git's worktree registry do not name each other", w.path)
		}
	}
	return w, nil
}

func (w *linkedWorktree) openLane(abs string) error {
	parent, leaf, err := w.fs.openWriteParent(worktreeRemovalTool, abs, false)
	w.parent = parent
	parentGone := errors.Is(err, unix.ENOENT)
	if err != nil && !parentGone {
		return err
	}
	// The roots are canonical, and nothing below one is a link.
	root, rel, _ := containingRoot(w.fs.policy.FileTool.WriteRoots, abs)
	w.path = filepath.Join(root, filepath.FromSlash(rel))
	// Git's own files in the lane go with it, but never a masked path.
	var denied *sandbox.DeniedError
	if errors.As(w.fs.denyPathPolicy(worktreeRemovalTool, abs, w.path, w.fs.canonicalRecheck, true), &denied) &&
		denied.ReasonKind != sandbox.DenialGitProtected {
		return denied
	}
	if parentGone {
		return nil
	}
	w.lane, err = secureOpenat(w.parent, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return w.fs.mapOpenErr(worktreeRemovalTool, abs, err)
}

// openEntry finds the registry entry that names the lane. The lane's own .git is
// no evidence of which that is, since a command may have rewritten it.
func (w *linkedWorktree) openEntry() error {
	registry, _, err := w.fs.openWriteParent(worktreeRemovalTool, filepath.Join(w.registryPath, "entry"), false)
	w.registry = registry
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := readDirEntries(w.registry)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		fd, err := secureOpenat(w.registry, ent.Name(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			continue // not an entry
		}
		path := filepath.Join(w.registryPath, ent.Name())
		worktreeGit, err := readPointerAt(fd, "gitdir")
		if err != nil || !w.samePath(path, strings.TrimSpace(worktreeGit), filepath.Join(w.path, ".git")) {
			_ = unix.Close(fd)
			continue
		}
		if w.entry >= 0 {
			_ = unix.Close(fd)
			return fmt.Errorf("%s and %s both name the worktree %s", w.entryPath, path, w.path)
		}
		w.entry, w.entryPath = fd, path
	}
	return nil
}

// samePath reports whether pointer, read from a file in dir, names want.
func (w *linkedWorktree) samePath(dir, pointer, want string) bool {
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(dir, pointer)
	}
	pointer = filepath.Clean(pointer)
	return pointer == want || w.fs.canonicalRecheck && strings.EqualFold(pointer, want)
}

// readPointerAt reads the git pointer file name in dirFd, following no link.
func readPointerAt(dirFd int, name string) (string, error) {
	fd, err := secureOpenat(dirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file, err := admitReadFD(fd, name, false, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, 4096))
	return string(data), err
}

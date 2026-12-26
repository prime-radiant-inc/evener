//go:build linux || darwin

package sandbox

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// checkSpawn is run before every confined spawn. It holds the paths the
// backend acts on to the ones the policy recorded:
//
//   - On bubblewrap, each writable root and session directory is opened by its
//     canonical path without following links; one that now holds a link
//     refuses the command. One that no longer exists is skipped, as the argv
//     skips it.
//   - On both backends, each of names (the policy's spawnNames) under a
//     writable root is walked down from that root without following links, as
//     far as the deepest component that exists; a link anywhere on the way
//     refuses the command.
//     The exception is a link git read the repository through when the policy
//     was built (GitLayout.links): it must still be that link. Bubblewrap
//     cannot keep a command from replacing a link, so there only the worktree
//     root's own .git may be one.
//   - On bubblewrap, a read root named through a link inside a writable root
//     must not lead elsewhere now: the sandbox shows the link as it is.
//   - On bubblewrap, a protected git surface or worktree registry that is
//     missing is then created beneath its root's descriptor with inert
//     content, so the read-only bind that protects it pins a real file or
//     directory rather than making bwrap create the name.
func (w *Wrapper) checkSpawn(names []string) error {
	rp := w.policy
	writeRoots := bwrapWriteRoots(rp)
	chains := make(map[string]*dirChain)
	defer func() {
		for _, chain := range chains {
			chain.close()
		}
	}()
	openRoot := func(root string) (*dirChain, error) {
		if chain, ok := chains[root]; ok {
			return chain, nil
		}
		chain, err := openDirChain(root)
		if err != nil {
			if isLinkRefusal(err, root) {
				return nil, linkRefusal(rp, root)
			}
			return nil, err
		}
		chains[root] = chain
		return chain, nil
	}
	if rp.Backend == BackendBwrap {
		for _, root := range slices.Concat(writeRoots, w.dirs.List()) {
			if _, err := openRoot(root); err != nil && !isMissing(err) {
				return err
			}
		}
	}
	found := make(map[string]bool, len(names)) // the names that exist
	for _, name := range names {
		root := holdingRoot(name, writeRoots)
		if root == "" {
			continue
		}
		chain, err := openRoot(root)
		if isMissing(err) {
			continue
		}
		if err != nil {
			return err
		}
		_, link, err := chain.stat(name)
		if recorded := rp.Git.linkAt(name); link == "" && recorded != (gitLink{}) {
			return changedGitLinkRefusal(rp, recorded)
		}
		if link != "" {
			recorded := rp.Git.linkAt(link)
			switch {
			case recorded == (gitLink{}):
				return linkRefusal(rp, link)
			case !recorded.intact():
				return changedGitLinkRefusal(rp, recorded)
			case rp.Backend == BackendBwrap && !recorded.gitDir:
				return replaceableLinkRefusal(rp, recorded)
			case rp.Backend == BackendBwrap && link != name:
				return linkRefusal(rp, link)
			}
			continue // where it leads is a name of its own
		}
		found[name] = err == nil
	}
	if rp.Backend != BackendBwrap {
		return nil
	}
	if rp.Spawned.Read != ReadAnywhere {
		for _, r := range rp.relinkedReadRoots() {
			if at := rp.spawnedReadRootAt(r); holdingRoot(r, writeRoots) != "" && pathExists(r) && resolveExistingPrefix(r) != at {
				return relocatedRefusal(rp, r)
			}
		}
	}
	registries := rp.readOnlyRegistries()
	for _, p := range slices.Concat(registries, rp.pinnedSurfaces()) {
		if found[p] {
			continue
		}
		chain, ok := chains[holdingRoot(p, writeRoots)]
		if !ok {
			continue
		}
		content, dir := rp.Git.inertContent(p)
		if slices.Contains(registries, p) {
			content, dir = "", true
		}
		fd, rel, _ := chain.descend(p)
		if err := createSurfaceBeneath(fd, filepath.Join(rel...), content, dir); err != nil {
			return fmt.Errorf("sandbox: preparing git surface %s: %w", p, err)
		}
	}
	return nil
}

// dirChain looks paths up beneath a root without following links. It keeps the
// directories down to the last path open, each opened beneath the one before,
// so paths looked up in turn open a directory they share once. One serves a
// single check of a single command.
type dirChain struct {
	root  string
	fds   []int    // root's descriptor, then that of each of names
	names []string // the components below root that are open
}

func openDirChain(root string) (*dirChain, error) {
	fd, err := OpenNoSymlinks(root, DirOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	return &dirChain{root: root, fds: []int{fd}}, nil
}

// descend opens the directories that hold path, which lies beneath the root, as
// far down as it can. It returns the deepest one's descriptor, which the chain
// owns, and the components of path from there: path's own name alone unless
// err says what stopped it.
func (c *dirChain) descend(path string) (fd int, rest []string, err error) {
	comps := RelComponents(strings.TrimPrefix(path[len(c.root):], string(filepath.Separator)))
	if len(comps) == 0 {
		comps = []string{"."} // the root itself
	}
	depth := 0
	for depth < min(len(c.names), len(comps)-1) && c.names[depth] == comps[depth] {
		depth++
	}
	c.closeBelow(depth)
	for ; depth < len(comps)-1; depth++ {
		fd, err := OpenBeneath(c.fds[depth], comps[depth], DirOpenFlags, 0)
		if err != nil {
			return c.fds[depth], comps[depth:], err
		}
		c.fds, c.names = append(c.fds, fd), append(c.names, comps[depth])
	}
	return c.fds[depth], comps[depth:], nil
}

// stat describes what is at path, which lies beneath the root, without
// following links. link is the first component on the way that is one, path
// itself included, or "" when there is none as far as the components exist.
func (c *dirChain) stat(path string) (st unix.Stat_t, link string, err error) {
	fd, rest, err := c.descend(path)
	if err != nil {
		if at := filepath.Join(c.root, filepath.Join(c.names...), rest[0]); isLinkRefusal(err, at) {
			link = at
		}
		return st, link, err
	}
	err = unix.Fstatat(fd, rest[0], &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return st, path, ErrSymlinkComponent
	}
	return st, "", err
}

// closeBelow closes the directories more than depth components below the root.
func (c *dirChain) closeBelow(depth int) {
	for _, fd := range c.fds[depth+1:] {
		_ = unix.Close(fd)
	}
	c.fds, c.names = c.fds[:depth+1], c.names[:depth]
}

func (c *dirChain) close() {
	c.closeBelow(0)
	_ = unix.Close(c.fds[0])
}

// isMissing reports whether an open that isLinkRefusal did not claim failed
// because the path does not exist as a directory, which the argv skips like a
// missing root.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, ErrSymlinkComponent)
}

// isLinkRefusal reports whether a no-symlink open of path refused because a
// component is a link. macOS's component walk gives ErrSymlinkComponent for a
// plain file where a directory is needed as well, so there the path decides.
func isLinkRefusal(err error, path string) bool {
	if errors.Is(err, ErrSymlinkComponent) {
		landing, ok := walkPhysical(path, nil)
		return !ok || landing != path
	}
	return errors.Is(err, unix.ELOOP)
}

// linkRefusal is the refusal of a command whose sandbox would act on path, which
// a link now redirects.
func linkRefusal(rp ResolvedPolicy, path string) error {
	return rp.refuse(RefusalDefinitive, path+" is now a symbolic link, so the sandbox cannot be set up where the policy names it")
}

// replaceableLinkRefusal is the refusal of a session on bubblewrap where git
// reads the repository through link.
func replaceableLinkRefusal(rp ResolvedPolicy, link gitLink) error {
	return rp.refuse(RefusalDefinitive,
		fmt.Sprintf("git reads this repository through %s, a symbolic link to %s, and bubblewrap cannot keep a link in place; put a copy of what it leads to there instead of the link, or use --sandbox read-only",
			link.entry, link.target))
}

// createSurfaceBeneath creates the protected surface rel beneath dirfd when it
// is missing: its missing parents as directories, then the surface itself, a
// directory or a file holding content. Every step resolves beneath dirfd
// without following links. An existing surface is left as it is.
func createSurfaceBeneath(dirfd int, rel, content string, dir bool) error {
	parent, leaf := filepath.Split(rel)
	parent = strings.TrimSuffix(parent, string(filepath.Separator))
	pfd := dirfd
	if parent != "" {
		cur := dirfd
		for comp := range strings.SplitSeq(parent, string(filepath.Separator)) {
			if err := unix.Mkdirat(cur, comp, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
				closeUnlessRoot(cur, dirfd)
				return err
			}
			next, err := OpenBeneath(cur, comp, DirOpenFlags, 0)
			closeUnlessRoot(cur, dirfd)
			if err != nil {
				return err
			}
			cur = next
		}
		pfd = cur
		defer closeUnlessRoot(pfd, dirfd)
	}
	var st unix.Stat_t
	if err := unix.Fstatat(pfd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		return nil
	}
	if dir {
		if err := unix.Mkdirat(pfd, leaf, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
		return nil
	}
	return createFileBeneath(pfd, leaf, content)
}

func closeUnlessRoot(fd, root int) {
	if fd != root {
		_ = unix.Close(fd)
	}
}

// createFileBeneath creates leaf in the directory open at dirfd holding content
// and does nothing when leaf already exists. The content is staged in a sibling
// and hard-linked into place, so the name never exists with partial or empty
// content: an empty commondir is fatal to git, and a concurrent unsandboxed git
// command must never observe one. The link is the atomic claim, so two sessions
// starting on the same repository at once are safe: the loser sees EEXIST,
// which is success. The staged file is removed either way.
func createFileBeneath(dirfd int, leaf, content string) error {
	staged := ".evener-sandbox-" + rand.Text()
	fd, err := unix.Openat(dirfd, staged, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Unlinkat(dirfd, staged, 0) }()
	_, werr := unix.Write(fd, []byte(content))
	// git writes these surfaces world-readable, whatever the umask.
	cerr := unix.Fchmod(fd, 0o644)
	if err := errors.Join(werr, cerr, unix.Close(fd)); err != nil {
		return err
	}
	if err := unix.Linkat(dirfd, staged, dirfd, leaf, 0); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}

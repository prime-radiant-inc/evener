package hubcore

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sync/singleflight"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
)

// projectMapCacheMaxEntries bounds each memoized set (answers and failures).
// Overflow evicts one entry per admission, so a capture over a history past
// the bound re-resolves only the overflow, never the entries that still fit.
const projectMapCacheMaxEntries = 16384

// sameStat reports whether two FileInfos describe the same file in the same
// state: os.SameFile compares device and inode (volume and file index where
// the platform uses those), and sameStatState compares every state dimension
// a consumer of the entry can read.
func sameStat(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && sameStatState(a, b)
}

// sameStatState compares the state a resolution can depend on: mode separates
// a permission change from an unchanged entry, modification time and size
// separate a recreated directory that landed the same inode from its
// predecessor, and the inode change time separates a metadata mutation that
// moves neither.
func sameStatState(a, b os.FileInfo) bool {
	return a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size() &&
		apptranscript.FileChangeIdentity(a) == apptranscript.FileChangeIdentity(b)
}

// projectMapGuard pins one path a resolution depended on. A directory guard
// carries its stat snapshot; a pointer-file guard carries the file's content,
// the exact form of the input the resolution parsed — an in-place rewrite
// inside the stat clock's tick keeps mtime and inode, so the bytes are what
// must match. A hit requires every guard to validate; any mismatch or
// failure resolves anew.
type projectMapGuard struct {
	path    string
	info    os.FileInfo // compared when content is nil
	content []byte      // compared when non-nil
}

type projectMapCacheEntry struct {
	project identifier.Project
	// inputCanonical is the input path's symlink-resolved form when the answer
	// was stored. A hit requires the input path to resolve there still: stat
	// guards compare the input's final inode, so a parent relocated behind a
	// symlink leaves them all matching while the resolution question changed.
	inputCanonical string
	guards         []projectMapGuard
}

// projectMapFailure memoizes a resolution that failed because its path does
// not exist. ancestor is the nearest existing directory on the path's own
// chain, and its stat snapshot proves the failure still answers the same
// question: creating any missing component changes that ancestor's entries,
// and any mutation of the ancestor itself moves a stamped dimension. A path
// whose existing prefix is a symlink or a non-directory is not memoized,
// because the failure then depends on where that entry points. A component
// that cannot be statted at all (an unreachable mount, a permissions failure)
// is not absence either: the failure is not memoized, because the ancestor's
// stat cannot describe the repair.
type projectMapFailure struct {
	ancestor string
	info     os.FileInfo
	err      error
}

// nearestExistingProjectMapDir returns the nearest ancestor of path that
// exists as a real directory, with its stat snapshot, when path itself does
// not exist. Only fs.ErrNotExist walks up; any other Lstat error refuses
// admission, because the path's existence is unknown rather than absent.
// It uses Lstat so a symlink anywhere in the existing prefix
// refuses admission: a failure behind a link depends on the link's target,
// which this stat identity cannot express. ok is false when path exists in any
// form, when a prefix cannot be statted or is not a directory, or when no
// directory prefix exists.
func nearestExistingProjectMapDir(path string) (string, os.FileInfo, bool) {
	cleanPath := filepath.Clean(path)
	dir := cleanPath
	for {
		info, err := os.Lstat(dir)
		if err == nil {
			if dir == cleanPath || !info.IsDir() {
				return "", nil, false
			}
			return dir, info, true
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", nil, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil, false
		}
		dir = parent
	}
}

// projectMapInputs is the resolvable read set of one working directory:
// the directory itself, its .git entry, and — when that entry is a readable
// pointer file — the pointer's bytes. It is read before and after a
// resolution, and only an unchanged pair is memoized, so a mutation racing
// the resolution cannot pin new state to the old answer.
type projectMapInputs struct {
	pathInfo   os.FileInfo
	gitInfo    os.FileInfo
	pointer    []byte
	hasPointer bool
}

// readProjectMapGuardInputs stats the working directory and its .git entry
// and reads a pointer through identifier's guarded reader, which refuses
// non-regular entries and oversized files exactly as the resolution itself
// does. ok is false when either path cannot be stat'd.
func readProjectMapGuardInputs(path string) (projectMapInputs, bool) {
	pathInfo, err := os.Stat(path)
	if err != nil {
		return projectMapInputs{}, false
	}
	gitPath := filepath.Join(path, ".git")
	gitInfo, err := os.Stat(gitPath)
	if err != nil {
		return projectMapInputs{}, false
	}
	inputs := projectMapInputs{pathInfo: pathInfo, gitInfo: gitInfo}
	if content, err := identifier.ReadGitPointerFile(gitPath); err == nil {
		inputs.pointer = content
		inputs.hasPointer = true
	}
	return inputs, true
}

func projectMapInputsEqual(a, b projectMapInputs) bool {
	return sameStat(a.pathInfo, b.pathInfo) && sameStat(a.gitInfo, b.gitInfo) &&
		a.hasPointer == b.hasPointer && bytes.Equal(a.pointer, b.pointer)
}

// ProjectMapCache memoizes identifier.ResolveProject for a working directory
// whose deciding .git entry sits on the directory itself and whose
// resolution stays inside the stat-guardable read set: a repository root, a
// symlink to one, or a linked worktree with an absolute gitdir pointer.
// Resolutions decided by an ancestor's .git, non-git directories, relative
// gitdir pointers whose meaning moves with the worktree, and pointer shapes
// that fall through to the git binary (submodules) are never cached, so they
// keep capture-by-capture freshness. A failure because the working directory
// is missing is memoized, guarded by the nearest existing ancestor
// directory's stat identity; every other failure retries on the next call.
// A cached answer is guarded by the paths the resolution read — the working
// directory, its .git entry (a pointer file by content), the resolved
// canonical root, the root's .git, and the admin directory a worktree pointer
// names — and by the input path and the canonical path each resolving through
// all of their components to themselves — so a retargeted symlink, a
// rewritten worktree pointer, a pruned admin directory, a deleted main
// checkout, or a checkout relocated behind a symlink (its own leaf or any
// parent) resolves anew on the next capture. Concurrent misses share one
// resolution, so a cold cache does not multiply git execs across hub-start
// captures.
type ProjectMapCache struct {
	mu       sync.Mutex
	entries  map[string]projectMapCacheEntry
	failures map[string]projectMapFailure
	group    singleflight.Group
	// resolve is the resolution the cache memoizes. Tests replace it to count
	// attempts; production always runs identifier.ResolveProject.
	resolve func(string) (identifier.Project, error)
	// maxEntries bounds each of entries and failures independently. Admitting
	// a new key at the bound evicts one entry rather than flushing, so a
	// history larger than the cache costs the overflow per capture — the
	// entries that still fit stay warm — instead of re-resolving everything
	// every capture once the history passes the bound.
	maxEntries int
}

// NewProjectMapCache returns an empty cache.
func NewProjectMapCache() *ProjectMapCache {
	return &ProjectMapCache{
		entries:    make(map[string]projectMapCacheEntry),
		failures:   make(map[string]projectMapFailure),
		resolve:    identifier.ResolveProject,
		maxEntries: projectMapCacheMaxEntries,
	}
}

// ResolveProjectMap resolves every distinct live/past working directory once
// at the tree ingestion boundary, memoizing guarded answers across captures.
// Failed resolutions are intentionally absent; pathless entries remain in
// the presentation-only no-project bucket.
func (c *ProjectMapCache) ResolveProjectMap(metas []schema.SessionMeta, live []LiveEntry) map[string]identifier.Project {
	projects, _ := resolveProjectMap(c, metas, live, false)
	return projects
}

// ResolveProject answers one working directory, serving guarded answers
// from the cache. It matches identifier.ResolveProject's signature so a
// request path can substitute it wholesale. Misses run under singleflight — a
// cold cache serves several callers at once (hub start runs the periodic
// wake, the prefetch, and a first request together), and one resolution may
// exec git. A failure because path is missing is served from the cache while
// its nearest existing ancestor's identity holds; every other failure, like
// an uncached resolution, retries on the next call.
func (c *ProjectMapCache) ResolveProject(path string) (identifier.Project, error) {
	if entry, ok := c.lookup(path); ok {
		return entry.project, nil
	}
	if failure, ok := c.lookupFailure(path); ok {
		return identifier.Project{}, failure.err
	}
	project, err, _ := c.group.Do(path, func() (any, error) {
		// Recheck under the flight: a concurrent capture may have stored the
		// answer or the failure while this caller was between its own miss
		// and the flight.
		if entry, ok := c.lookup(path); ok {
			return entry.project, nil
		}
		if failure, ok := c.lookupFailure(path); ok {
			return identifier.Project{}, failure.err
		}
		before, okBefore := readProjectMapGuardInputs(path)
		// The nearest existing ancestor is the state a missing-path failure
		// depends on. Read it before and after the resolution, like the
		// answer's inputs: a path created mid-resolution must not be pinned
		// as missing.
		ancestor, ancestorInfo, okAncestor := nearestExistingProjectMapDir(path)
		project, err := c.resolve(path)
		if err != nil {
			if okAncestor && errors.Is(err, fs.ErrNotExist) {
				afterAncestor, afterInfo, okAfter := nearestExistingProjectMapDir(path)
				if okAfter && afterAncestor == ancestor && sameStat(afterInfo, ancestorInfo) {
					c.storeFailure(path, projectMapFailure{ancestor: ancestor, info: afterInfo, err: err})
				}
			}
			return project, err
		}
		// The answer describes the state the resolution read, so the inputs
		// must be unchanged across the resolution before the pair is worth
		// memoizing; an answer from a mid-resolution mutation stays correct
		// for this capture and simply goes uncached.
		after, okAfter := readProjectMapGuardInputs(path)
		if !okBefore || !okAfter || !projectMapInputsEqual(before, after) {
			return project, nil
		}
		if entry, ok := newProjectMapCacheEntry(path, project, after); ok {
			c.store(path, entry)
		}
		return project, nil
	})
	return project.(identifier.Project), err
}

func (c *ProjectMapCache) lookup(path string) (projectMapCacheEntry, bool) {
	c.mu.Lock()
	entry, ok := c.entries[path]
	c.mu.Unlock()
	if !ok {
		return projectMapCacheEntry{}, false
	}
	// A parent renamed behind a symlink leaves the input's final inode
	// untouched — same device, inode, mtime, size, mode, and ctime — and
	// os.Stat follows the link back to it, so every stat guard still matches.
	// Re-prove the input path's own chain, which the guards cannot express,
	// then — when the answer's root is not the input's canonical form (a
	// linked worktree) — the root's.
	inputCanonical, ok := identifier.ResolveCleanOK(path)
	if !ok || inputCanonical != entry.inputCanonical {
		return projectMapCacheEntry{}, false
	}
	if entry.inputCanonical != entry.project.CanonicalPath {
		if resolved, ok := identifier.ResolveCleanOK(entry.project.CanonicalPath); !ok || resolved != entry.project.CanonicalPath {
			return projectMapCacheEntry{}, false
		}
	}
	for _, guard := range entry.guards {
		if guard.content != nil {
			// The pointer is workspace-controlled, so it is re-read through
			// identifier's guarded reader — capped, regular-file-only — the
			// same refusal machinery the resolution itself reads through.
			content, err := identifier.ReadGitPointerFile(guard.path)
			if err != nil || !bytes.Equal(content, guard.content) {
				return projectMapCacheEntry{}, false
			}
			continue
		}
		info, err := os.Stat(guard.path)
		if err != nil || !sameStat(info, guard.info) {
			return projectMapCacheEntry{}, false
		}
	}
	return entry, true
}

// lookupFailure serves a memoized failure while the nearest existing
// ancestor's identity holds. A miss deletes nothing: the next resolution
// overwrites the entry with a fresh identity or a fresh answer.
func (c *ProjectMapCache) lookupFailure(path string) (projectMapFailure, bool) {
	c.mu.Lock()
	failure, ok := c.failures[path]
	c.mu.Unlock()
	if !ok {
		return projectMapFailure{}, false
	}
	info, err := os.Lstat(failure.ancestor)
	if err != nil || !sameStat(info, failure.info) {
		return projectMapFailure{}, false
	}
	return failure, true
}

func (c *ProjectMapCache) store(path string, entry projectMapCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.failures, path)
	admitAtBound(c.entries, path, c.maxEntries)
	c.entries[path] = entry
}

func (c *ProjectMapCache) storeFailure(path string, failure projectMapFailure) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, path)
	admitAtBound(c.failures, path, c.maxEntries)
	c.failures[path] = failure
}

// admitAtBound evicts one entry when admitting key would pass the bound, so a
// history larger than the cache re-resolves only the overflow, never the
// entries that still fit.
func admitAtBound[V any](entries map[string]V, key string, maxEntries int) {
	if _, exists := entries[key]; exists || len(entries) < maxEntries {
		return
	}
	for victim := range entries {
		delete(entries, victim)
		return
	}
}

// newProjectMapCacheEntry builds the guarded entry for a successful
// resolution whose inputs just proved stable. ok is false when the
// resolution's answer cannot be re-checked by stat guards:
//   - the working directory's own .git entry cannot be stat'd, so an
//     ancestor's .git decided the resolution, or the directory is not a
//     repository;
//   - or the .git entry is a pointer file that is not a linked-worktree
//     pointer — a submodule or other shape whose resolution falls through
//     to the git binary, whose read set no stat guard can mirror;
//   - or any path the answer depends on cannot be stat'd now, so a guard
//     would be missing rather than merely stale.
//   - or the input path does not resolve through its symlinks now, so a hit
//     could not re-prove the chain the answer was derived from.
//
// The guard set otherwise mirrors identifier.mainCheckoutLocal's read set;
// change the paths that resolution walks and this mirror must move with it.
func newProjectMapCacheEntry(path string, project identifier.Project, inputs projectMapInputs) (projectMapCacheEntry, bool) {
	// A hit re-proves the input path's resolution on every call, so the path
	// must resolve now; the same resolved form is the directory a worktree
	// pointer's relative target would join against.
	inputCanonical, ok := identifier.ResolveCleanOK(path)
	if !ok {
		return projectMapCacheEntry{}, false
	}
	entry := projectMapCacheEntry{
		project:        project,
		inputCanonical: inputCanonical,
		guards: []projectMapGuard{
			{path: path, info: inputs.pathInfo},
			{path: filepath.Join(path, ".git"), info: inputs.gitInfo},
		},
	}
	// Every guard the answer depends on must exist now: an omitted guard
	// would leave a dependency re-checked by nothing, which is worse than
	// an uncached answer.
	addGuard := func(guardPath string) bool {
		info, err := os.Stat(guardPath)
		if err != nil {
			return false
		}
		for i := range entry.guards {
			if entry.guards[i].path == guardPath {
				return true
			}
		}
		entry.guards = append(entry.guards, projectMapGuard{path: guardPath, info: info})
		return true
	}
	root := project.CanonicalPath
	if !addGuard(root) || !addGuard(filepath.Join(root, ".git")) {
		return projectMapCacheEntry{}, false
	}
	// A pointer file pins the .git guard by content — the bytes are the
	// exact input the resolution parsed. A linked-worktree pointer's admin
	// directory gets its own guard, so pruning it must resolve anew rather
	// than replay the cached success; every other pointer shape (submodule
	// and friends) resolves through the git binary and is left uncached,
	// because no stat guard can re-check what git read.
	if !inputs.hasPointer {
		return entry, true
	}
	entry.guards[1].content = inputs.pointer
	pointerDir := inputCanonical
	// A relative gitdir pointer names its admin directory relative to the
	// worktree's physical location, so the absolute paths this entry guards
	// cannot re-check what a fresh resolution would join today: after the
	// containing directory moves behind a symlink, the guarded admin path
	// still exists while the pointer joined at the new location does not.
	// Only an absolute pointer's meaning is location-independent, so
	// relative ones stay uncached and keep capture-by-capture freshness.
	rawGitdir, ok := identifier.ParseGitdirPointer(string(inputs.pointer))
	if !ok || !filepath.IsAbs(rawGitdir) {
		return projectMapCacheEntry{}, false
	}
	if _, ok := identifier.MainRootFromGitdirPointer(string(inputs.pointer), pointerDir); !ok {
		return projectMapCacheEntry{}, false
	}
	gitdir, ok := identifier.PointerTarget(string(inputs.pointer), pointerDir)
	if !ok || !addGuard(gitdir) {
		return projectMapCacheEntry{}, false
	}
	return entry, true
}

package hubcore

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// submoduleMetaMaxBytes bounds reads of submodule gitdir metadata files
// (commondir, config, config.worktree) used as cache guards. Anything larger
// simply leaves that submodule resolution uncached.
const submoduleMetaMaxBytes = 64 * 1024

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

type projectMapGuardKind uint8

const (
	guardStat projectMapGuardKind = iota
	guardPointer
	guardRegular
	guardAbsent
	guardDir
)

// projectMapGuard pins one path a resolution depended on. A directory guard
// carries its stat snapshot; a pointer-file or submodule-metadata guard carries
// the file's content, the exact form of the input the resolution parsed — an
// in-place rewrite inside the stat clock's tick keeps mtime and inode, so the
// bytes are what must match. An absent guard requires os.Lstat to report
// fs.ErrNotExist; a dir guard requires os.Stat to succeed and name a
// directory (immune to unrelated file edits inside the directory). A hit
// requires every guard to validate; any mismatch or failure resolves anew.
type projectMapGuard struct {
	path    string
	kind    projectMapGuardKind
	info    os.FileInfo // guardStat
	content []byte      // guardPointer, guardRegular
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

// projectMapLookupMemo deduplicates filesystem probes across entries within
// one ResolveProjectMap/ResolveProjectMapInputs pass. It never outlives that
// single call, so freshness across calls is unchanged while shared main
// checkouts, .git entries, and ancestor directories are probed once per pass.
type projectMapLookupMemo struct {
	canonical map[string]projectMapCanonicalResult
	stats     map[string]projectMapStatResult
	absent    map[string]bool
	pointers  map[string]projectMapBytesResult
	regulars  map[string]projectMapBytesResult
}

type projectMapCanonicalResult struct {
	path string
	ok   bool
}

type projectMapStatResult struct {
	info os.FileInfo
	err  error
}

type projectMapBytesResult struct {
	data []byte
	err  error
}

func newProjectMapLookupMemo() *projectMapLookupMemo {
	return &projectMapLookupMemo{}
}

func (m *projectMapLookupMemo) resolveCleanOK(path string) (string, bool) {
	if m == nil {
		return identifier.ResolveCleanOK(path)
	}
	if m.canonical == nil {
		m.canonical = make(map[string]projectMapCanonicalResult)
	}
	if cached, ok := m.canonical[path]; ok {
		return cached.path, cached.ok
	}
	resolved, ok := identifier.ResolveCleanOK(path)
	m.canonical[path] = projectMapCanonicalResult{path: resolved, ok: ok}
	return resolved, ok
}

func (m *projectMapLookupMemo) stat(path string) (os.FileInfo, error) {
	if m == nil {
		return os.Stat(path)
	}
	if m.stats == nil {
		m.stats = make(map[string]projectMapStatResult)
	}
	if cached, ok := m.stats[path]; ok {
		return cached.info, cached.err
	}
	info, err := os.Stat(path)
	m.stats[path] = projectMapStatResult{info: info, err: err}
	return info, err
}

func (m *projectMapLookupMemo) isAbsent(path string) bool {
	if m == nil {
		return pathIsAbsent(path)
	}
	if m.absent == nil {
		m.absent = make(map[string]bool)
	}
	if cached, ok := m.absent[path]; ok {
		return cached
	}
	absent := pathIsAbsent(path)
	m.absent[path] = absent
	return absent
}

func (m *projectMapLookupMemo) readPointer(path string) ([]byte, error) {
	if m == nil {
		return identifier.ReadGitPointerFile(path)
	}
	if m.pointers == nil {
		m.pointers = make(map[string]projectMapBytesResult)
	}
	if cached, ok := m.pointers[path]; ok {
		return cached.data, cached.err
	}
	data, err := identifier.ReadGitPointerFile(path)
	m.pointers[path] = projectMapBytesResult{data: data, err: err}
	return data, err
}

func (m *projectMapLookupMemo) readRegular(path string) ([]byte, error) {
	if m == nil {
		return identifier.ReadRegularNoFollow(path, submoduleMetaMaxBytes)
	}
	if m.regulars == nil {
		m.regulars = make(map[string]projectMapBytesResult)
	}
	if cached, ok := m.regulars[path]; ok {
		return cached.data, cached.err
	}
	data, err := identifier.ReadRegularNoFollow(path, submoduleMetaMaxBytes)
	m.regulars[path] = projectMapBytesResult{data: data, err: err}
	return data, err
}

// pathIsAbsent reports whether path itself is absent, without following a
// symlink at the leaf. A missing working directory cannot resolve to a
// canonical form; while it stays absent, that failure answers the same
// question. Any other stat error (an unreachable mount, a permission
// failure) is not absence and never pins a failure.
func pathIsAbsent(path string) bool {
	_, err := os.Lstat(filepath.Clean(path))
	return errors.Is(err, fs.ErrNotExist)
}

// pathAbsentFailure reports whether a resolution failure means the path itself
// is absent. A dangling symlink or a broken worktree pointer can surface
// fs.ErrNotExist from resolution while the path still exists, so the error
// and lstat must both agree the path is gone.
func pathAbsentFailure(path string, err error) bool {
	return errors.Is(err, fs.ErrNotExist) && pathIsAbsent(path)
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

// projectMapWalkInputs captures the full read set of a working directory
// resolution, covering direct repository roots, linked worktrees (absolute or
// relative), ancestor-decided repository subdirectories, non-git directories,
// and git submodules (whose gitdir metadata files are guarded explicitly).
type projectMapWalkInputs struct {
	inputCanonical string
	pathInfo       os.FileInfo
	anchorDir      string // empty for a non-git directory
	anchorInfo     os.FileInfo
	gitInfo        os.FileInfo
	pointer        []byte
	hasPointer     bool
	absentDirs     []string
	isSubmodule    bool
	submoduleMeta  []projectMapGuard
}

func hasGitIncludeSection(data []byte) bool {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "[include") {
			return true
		}
	}
	return false
}

func readSubmoduleMetaGuards(gitdir string) ([]projectMapGuard, bool) {
	info, err := os.Stat(gitdir)
	if err != nil || !info.IsDir() {
		return nil, false
	}
	guards := []projectMapGuard{{path: gitdir, kind: guardStat, info: info}}
	addOptionalRegular := func(p string) ([]byte, bool, bool) {
		linfo, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			guards = append(guards, projectMapGuard{path: p, kind: guardAbsent})
			return nil, false, true
		}
		if err != nil || !linfo.Mode().IsRegular() || linfo.Size() > submoduleMetaMaxBytes {
			return nil, false, false
		}
		data, err := identifier.ReadRegularNoFollow(p, submoduleMetaMaxBytes)
		if err != nil {
			return nil, false, false
		}
		guards = append(guards, projectMapGuard{path: p, kind: guardRegular, content: data})
		return data, true, true
	}
	commonBytes, hasCommon, ok := addOptionalRegular(filepath.Join(gitdir, "commondir"))
	if !ok {
		return nil, false
	}
	if cfgBytes, hasCfg, ok := addOptionalRegular(filepath.Join(gitdir, "config")); !ok || (hasCfg && hasGitIncludeSection(cfgBytes)) {
		return nil, false
	}
	if cfgBytes, hasCfg, ok := addOptionalRegular(filepath.Join(gitdir, "config.worktree")); !ok || (hasCfg && hasGitIncludeSection(cfgBytes)) {
		return nil, false
	}
	if hasCommon {
		commonDir := strings.TrimSpace(string(commonBytes))
		if commonDir != "" {
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitdir, commonDir)
			}
			commonDir = filepath.Clean(commonDir)
			commonInfo, err := os.Stat(commonDir)
			if err != nil || !commonInfo.IsDir() {
				return nil, false
			}
			guards = append(guards, projectMapGuard{path: commonDir, kind: guardStat, info: commonInfo})
			if cfgBytes, hasCfg, ok := addOptionalRegular(filepath.Join(commonDir, "config")); !ok || (hasCfg && hasGitIncludeSection(cfgBytes)) {
				return nil, false
			}
			if cfgBytes, hasCfg, ok := addOptionalRegular(filepath.Join(commonDir, "config.worktree")); !ok || (hasCfg && hasGitIncludeSection(cfgBytes)) {
				return nil, false
			}
		}
	}
	return guards, true
}

func readProjectMapWalkInputs(path string) (projectMapWalkInputs, bool) {
	if !filepath.IsAbs(path) {
		return projectMapWalkInputs{}, false
	}
	pathInfo, err := os.Stat(path)
	if err != nil || !pathInfo.IsDir() {
		return projectMapWalkInputs{}, false
	}
	inputCanonical, ok := identifier.ResolveCleanOK(path)
	if !ok || !filepath.IsAbs(inputCanonical) {
		return projectMapWalkInputs{}, false
	}
	var absentDirs []string
	dir := inputCanonical
	for {
		gitPath := filepath.Join(dir, ".git")
		_, lerr := os.Lstat(gitPath)
		if errors.Is(lerr, fs.ErrNotExist) {
			absentDirs = append(absentDirs, dir)
			parent := filepath.Dir(dir)
			if parent == dir {
				return projectMapWalkInputs{
					inputCanonical: inputCanonical,
					pathInfo:       pathInfo,
					absentDirs:     absentDirs,
				}, true
			}
			dir = parent
			continue
		}
		if lerr != nil {
			return projectMapWalkInputs{}, false
		}
		gitInfo, err := os.Stat(gitPath)
		if err != nil {
			return projectMapWalkInputs{}, false
		}
		anchorInfo := pathInfo
		if dir != inputCanonical {
			anchorInfo, err = os.Stat(dir)
			if err != nil || !anchorInfo.IsDir() {
				return projectMapWalkInputs{}, false
			}
		}
		w := projectMapWalkInputs{
			inputCanonical: inputCanonical,
			pathInfo:       pathInfo,
			anchorDir:      dir,
			anchorInfo:     anchorInfo,
			gitInfo:        gitInfo,
			absentDirs:     absentDirs,
		}
		if !gitInfo.IsDir() {
			content, err := identifier.ReadGitPointerFile(gitPath)
			if err != nil {
				return projectMapWalkInputs{}, false
			}
			w.pointer = content
			w.hasPointer = true
			if _, isWT := identifier.MainRootFromGitdirPointer(string(content), dir); !isWT {
				target, ok := identifier.PointerTarget(string(content), dir)
				if !ok || !identifier.IsSubmoduleGitDirShape(target) {
					return projectMapWalkInputs{}, false
				}
				meta, ok := readSubmoduleMetaGuards(target)
				if !ok {
					return projectMapWalkInputs{}, false
				}
				w.isSubmodule = true
				w.submoduleMeta = meta
			}
		}
		return w, true
	}
}

func projectMapGuardsEqual(a, b []projectMapGuard) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].path != b[i].path || a[i].kind != b[i].kind {
			return false
		}
		switch a[i].kind {
		case guardStat:
			if !sameStat(a[i].info, b[i].info) {
				return false
			}
		case guardPointer, guardRegular:
			if !bytes.Equal(a[i].content, b[i].content) {
				return false
			}
		case guardAbsent, guardDir:
		}
	}
	return true
}

func projectMapWalkInputsEqual(a, b projectMapWalkInputs) bool {
	if a.inputCanonical != b.inputCanonical || a.anchorDir != b.anchorDir || a.isSubmodule != b.isSubmodule {
		return false
	}
	if len(a.absentDirs) != len(b.absentDirs) {
		return false
	}
	for i := range a.absentDirs {
		if a.absentDirs[i] != b.absentDirs[i] {
			return false
		}
	}
	if a.anchorDir == "" {
		return a.pathInfo.IsDir() == b.pathInfo.IsDir()
	}
	if !sameStat(a.pathInfo, b.pathInfo) || !sameStat(a.anchorInfo, b.anchorInfo) || !sameStat(a.gitInfo, b.gitInfo) {
		return false
	}
	if a.hasPointer != b.hasPointer || !bytes.Equal(a.pointer, b.pointer) {
		return false
	}
	if a.isSubmodule && !projectMapGuardsEqual(a.submoduleMeta, b.submoduleMeta) {
		return false
	}
	return true
}

// ProjectMapCache memoizes identifier.ResolveProject for working directories
// whose read set is guardable in-process: repository roots, symlinks to them,
// linked worktrees (absolute or relative, since every hit re-proves the input
// symlink chain), ancestor-decided repository subdirectories and non-git
// directories (guarded by absent-.git checks along the walked ancestors), and
// git submodules (guarded by their pointer bytes and gitdir commondir/config
// files so unchanged captures never fork git).
// A failure because the working directory itself is absent is memoized while
// the path stays absent; every other failure retries on the next call.
// A cached answer is guarded by the paths the resolution read and by the
// input path and canonical path each resolving through all of their components
// to themselves — so a retargeted symlink, a rewritten worktree or submodule
// pointer, a submodule config or commondir change, a nested .git appearing in
// a subdirectory or non-git directory, a pruned admin directory, a deleted
// main checkout, or a checkout relocated behind a symlink resolves anew on
// the next capture. Concurrent misses share one resolution, so a cold cache
// does not multiply git execs across hub-start captures.
type ProjectMapCache struct {
	mu       sync.Mutex
	entries  map[string]projectMapCacheEntry
	failures map[string]error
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
		failures:   make(map[string]error),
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

// ResolveProjectMapInputs resolves the identities ResolveProjectMap resolved
// for the same working directories and carried live identities, from the
// projection a caller retained instead of the rows.
func (c *ProjectMapCache) ResolveProjectMapInputs(inputs ProjectMapInputs) map[string]identifier.Project {
	projects, _ := resolveProjectMapInputs(c, inputs, false)
	return projects
}

// ResolveProject answers one working directory, serving guarded answers
// from the cache. It matches identifier.ResolveProject's signature so a
// request path can substitute it wholesale. Misses run under singleflight — a
// cold cache serves several callers at once (hub start runs the periodic
// wake, the prefetch, and a first request together), and one resolution may
// exec git. A failure because path is missing is served from the cache while
// the path stays absent; every other failure, like an uncached resolution,
// retries on the next call.
func (c *ProjectMapCache) ResolveProject(path string) (identifier.Project, error) {
	return c.resolveProjectWithMemo(path, nil)
}

func (c *ProjectMapCache) resolveProjectWithMemo(path string, memo *projectMapLookupMemo) (identifier.Project, error) {
	if entry, ok := c.lookup(path, memo); ok {
		return entry.project, nil
	}
	if ok, failure := c.lookupFailure(path, memo); ok {
		return identifier.Project{}, failure
	}
	project, err, _ := c.group.Do(path, func() (any, error) {
		// Recheck under the flight: a concurrent capture may have stored the
		// answer or the failure while this caller was between its own miss
		// and the flight.
		if entry, ok := c.lookup(path, nil); ok {
			return entry.project, nil
		}
		if ok, failure := c.lookupFailure(path, nil); ok {
			return identifier.Project{}, failure
		}
		before, okBefore := readProjectMapWalkInputs(path)
		project, err := c.resolve(path)
		if err != nil {
			// A failure is memoized only when the path itself is absent and the
			// resolution agrees: a path that exists (a dangling symlink, a
			// malformed pointer, an unreachable mount) retries every call.
			if pathAbsentFailure(path, err) {
				c.storeFailure(path, err)
			}
			return project, err
		}
		// The answer describes the state the resolution read, so the inputs
		// must be unchanged across the resolution before the pair is worth
		// memoizing; an answer from a mid-resolution mutation stays correct
		// for this capture and simply goes uncached.
		after, okAfter := readProjectMapWalkInputs(path)
		if !okBefore || !okAfter || !projectMapWalkInputsEqual(before, after) {
			return project, nil
		}
		if entry, ok := newProjectMapWalkCacheEntry(path, project, after); ok {
			c.store(path, entry)
		}
		return project, nil
	})
	return project.(identifier.Project), err
}

func (c *ProjectMapCache) lookup(path string, memo *projectMapLookupMemo) (projectMapCacheEntry, bool) {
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
	// linked worktree, subdir, or commondir submodule) — the root's.
	inputCanonical, ok := memo.resolveCleanOK(path)
	if !ok || inputCanonical != entry.inputCanonical {
		return projectMapCacheEntry{}, false
	}
	if entry.inputCanonical != entry.project.CanonicalPath {
		if resolved, ok := memo.resolveCleanOK(entry.project.CanonicalPath); !ok || resolved != entry.project.CanonicalPath {
			return projectMapCacheEntry{}, false
		}
	}
	for _, guard := range entry.guards {
		switch guard.kind {
		case guardAbsent:
			if !memo.isAbsent(guard.path) {
				return projectMapCacheEntry{}, false
			}
		case guardDir:
			info, err := memo.stat(guard.path)
			if err != nil || !info.IsDir() {
				return projectMapCacheEntry{}, false
			}
		case guardPointer:
			// The pointer is workspace-controlled, so it is re-read through
			// identifier's guarded reader — capped, regular-file-only — the
			// same refusal machinery the resolution itself reads through.
			content, err := memo.readPointer(guard.path)
			if err != nil || !bytes.Equal(content, guard.content) {
				return projectMapCacheEntry{}, false
			}
		case guardRegular:
			content, err := memo.readRegular(guard.path)
			if err != nil || !bytes.Equal(content, guard.content) {
				return projectMapCacheEntry{}, false
			}
		case guardStat:
			info, err := memo.stat(guard.path)
			if err != nil || !sameStat(info, guard.info) {
				return projectMapCacheEntry{}, false
			}
		}
	}
	return entry, true
}

// lookupFailure serves a memoized failure while its path stays absent. A miss
// deletes nothing: the next resolution overwrites the entry with a fresh
// answer or a fresh failure.
func (c *ProjectMapCache) lookupFailure(path string, memo *projectMapLookupMemo) (bool, error) {
	c.mu.Lock()
	failure, ok := c.failures[path]
	c.mu.Unlock()
	if !ok {
		return false, nil
	}
	if !memo.isAbsent(path) {
		return false, nil
	}
	return true, failure
}

func (c *ProjectMapCache) store(path string, entry projectMapCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.failures, path)
	admitAtBound(c.entries, path, c.maxEntries)
	c.entries[path] = entry
}

func (c *ProjectMapCache) storeFailure(path string, failure error) {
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

// newProjectMapWalkCacheEntry builds the guarded entry for any resolution
// shape whose read set proved stable across the resolution call.
func newProjectMapWalkCacheEntry(path string, project identifier.Project, inputs projectMapWalkInputs) (projectMapCacheEntry, bool) {
	// Non-git directory: guard that path remains a directory and that no .git
	// entry appears on path or any ancestor up to the filesystem root.
	if inputs.anchorDir == "" {
		guards := make([]projectMapGuard, 0, 1+len(inputs.absentDirs))
		guards = append(guards, projectMapGuard{path: path, kind: guardDir})
		for _, dir := range inputs.absentDirs {
			guards = append(guards, projectMapGuard{path: filepath.Join(dir, ".git"), kind: guardAbsent})
		}
		return projectMapCacheEntry{
			project:        project,
			inputCanonical: inputs.inputCanonical,
			guards:         guards,
		}, true
	}

	// Submodule pointer: guard the walked absent dirs, the deciding anchor and
	// its .git pointer bytes, the submodule gitdir metadata files (commondir,
	// config, config.worktree), and the resolved canonical root and its .git.
	if inputs.isSubmodule {
		guards := make([]projectMapGuard, 0, len(inputs.absentDirs)+len(inputs.submoduleMeta)+4)
		for _, dir := range inputs.absentDirs {
			guards = append(guards, projectMapGuard{path: filepath.Join(dir, ".git"), kind: guardAbsent})
		}
		guards = append(guards,
			projectMapGuard{path: inputs.anchorDir, kind: guardStat, info: inputs.anchorInfo},
			projectMapGuard{path: filepath.Join(inputs.anchorDir, ".git"), kind: guardPointer, content: inputs.pointer},
		)
		guards = append(guards, inputs.submoduleMeta...)
		addUniqueStat := func(guardPath string) bool {
			for i := range guards {
				if guards[i].path == guardPath {
					return true
				}
			}
			info, err := os.Stat(guardPath)
			if err != nil {
				return false
			}
			guards = append(guards, projectMapGuard{path: guardPath, kind: guardStat, info: info})
			return true
		}
		root := project.CanonicalPath
		if !addUniqueStat(root) || !addUniqueStat(filepath.Join(root, ".git")) {
			return projectMapCacheEntry{}, false
		}
		return projectMapCacheEntry{
			project:        project,
			inputCanonical: inputs.inputCanonical,
			guards:         guards,
		}, true
	}

	// Direct repository root or linked worktree (possibly reached via an
	// ancestor walk from a subdirectory).
	anchorInputs := projectMapInputs{
		pathInfo:   inputs.anchorInfo,
		gitInfo:    inputs.gitInfo,
		pointer:    inputs.pointer,
		hasPointer: inputs.hasPointer,
	}
	entry, ok := newProjectMapCacheEntry(inputs.anchorDir, project, anchorInputs)
	if !ok {
		return projectMapCacheEntry{}, false
	}
	entry.inputCanonical = inputs.inputCanonical
	if len(inputs.absentDirs) > 0 {
		guards := make([]projectMapGuard, 0, len(inputs.absentDirs)+len(entry.guards))
		for _, dir := range inputs.absentDirs {
			guards = append(guards, projectMapGuard{path: filepath.Join(dir, ".git"), kind: guardAbsent})
		}
		guards = append(guards, entry.guards...)
		entry.guards = guards
	}
	return entry, true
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
// Both absolute and relative linked-worktree pointers are admitted because
// every cache hit re-proves the input path's resolved canonical form, which
// is the directory a relative pointer joins against.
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
			{path: path, kind: guardStat, info: inputs.pathInfo},
			{path: filepath.Join(path, ".git"), kind: guardStat, info: inputs.gitInfo},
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
		entry.guards = append(entry.guards, projectMapGuard{path: guardPath, kind: guardStat, info: info})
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
	// and friends) resolves through the git binary and is left uncached by
	// this entry builder.
	if !inputs.hasPointer {
		return entry, true
	}
	entry.guards[1].kind = guardPointer
	entry.guards[1].content = inputs.pointer
	pointerDir := inputCanonical
	if _, ok := identifier.ParseGitdirPointer(string(inputs.pointer)); !ok {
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

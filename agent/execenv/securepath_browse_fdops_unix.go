//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// This file holds the fd-anchored browse operations (glob and the native grep
// walk). Their shared, platform-independent matching/formatting core stays in
// securepath_browse.go; securepath_other.go supplies fail-closed stand-ins for
// the operations on platforms without a supported enforcement primitive.

var (
	secureBrowseWalkDir  = fs.WalkDir
	secureBrowseReadFile = grepReadFileCapped
)

// secureDirFS is an fs.FS rooted at a base directory fd that refuses symlink
// traversal and cannot escape the base: every Open/ReadDir/Stat resolves beneath
// baseFd with the same symlink-refusing primitive the file tools use. It backs
// glob and the native grep walk so neither can be steered out of policy by a
// symlinked entry mid-walk. basePath is the canonical base, used to skip masked
// subtrees.
type secureDirFS struct {
	baseFd   int
	basePath string
	fs       *sandboxFS
	// budget bounds the entries a single ReadDir call may materialize, shared
	// with the rest of the glob or grep call's directory-listing budget.
	budget *GlobBudget
	// ctx is threaded down to readDirChunked the same way boundedDirFS.ctx is
	// on the off-sandbox path; see that field for why.
	ctx context.Context
}

func (f *secureDirFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	// Nonblocking + regular-file admission, the same contract readFile enforces:
	// a read-only open of a FIFO entry (which WalkDir reaches as a non-directory
	// and grep then fs.ReadFile's) would otherwise block the walk at open until a
	// writer appears, and a never-ending special file would read without bound.
	// A directory is still admitted — fs.FS Open must serve one.
	fd, err := openBeneathRoot(f.baseFd, name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: toFsErr(err)}
	}
	// A regular file whose resolved path sits inside a pseudo root is a
	// stream (it stats regular; its read can block) and must keep the flag, so
	// the capped read's deadline can reach it. The spelled hint is a
	// best-effort path check; admitReadFD also asks the descriptor's own mount,
	// because the anchored root may have been reached through an alias.
	file, err := admitReadFD(fd, name, true, isPseudoFsPath(filepath.Join(f.basePath, name)))
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return &grepCtxFile{File: file, ctx: f.ctx}, nil
}

// ReadDir lists name through readDirChunked, the same helper boundedDirFS
// uses on the off-sandbox path, so a huge directory here cannot OOM the walk
// either.
func (f *secureDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	fd, err := openBeneathRoot(f.baseFd, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: toFsErr(err)}
	}
	df := os.NewFile(uintptr(fd), name)
	defer func() { _ = df.Close() }()
	return readDirChunked(f.ctx, df, name, f.budget)
}

func (f *secureDirFS) Stat(name string) (fs.FileInfo, error) {
	// O_NONBLOCK: glob stats every candidate, so a FIFO entry must not block this
	// open. Stat reports one, so no type admission — only the nonblocking open.
	fd, err := openBeneathRoot(f.baseFd, name, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: toFsErr(err)}
	}
	df := os.NewFile(uintptr(fd), name)
	defer func() { _ = df.Close() }()
	return df.Stat()
}

// toFsErr maps a symlink-refusal or root-escape from the resolver to
// fs.ErrNotExist so glob/WalkDir treat a symlinked/escaping entry as absent
// (invisible) rather than surfacing a raw errno.
func toFsErr(err error) error {
	switch {
	case errors.Is(err, sandbox.ErrSymlinkComponent), errors.Is(err, sandbox.ErrEscapesRoot),
		errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV):
		return fs.ErrNotExist
	default:
		return err
	}
}

// glob resolves matches for pattern beneath a policy-checked base directory,
// refusing symlink traversal (so a pattern cannot escape through a symlink) and
// dropping any match under a masked path. Results are absolute and sorted like the
// off path (newest mtime first, ties by path). The returned int is the number of
// candidate matches dropped by the dotfile/gitignore exclusion (see
// GlobWithExclusions) — it never includes matches dropped by masking, which is
// a separate security boundary. budget is shared across every brace-expanded
// pattern the call walks, exactly like the off path's GlobWithBudget.
//
// Dotfiles/dirs and gitignored paths are excluded by default (matching the
// off path's Glob), unless includeIgnored is set.
func (s *sandboxFS) glob(ctx context.Context, tool, base, pattern string, includeIgnored bool, budget *GlobBudget) ([]string, int, error) {
	return s.globCached(ctx, tool, base, pattern, includeIgnored, budget, nil)
}

// globCached is glob with a matcher cache for .gitignore compilation. The
// sandboxed arm walks a different filesystem than the off arm but compiles the
// same rules files, so it reuses the same cache and the same key: the rules
// file's absolute path, which for this arm is the canonical base joined with
// the path discovery walked.
func (s *sandboxFS) globCached(ctx context.Context, tool, base, pattern string, includeIgnored bool, budget *GlobBudget, cache *ignoreMatcherCache) ([]string, int, error) {
	patterns, err := expandSearchPattern(pattern)
	if err != nil {
		return nil, 0, err
	}
	baseFd, canonical, err := s.openReadBaseFd(tool, base)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = unix.Close(baseFd) }()

	fsys := cancelFS{ctx: ctx, fsys: &secureDirFS{baseFd: baseFd, basePath: canonical, fs: s, budget: budget, ctx: ctx}}
	var ignores *ignoreSet
	if !includeIgnored {
		// Never list or read into a masked subtree while collecting
		// .gitignore rules — secureDirFS enforces symlink-refusal and root
		// confinement but not masking, so the skip must be supplied here.
		var err error
		ignores, err = loadIgnoreSetCached(ctx, fsys, func(relPath string) bool {
			return s.underMasked(filepath.Join(canonical, relPath))
		}, budget, ignoreScopeForPatterns(patterns), canonical, cache)
		if err != nil {
			return nil, 0, err
		}
	}
	abs, excluded, err := globExpandedMatches(ctx, fsys, canonical, patterns, includeIgnored, ignores, budget, s.underMasked)
	if err != nil {
		return nil, 0, err
	}
	if err := sortPathsByMtimeDesc(ctx, abs); err != nil {
		return nil, 0, err
	}
	return abs, excluded, nil
}

// grepNative runs the native (ripgrep-absent) grep beneath a policy-checked base,
// walking a secureDirFS so symlinks are never followed and refusing to descend
// into masked subtrees. cancelFS makes the walk and file opens observe ctx. The
// per-file matching/formatting is shared with the off path via grepAccum, so
// output semantics are identical. When skip is non-nil, files for which skip
// reports true are excluded before the result cap. A base that names a file
// is searched alone (see grepNamedFile).
// displayRoot, when non-empty, formats returned file paths relative to
// displayRoot when under it, or as absolute paths when outside it (#6176).
func (s *sandboxFS) grepNative(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, displayRoot ...string) (string, error) {
	res, err := s.grepNativeStructured(ctx, pattern, base, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, skip, cache, displayRoot...)
	return res.Text, err
}

func (s *sandboxFS) grepNativeStructured(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, displayRoot ...string) (StructuredGrepResult, error) {
	root := base
	if len(displayRoot) > 0 && displayRoot[0] != "" {
		root = displayRoot[0]
	}
	return s.grepNativeInternal(ctx, pattern, base, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, skip, cache, root, false)
}

// grepConfinedNative is used by GrepConfinedFiles for memory search.
func (s *sandboxFS) grepConfinedNative(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, outputRoot string) (string, error) {
	res, err := s.grepNativeInternal(ctx, pattern, base, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, skip, cache, outputRoot, true)
	return res.Text, err
}

func (s *sandboxFS) grepNativeInternal(ctx context.Context, pattern, base, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, cache *ignoreMatcherCache, displayRoot string, scopeRelative bool) (StructuredGrepResult, error) {
	globFilters, err := expandGrepFilter(globFilter)
	if err != nil {
		return StructuredGrepResult{}, err
	}
	a, err := newGrepAccum(pattern, caseInsensitive, maxResults, outputMode, ctxLines)
	if err != nil {
		return StructuredGrepResult{}, err
	}
	// The base opens without O_DIRECTORY, so a named file is admitted by the
	// same read policy as a directory; its type then picks the search.
	canonical := filepath.Clean(base)
	if scopeRelative {
		if displayRoot != "" {
			a.pathPrefix, err = filepath.Rel(displayRoot, canonical)
			if err != nil {
				return StructuredGrepResult{}, err
			}
		}
	} else {
		a.displayRoot = displayRoot
		a.baseDir = canonical
	}
	baseFd, err := s.openRead("grep", canonical, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return StructuredGrepResult{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(baseFd, &st); err != nil {
		_ = unix.Close(baseFd)
		return StructuredGrepResult{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if !scopeRelative {
			a.namedFile = true
			a.namedFilePath = grepDisplayPath(canonical, displayRoot)
		}
		out, err := grepNamedFile(ctx, baseFd, canonical, a, globFilters, skip)
		res := a.structured(out)
		if scopeRelative && err != nil {
			res.Text = ""
		}
		return res, err
	}
	defer func() { _ = unix.Close(baseFd) }()
	basePath := s.openedReadPath(baseFd, canonical)

	budget := newGlobBudget("grep")
	fsys := cancelFS{ctx: ctx, fsys: &secureDirFS{baseFd: baseFd, basePath: basePath, fs: s, budget: budget, ctx: ctx}}
	out, err := grepTreeWalk{
		ctx:         ctx,
		acc:         a,
		globFilters: globFilters,
		skip:        skip,
		root:        basePath,
		ignoreFS:    fsys,
		ignoreRoot:  basePath,
		ignoreCache: cache,
		budget:      budget,
		walk:        func(fn fs.WalkDirFunc) error { return secureBrowseWalkDir(fsys, ".", fn) },
		read:        func(rel string) ([]byte, error) { return secureBrowseReadFile(fsys, rel) },
		masked:      s.underMasked,
	}.run()
	res := a.structured(out)
	if scopeRelative && err != nil {
		res.Text = ""
	}
	return res, err
}

// grepNamedFile searches the one file a grep's path names, given its
// nonblocking fd (which it takes ownership of), under the rules the walk
// applies to each file it reaches: dotfiles, files grepFileSelected leaves
// out, non-regular files, and binary files (grepAccum.feed) are skipped. In
// files_with_matches mode, its output path is the file's workspace-relative
// or outside-root absolute path (#6176).
func grepNamedFile(ctx context.Context, fd int, path string, a *grepAccum, globFilters []string, skip func(rel string) bool) (string, error) {
	f, err := admitReadFD(fd, path, false, isPseudoFsPath(path))
	if err != nil {
		return "", nil //nolint:nilerr // best-effort grep: a non-regular file is skipped, as in the walk
	}
	defer func() { _ = f.Close() }()
	name := filepath.Base(path)
	selected, selErr := grepFileSelected(name, ".", globFilters, skip)
	if selErr != nil {
		return "", selErr
	}
	// The walk's -g override (#6201) applies to a named dotfile too: a filter
	// that names it surfaces it, matching the unsandboxed arm and ripgrep.
	// With no filter the named-dotfile default holds, as before.
	if !selected || len(globFilters) == 0 {
		if strings.HasPrefix(name, ".") {
			return "", nil
		}
	}
	if !selected {
		return "", nil
	}
	data, err := grepCappedRead(&grepCtxFile{File: f, ctx: ctx})
	if cancelErr := ctx.Err(); cancelErr != nil {
		return a.finish(), cancelErr
	}
	if errors.Is(err, errGrepFileTooLarge) {
		// A file named as the target is a deliberate request: search the
		// over-cap regular behind it in bounded windows. admitReadFD admits
		// only regular files here, so the target cannot be a device stream.
		if _, serr := a.feedLargeFile(ctx, f); serr != nil {
			// A cancellation that landed mid-scan is the search's error, not
			// an empty success; anything else is the unreadable-file skip.
			if cancelErr := ctx.Err(); cancelErr != nil {
				return a.finish(), cancelErr
			}
			return "", nil //nolint:nilerr // best-effort grep: a stalled or failed stream is skipped, like an unreadable file
		}
		if cancelErr := ctx.Err(); cancelErr != nil {
			return a.finish(), cancelErr
		}
		return a.finish(), nil
	}
	if err != nil {
		return "", nil //nolint:nilerr // best-effort grep: an unreadable file is skipped, as in the walk
	}
	a.feed(".", data)
	return a.finish(), nil
}

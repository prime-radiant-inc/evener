package sandbox

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/identifier"
)

var gitWalkDir = filepath.WalkDir

// WorkspaceKind classifies cwd's git layout. The distinction drives gitdir
// resolution: linked-worktree/submodule git dirs live outside the worktree and
// need a read grant + external config/hook protection, while a MainCheckout's
// .git sits inside it.
type WorkspaceKind int

const (
	// NonGit: cwd is not inside any git repository.
	NonGit WorkspaceKind = iota
	// MainCheckout: cwd's .git is a real directory (the primary checkout).
	MainCheckout
	// LinkedWorktree: cwd's .git is a pointer file into <main>/.git/worktrees/<id>.
	LinkedWorktree
	// Submodule: cwd's .git is a pointer file into <super>/.git/modules/<name>.
	Submodule
)

// String returns the kind's name for diagnostics.
func (k WorkspaceKind) String() string {
	switch k {
	case NonGit:
		return "non-git"
	case MainCheckout:
		return "main-checkout"
	case LinkedWorktree:
		return "linked-worktree"
	case Submodule:
		return "submodule"
	default:
		return fmt.Sprintf("WorkspaceKind(%d)", int(k))
	}
}

// GitLayout is the resolved git-surface map for a workspace: the writable
// metadata (so commit/add/checkout work), the write-PROTECTED config + hook
// surfaces (the persistence vectors), and — for layouts whose git dir lives
// outside the worktree — the paths that must still be READ-granted. All paths
// are absolute and symlink-resolved. A zero-value GitLayout (Kind NonGit, empty
// sets) is what an off-mode or non-repo session carries.
type GitLayout struct {
	Kind         WorkspaceKind
	WorktreeRoot string // active working-tree root (the writable content root)
	GitDir       string // this worktree's git dir (.git, .git/worktrees/<id>, or .git/modules/<name>)
	CommonDir    string // shared common git dir (main repo's .git; == GitDir for main/submodule)

	// WritablePaths are git-metadata paths writable in sandboxed writable modes:
	// objects, refs, index, logs, packed-refs (the spec's stated writable set) and
	// rr-cache, rooted at the common dir and, for a linked worktree, the
	// per-worktree dir.
	WritablePaths []string

	// ProtectedPaths are config + hook surfaces that stay WRITE-denied in every
	// writable mode (readable, never writable): .git/config, config.worktree,
	// .git/hooks, and submodule .git/modules/*/config + hooks. Because every
	// config file git reads is here (and $HOME configs are unwritable), a
	// core.hooksPath redirect can never be persisted.
	ProtectedPaths []string

	// ReadGrantPaths are paths outside WorktreeRoot that must still be readable
	// (a linked worktree / submodule reads its common/shared git dir, which lives
	// outside the worktree). Empty for a main checkout (its .git is inside).
	ReadGrantPaths []string
}

// gitWritableLeaves are the git-metadata entries granted writable in sandboxed
// writable modes so commit/add/checkout still function.
//
// packed-refs.lock and packed-refs.new are listed BESIDE packed-refs because git
// never rewrites packed-refs in place. Rewriting it is a two-sibling dance, both
// names fixed by git (refs/packed-backend.c):
//
//   - `packed-refs.lock`, taken with O_CREAT|O_EXCL, holds the rewrite lock.
//   - `packed-refs.new`, a tempfile carrying the new content, is renamed over
//     `packed-refs` on commit.
//
// Granting only the file being locked leaves both siblings on a write-denied
// parent — the "packed-refs.lock: Operation not permitted" failure, and behind it
// "unable to create file .../packed-refs.new". This is the same
// sibling-beside-target shape that made the per-worktree git dir a whole-dir grant
// below; here the siblings have fixed names, so naming them keeps the grant exact
// instead of opening the whole common dir.
//
// rr-cache is listed because `git commit` itself creates it whenever rerere is
// enabled — a common setting in a developer's global gitconfig, which every mode
// reads. rerere calls mkdir on <commonDir>/rr-cache unconditionally at setup, so
// with the leaf ungranted a linked worktree's commit died with
// "could not create directory '.../rr-cache'": the contract's promise that
// commit/add/checkout succeed was simply false on such a host.
//
// It is git WORKING STATE, not a config or hook surface. Its contents are the
// recorded conflict resolutions — a directory per conflict hash holding
// `preimage`, `postimage` and `thisimage` blobs, plus the per-invocation
// `MERGE_RR` index that lives in the git dir, not here. git never reads a
// directive from rr-cache: rerere's own switches (`rerere.enabled`,
// `rerere.autoUpdate`) come from config, which stays write-denied, and nothing
// under rr-cache is ever executed or resolved as a path. So a writable rr-cache
// cannot become a core.hooksPath-style persistence vector; it belongs with
// objects and logs.
var gitWritableLeaves = []string{
	"objects", "refs", "index", "logs", "rr-cache",
	"packed-refs", "packed-refs.lock", "packed-refs.new",
}

// gitProtectedLeaves are the per-git-dir config + hook surfaces kept write-denied,
// plus the two redirect files a linked-worktree git dir carries directly:
// commondir (points at the shared common dir — repointing it makes git read an
// attacker-controlled common dir's config, incl. core.hooksPath) and gitdir (the
// worktree back-pointer). Both are set once at `git worktree add` and never
// rewritten by a commit, so protecting them cannot regress the commit path.
var gitProtectedLeaves = []string{"config", "config.worktree", "hooks", "commondir", "gitdir"}

// ClassifyWorkspace resolves cwd's git layout structurally (reading .git entries
// directly; it never forks the git binary) into a GitLayout. Optional ceilings
// apply git's GIT_CEILING_DIRECTORIES boundary: the upward search stops before a
// ceiling directory, so a workspace nested inside another repository is classified
// as its own non-Git root; a .git entry at cwd itself is still found before any
// ceiling is consulted. It returns an error only on an unreadable or
// unrecognized .git pointer shape — a fail-closed signal the resolver turns into a
// refusal rather than guessing a grant set.
func ClassifyWorkspace(cwd string, ceilings []string) (GitLayout, error) {
	cwd = identifier.ResolveClean(cwd)

	holder, isDir, ok := findGitEntry(cwd, ceilings)
	if !ok {
		return GitLayout{Kind: NonGit, WorktreeRoot: cwd}, nil
	}
	entry := filepath.Join(holder, ".git")

	if isDir {
		// Resolve a symlinked .git to its real target so protected surfaces point
		// at the real config/hooks (not the symlink) — otherwise a subtractive
		// backend would deny the symlink while the real config sits writable.
		gitDir := identifier.ResolveClean(entry)
		layout := newLayout(MainCheckout, holder, gitDir, gitDir)
		// A symlinked .git entry is itself a redirection surface: repointing it
		// swaps in an attacker-controlled git dir. Protect the symlink from writes.
		// (A real .git DIRECTORY must stay writable — its metadata lives inside.)
		if isSymlink(entry) {
			layout.ProtectedPaths = appendUnique(layout.ProtectedPaths, entry)
		}
		return withIncludeProtections(layout)
	}

	// .git is a pointer file: "gitdir: <path>". The entry is workspace-controlled,
	// so it is read through the guard that refuses a FIFO, a device, a pseudo
	// stream, or a file larger than any pointer instead of blocking or over-reading.
	content, err := identifier.ReadGitPointerFile(entry)
	if err != nil {
		return GitLayout{}, fmt.Errorf("reading .git pointer at %s: %w", holder, err)
	}
	pointer, ok := identifier.ParseGitdirPointer(string(content))
	if !ok {
		return GitLayout{}, fmt.Errorf("unrecognized .git pointer at %s", holder)
	}
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(holder, pointer)
	}
	gitDir := identifier.ResolveClean(pointer)

	var layout GitLayout
	switch {
	case filepath.Base(filepath.Dir(gitDir)) == "worktrees":
		// <main>/.git/worktrees/<id> → common dir is <main>/.git.
		commonDir := filepath.Dir(filepath.Dir(gitDir))
		layout = newLayout(LinkedWorktree, holder, gitDir, commonDir)
	case gitDirUnderModules(gitDir):
		// <super>/.git/modules/<name> → the submodule's git dir is its own common
		// dir. The <name> segment is the submodule's path in the superproject and
		// can itself contain directories (a submodule added at "libs/foo" →
		// ".git/modules/libs/foo"), so the immediate parent of the git dir is not
		// necessarily "modules"; detect the ".git/modules" segment anywhere.
		layout = newLayout(Submodule, holder, gitDir, gitDir)
	default:
		return GitLayout{}, fmt.Errorf("unrecognized .git pointer shape %q at %s", gitDir, holder)
	}
	// The .git pointer file itself lives inside the writable worktree; rewriting
	// it ("gitdir: ./evil") redirects git to an attacker-planted dir. Protect it.
	layout.ProtectedPaths = appendUnique(layout.ProtectedPaths, entry)
	return withIncludeProtections(layout)
}

// gitDirUnderModules reports whether gitDir lies under a ".git/modules" segment
// — i.e. it is a submodule's git dir. A submodule at superproject path "libs/foo"
// resolves to "<super>/.git/modules/libs/foo", and a submodule-of-a-submodule to
// "<super>/.git/modules/<outer>/modules/<inner>", so the immediate parent of the
// git dir is not reliably "modules"; the ".git" + "modules" component pair may
// appear at any depth. Detect that pair anywhere rather than checking only the
// immediate parent.
func gitDirUnderModules(gitDir string) bool {
	parts := strings.Split(gitDir, string(filepath.Separator))
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == ".git" && parts[i+1] == "modules" {
			return true
		}
	}
	return false
}

// isSymlink reports whether path is a symbolic link (without following it).
func isSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

// findGitEntry walks up from cwd to the nearest directory containing a ".git"
// entry, stopping before any ceiling directory and returning that directory,
// whether the entry is a directory (vs a pointer file), and ok=false if none is
// found before a ceiling or the filesystem root.
func findGitEntry(cwd string, ceilings []string) (holder string, isDir, ok bool) {
	dir := filepath.Clean(cwd)
	ceiling := make(map[string]struct{}, len(ceilings))
	for _, c := range ceilings {
		if c != "" {
			ceiling[identifier.ResolveClean(c)] = struct{}{}
		}
	}
	for {
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			// A symlinked .git is followed via Stat to learn dir-vs-file.
			if info.Mode()&fs.ModeSymlink != 0 {
				if st, serr := os.Stat(filepath.Join(dir, ".git")); serr == nil {
					return dir, st.IsDir(), true
				}
			}
			return dir, info.IsDir(), true
		}
		// A .git entry in the starting directory is still found when that
		// directory is itself a ceiling; a ceiling is never entered from below.
		if _, stop := ceiling[dir]; stop {
			return "", false, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, false
		}
		if _, stop := ceiling[parent]; stop {
			return "", false, false
		}
		dir = parent
	}
}

// newLayout builds a GitLayout for a resolved (kind, worktreeRoot, gitDir,
// commonDir), computing the writable, protected, and read-grant sets.
func newLayout(kind WorkspaceKind, worktreeRoot, gitDir, commonDir string) GitLayout {
	l := GitLayout{
		Kind:         kind,
		WorktreeRoot: identifier.ResolveClean(worktreeRoot),
		GitDir:       gitDir,
		CommonDir:    commonDir,
	}

	// Writable metadata lives in the common dir (shared objects/refs/packed-refs/
	// logs). A commit writes lockfiles (packed-refs.lock) and loose refs UNDER
	// these leaves, so granting the leaf dirs suffices for the common dir; its
	// config/hooks stay protected (re-bound read-only over these grants).
	for _, leaf := range gitWritableLeaves {
		l.WritablePaths = appendUnique(l.WritablePaths, filepath.Join(commonDir, leaf))
	}
	// For a linked worktree the per-worktree dir is granted WHOLE: a commit writes
	// files DIRECTLY in it (index.lock beside index, COMMIT_EDITMSG, ORIG_HEAD,
	// HEAD, MERGE_MSG) — grants on individual leaves like `index` leave the sibling
	// `index.lock` on a read-only parent (the vmm6 failure). Its config.worktree +
	// config + hooks stay in ProtectedPaths and are re-bound read-only ON TOP of
	// this grant, mirroring ControlPolicy's writable-registry treatment.
	if gitDir != commonDir {
		l.WritablePaths = appendUnique(l.WritablePaths, gitDir)
	}

	// Protected config + hook surfaces on the common dir and the per-worktree dir,
	// each INCLUDING its worktrees/<id>/config.worktree (a per-worktree config can
	// carry core.hooksPath; a main checkout that owns linked worktrees must protect
	// those too, or a redirect planted there persists into a later unsandboxed op).
	for _, p := range gitDirProtectedSurfaces(commonDir) {
		l.ProtectedPaths = appendUnique(l.ProtectedPaths, p)
	}
	if gitDir != commonDir {
		for _, p := range gitDirProtectedSurfaces(gitDir) {
			l.ProtectedPaths = appendUnique(l.ProtectedPaths, p)
		}
	}
	// Submodule config/hook surfaces of nested modules (protect .git/modules/*/config).
	// A submodule's in-worktree .git pointer is protected only when it lives in the
	// active worktree: a linked lane's common dir also names submodules initialized
	// in the main checkout, and protecting those external pointers would mount a
	// host file the lane's policy never granted. A linked worktree also has its own
	// worktrees/<id>/modules, which its whole-git-dir writable grant covers, so scan
	// that tree too.
	moduleRoots := []string{commonDir}
	// The common dir is bound writable as a whole for linked worktrees, and a
	// main checkout's .git sits inside its writable worktree root, so every
	// linked worktree's module store under worktrees/<id> is writable too.
	moduleRoots = append(moduleRoots, worktreeGitDirs(commonDir)...)
	for _, root := range moduleRoots {
		for _, mp := range moduleConfigProtections(root) {
			if filepath.Base(mp) == ".git" && !isUnderAnyRoot(mp, []string{l.WorktreeRoot}) {
				continue
			}
			l.ProtectedPaths = appendUnique(l.ProtectedPaths, mp)
		}
	}

	// A git dir outside the worktree (linked worktree / submodule) must be
	// read-granted so git can read its common config/objects from the worktree.
	if kind == LinkedWorktree || kind == Submodule {
		l.ReadGrantPaths = appendUnique(l.ReadGrantPaths, commonDir)
	}

	// A protected surface must never be reachable through a writable grant, or a
	// write would slip past the config/hook denial. gitWritableLeaves and
	// gitProtectedLeaves are disjoint sibling names, so this holds by construction;
	// the classifier keeps the sets disjoint rather than relying on the caller.
	l.WritablePaths = removeProtectedFromWritable(l.WritablePaths, l.ProtectedPaths)
	return l
}

// gitDirProtectedSurfaces returns the write-denied surfaces of a single git dir:
// its own gitProtectedLeaves, plus the same set for each worktrees/<id>/
// directory (config.worktree can carry core.hooksPath; commondir redirects the
// common dir). Paths are listed whether or not they exist yet.
func gitDirProtectedSurfaces(gitDir string) []string {
	out := make([]string, 0, len(gitProtectedLeaves)+2)
	for _, leaf := range gitProtectedLeaves {
		out = append(out, filepath.Join(gitDir, leaf))
	}
	for _, wtDir := range worktreeGitDirs(gitDir) {
		for _, leaf := range gitProtectedLeaves {
			out = append(out, filepath.Join(wtDir, leaf))
		}
	}
	return out
}

// worktreeGitDirs returns the per-worktree git dirs registered under
// <gitDir>/worktrees, shared by config-surface protection and module scanning.
func worktreeGitDirs(gitDir string) []string {
	worktreesRoot := filepath.Join(gitDir, "worktrees")
	entries, err := os.ReadDir(worktreesRoot)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(worktreesRoot, e.Name()))
		}
	}
	return dirs
}

// moduleConfigProtections walks <commonDir>/modules (if present) and returns the
// config + hook surfaces of every nested submodule git dir, plus each submodule's
// in-worktree .git pointer. It prunes a registered git dir's content subtrees
// (objects/refs/logs/worktrees), which never hold config surfaces; under modules/
// those names are also legal submodule path components, so the prune is gated on
// the protected config registry, not on the name.
func moduleConfigProtections(commonDir string) []string {
	modulesRoot := filepath.Join(commonDir, "modules")
	info, err := os.Stat(modulesRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []string
	registered := registeredModuleGitDirs(commonDir)
	// A submodule git dir is any directory under modules/ that holds a "config"
	// file; protect its full surface set (incl. its own per-worktree configs).
	_ = gitWalkDir(modulesRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip unreadable entries; never abort the walk
		}
		if d.IsDir() {
			switch d.Name() {
			case "objects", "refs", "logs":
				if isGitDir(filepath.Dir(path)) {
					return fs.SkipDir
				}
			case "worktrees":
				parent := filepath.Dir(path)
				// A registered name may be only a path prefix whose git dir
				// was never created, so prune its storage dirs only when
				// the parent really is a git dir.
				if registered[parent] && isGitDir(parent) {
					return fs.SkipDir
				}
			}
			return nil
		}
		if d.Name() == "config" && isGitDir(filepath.Dir(path)) {
			gitDir := filepath.Dir(path)
			out = append(out, gitDirProtectedSurfaces(gitDir)...)
			out = append(out, submoduleWorktreeGitPointer(gitDir)...)
		}
		return nil
	})
	return out
}

// isGitDir reports whether dir is an existing git dir: it holds non-directory
// config and HEAD files. A registered name may be only a path prefix, and a
// deinitialized submodule may leave a loose refs/heads/config; neither is a git
// dir.
func isGitDir(dir string) bool {
	for _, name := range []string{"config", "HEAD"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// registeredModuleGitDirs returns submodule git dirs registered in protected
// config: commonDir/config and, recursively, each registered submodule's config.
// A planted config must never make a real submodule path look like a content
// subtree, so only registered dirs are prune candidates.
func registeredModuleGitDirs(commonDir string) map[string]bool {
	out := map[string]bool{}
	var add func(gitDir string)
	add = func(gitDir string) {
		for _, name := range submoduleNames(filepath.Join(gitDir, "config")) {
			sub := filepath.Join(gitDir, "modules", name)
			if out[sub] {
				continue
			}
			out[sub] = true
			add(sub)
		}
	}
	add(commonDir)
	return out
}

// gitMetadataMaxBytes bounds a git metadata read. Real configs and submodule
// registries are tiny; a larger file is corrupt or hostile.
const gitMetadataMaxBytes = 1 << 20

// openGitMetadataFile resolves path and opens it as a regular file without
// blocking on a special file or reading a pseudo-filesystem stream.
func openGitMetadataFile(path string) (*os.File, error) {
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved
	} else if info, lerr := os.Lstat(path); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("open %q: %w", path, identifier.ErrNotRegularFile)
	}
	f, err := identifier.OpenRegularNoFollow(target)
	if err != nil {
		return nil, err
	}
	if identifier.FDOnPseudoMount(int(f.Fd())) {
		_ = f.Close()
		return nil, fmt.Errorf("open %q: %w", path, identifier.ErrNotRegularFile)
	}
	return f, nil
}

// readGitMetadataFile resolves path first, then reads only a regular file
// without blocking on special files or pseudo-filesystem streams, and bounds the
// bytes.
func readGitMetadataFile(path string) ([]byte, error) {
	f, err := openGitMetadataFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, gitMetadataMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > gitMetadataMaxBytes {
		return nil, fmt.Errorf("read %q: git metadata file exceeds %d bytes", path, gitMetadataMaxBytes)
	}
	return data, nil
}

func submoduleNames(path string) []string {
	data, err := readGitMetadataFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for raw := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		end := strings.Index(line, "]")
		if end < 0 {
			continue
		}
		if name, ok := submoduleSectionName(line[:end+1]); ok {
			out = append(out, name)
		}
	}
	return out
}

func submoduleSectionName(header string) (string, bool) {
	h := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(header), "["), "]"))
	const section = "submodule"
	if len(h) <= len(section) || !strings.EqualFold(h[:len(section)], section) {
		return "", false
	}
	rest := strings.TrimSpace(h[len(section):])
	if !strings.HasPrefix(rest, "\"") {
		return "", false
	}
	return quotedConfigValue(rest)
}

// submoduleWorktreeGitPointer returns the in-worktree .git entry of the
// submodule whose git dir is gitDir. The protected config's core.worktree names
// the worktree, and that .git file is a git-dir redirect surface, so it must be
// write-denied like the classified workspace's own pointer. A .git DIRECTORY is
// a real git dir, not a redirect, and is left alone.
func submoduleWorktreeGitPointer(gitDir string) []string {
	data, err := readGitMetadataFile(filepath.Join(gitDir, "config"))
	if err != nil {
		return nil //nolint:nilerr // an unreadable config has no worktree to protect
	}
	worktree := parseCoreWorktree(string(data))
	if parseWorktreeConfigEnabled(string(data)) {
		if extra, err := readGitMetadataFile(filepath.Join(gitDir, "config.worktree")); err == nil {
			if wt := parseCoreWorktree(string(extra)); wt != "" {
				worktree = wt
			}
		}
	}
	if worktree == "" {
		return nil
	}
	if !filepath.IsAbs(worktree) {
		worktree = filepath.Join(gitDir, worktree)
	}
	pointer := filepath.Join(identifier.ResolveClean(worktree), ".git")
	content, err := identifier.ReadGitPointerFile(pointer)
	if err != nil {
		return nil
	}
	target, ok := identifier.ParseGitdirPointer(string(content))
	if !ok {
		return nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(pointer), target)
	}
	if identifier.ResolveClean(target) != identifier.ResolveClean(gitDir) {
		return nil
	}
	return []string{pointer}
}

// gitConfigIncludeMaxDepth bounds recursion through chained config includes so a
// cyclic or pathological include graph cannot loop forever. Ten levels is far
// beyond any real git config's include nesting.
const gitConfigIncludeMaxDepth = 10

// withIncludeProtections closes the git-config include bypass. A protected config
// file (write-denied) can `include.path` / `includeIf.*.path` another file, and
// git reads that included file's directives too — so if it lives inside a writable
// root the model could write core.hooksPath into it and persist a hook past the
// sandbox. This reads each protected config surface, resolves its include targets
// (recursively, bounded), and write-protects any target that lands within a
// writable region (the worktree content root or the writable git-metadata paths).
// An include whose target cannot be resolved to a concrete file yet could reach a
// writable region (a glob path) fails closed with an error the resolver turns into
// a *RefusalError. Residual: `~`-anchored includes resolve into a home directory,
// which is never a writable root, so they are not followed.
func withIncludeProtections(l GitLayout) (GitLayout, error) {
	writable := append([]string{l.WorktreeRoot}, l.WritablePaths...)
	seen := map[string]bool{}
	var extra []string
	for _, p := range l.ProtectedPaths {
		if base := filepath.Base(p); base != "config" && base != "config.worktree" {
			continue // only config files carry include directives (skip hooks dir, .git pointer)
		}
		found, err := scanConfigIncludes(p, writable, seen, 0)
		if err != nil {
			return GitLayout{}, err
		}
		extra = append(extra, found...)
	}
	for _, e := range extra {
		l.ProtectedPaths = appendUnique(l.ProtectedPaths, e)
	}
	// Adding include targets can, in pathological cases, overlap a writable git-
	// metadata path; keep the two sets disjoint.
	l.WritablePaths = removeProtectedFromWritable(l.WritablePaths, l.ProtectedPaths)
	return l, nil
}

// scanConfigIncludes reads one git config file, resolves its include targets,
// returns those that land within a writable region, and recurses into every
// resolvable target (a non-writable include can itself include a writable file).
// A missing/unreadable file has no includes to follow. A glob include path that
// could reach a writable region is unresolvable → error (fail closed).
func scanConfigIncludes(configFile string, writable []string, seen map[string]bool, depth int) ([]string, error) {
	if depth > gitConfigIncludeMaxDepth {
		return nil, fmt.Errorf("git config include chain exceeds depth %d at %s", gitConfigIncludeMaxDepth, configFile)
	}
	if seen[configFile] {
		return nil, nil
	}
	seen[configFile] = true

	f, err := openGitMetadataFile(configFile)
	if err != nil {
		return nil, nil //nolint:nilerr // a not-yet-created/unreadable config has no includes to follow
	}
	defer func() { _ = f.Close() }()
	paths, err := parseIncludePathsStream(f)
	if err != nil {
		return nil, err
	}
	configDir := filepath.Dir(configFile)

	var out []string
	for _, v := range paths {
		if strings.HasPrefix(v, "~") {
			continue // home-relative; a home directory is never a writable root
		}
		if strings.ContainsAny(v, "*?[") {
			if globCouldReachWritable(v, configDir, writable) {
				return nil, fmt.Errorf("git config %s has include path %q that could resolve into a writable root and cannot be evaluated safely", configFile, v)
			}
			continue // glob confined to a non-writable area
		}
		target := v
		if !filepath.IsAbs(target) {
			target = filepath.Join(configDir, target)
		}
		target = filepath.Clean(target)
		if isUnderAnyRoot(target, writable) {
			out = append(out, target)
		}
		sub, err := scanConfigIncludes(target, writable, seen, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	return out, nil
}

// parseIncludePathsStream reads include directives from r with bounded memory,
// so a config larger than gitMetadataMaxBytes still contributes its includes.
func parseIncludePathsStream(r io.Reader) ([]string, error) {
	var paths []string
	inInclude := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), gitMetadataMaxBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			end := strings.Index(line, "]")
			if end < 0 {
				inInclude = isIncludeSectionHeader(line)
				continue
			}
			inInclude = isIncludeSectionHeader(line[:end+1])
			if rest := strings.TrimSpace(line[end+1:]); inInclude && rest != "" {
				if p := includePathValue(rest); p != "" {
					paths = append(paths, p)
				}
			}
			continue
		}
		if !inInclude {
			continue
		}
		if p := includePathValue(line); p != "" {
			paths = append(paths, p)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return paths, nil
}

// isIncludeSectionHeader reports whether a "[section ...]" header names the
// include or includeIf section (case-insensitive, matching git).
func isIncludeSectionHeader(header string) bool {
	h := configSectionName(header)
	return strings.EqualFold(h, "include") || strings.EqualFold(h, "includeIf")
}

// configSectionName returns the section name of a "[section ...]" header,
// dropping a subsection and any trailing syntax.
func configSectionName(header string) string {
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(header), "["), "]")
	h = strings.TrimSpace(h)
	if i := strings.IndexAny(h, " \t\""); i >= 0 {
		h = h[:i]
	}
	return h
}

// configValueInSection returns the value of key in the named git config
// section, or "" when the section or key is absent.
func configValueInSection(text, section, key string) string {
	inSection := false
	var value string
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			end := strings.Index(line, "]")
			inSection = end >= 0 && strings.EqualFold(configSectionName(line[:end+1]), section)
			continue
		}
		if !inSection {
			continue
		}
		if v := configValueForKey(line, key); v != "" {
			value = v
		}
	}
	return value
}

// parseWorktreeConfigEnabled reports whether Git reads config.worktree.
func parseWorktreeConfigEnabled(text string) bool {
	v := configValueInSection(text, "extensions", "worktreeConfig")
	return v != "" && parseGitConfigBool(v)
}

func parseGitConfigBool(v string) bool {
	if b, err := strconv.ParseBool(v); err == nil {
		return b
	}
	switch strings.ToLower(v) {
	case "yes", "on":
		return true
	case "no", "off":
		return false
	}
	n, err := strconv.Atoi(v)
	return err == nil && n != 0
}

// parseCoreWorktree extracts core.worktree from a protected submodule config.
// Empty means unset, in which case git uses its default worktree.
func parseCoreWorktree(text string) string {
	return configValueInSection(text, "core", "worktree")
}

// includePathValue returns the path value of a "path = <value>" config line
// (empty if the line is not a path key).
func includePathValue(line string) string {
	return configValueForKey(line, "path")
}

// configValueForKey returns key's value from a "key = value" config line,
// stripping surrounding double quotes or an inline # or ; comment.
func configValueForKey(line, key string) string {
	k, value, found := strings.Cut(line, "=")
	if !found {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(k), key) {
		return ""
	}
	val := strings.TrimSpace(value)
	if len(val) >= 2 && val[0] == '"' {
		if parsed, ok := quotedConfigValue(val); ok {
			return parsed
		}
		return ""
	}
	if c := strings.IndexAny(val, "#;"); c >= 0 {
		val = strings.TrimSpace(val[:c])
	}
	return val
}

// quotedConfigValue returns the first complete double-quoted git-config
// value. Git permits escaped quotes and backslashes in a quoted value; scanning
// the closing quote rather than using strings.Index prevents an escaped quote in
// a value from truncating it and bypassing protection.
func quotedConfigValue(value string) (string, bool) {
	var out strings.Builder
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '"':
			return out.String(), true
		case '\\':
			i++
			if i == len(value) {
				return "", false
			}
			switch value[i] {
			case '"', '\\':
				out.WriteByte(value[i])
			case 'n':
				out.WriteByte('\n')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			default:
				return "", false
			}
		default:
			out.WriteByte(value[i])
		}
	}
	return "", false
}

// globCouldReachWritable reports whether a glob include path might match a file
// inside a writable region. It resolves the literal directory prefix before the
// first glob metacharacter and refuses (returns true) when that base directory
// is under a writable region OR a writable region is under it — either way a
// match could land somewhere writable. A glob confined to a clearly non-writable
// area (e.g. /etc/gitconfig.d/*.conf) returns false.
func globCouldReachWritable(v, configDir string, writable []string) bool {
	prefix := v
	if i := strings.IndexAny(v, "*?["); i >= 0 {
		prefix = v[:i]
	}
	dir := prefix
	if !strings.HasSuffix(prefix, "/") {
		dir = filepath.Dir(prefix)
	}
	switch {
	case dir == "" || dir == ".":
		dir = configDir
	case !filepath.IsAbs(dir):
		dir = filepath.Join(configDir, dir)
	}
	dir = filepath.Clean(dir)
	for _, w := range writable {
		if dir == w || identifier.PathUnder(dir, w) || identifier.PathUnder(w, dir) {
			return true
		}
	}
	return false
}

func appendUnique(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// removeProtectedFromWritable drops any writable entry that equals or nests under
// a protected path — a defense-in-depth guard keeping the two sets disjoint even
// if the leaf constants were ever changed to overlap.
func removeProtectedFromWritable(writable, protected []string) []string {
	out := writable[:0:0]
	for _, w := range writable {
		blocked := false
		for _, p := range protected {
			if w == p || identifier.PathUnder(w, p) {
				blocked = true
				break
			}
		}
		if !blocked {
			out = append(out, w)
		}
	}
	return out
}

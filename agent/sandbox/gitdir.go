package sandbox

import (
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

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
	// rr-cache, rooted at the common dir, and this worktree's git dir when it
	// lies outside the worktree or is not the common dir.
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

	// OutsideRefused reports that the git dir or common dir lies outside the
	// worktree and did not prove it belongs to it (acceptOutsideGitDir), so the
	// layout grants nothing outside the worktree.
	OutsideRefused bool

	// pointer is the path a .git pointer file or link names, as written and joined
	// to the worktree root; for a .git directory, that directory.
	pointer string

	// links records the links git reads this repository through: a worktree
	// root's .git, and each one inside a writable root on the way to a pointer,
	// config or included file. Each spawn and derived policy holds a link to
	// this record (gitLink.intact). No grant or mount goes through a link.
	links []gitLink

	// otherConfigs are the places the linked config files of other linked
	// worktrees lead through and to. The file tools write none of them. A
	// Seatbelt profile denies them as it finds them (linkedWorktreeConfigs), so
	// there ProtectedPaths has none; bubblewrap mounts those listed there too.
	otherConfigs []string

	// narrowedFrom is the repository's worktree root when WorktreeRoot is only a
	// folder inside it (narrowedTo), or "".
	narrowedFrom string
}

// narrowedTo returns the layout of a session in folder, inside a repository whose
// worktree root cannot be granted: folder is the only content root, and the git
// data stays granted as a main checkout's, so files under folder can be committed.
// Restricted mode gets no git data. It would hide the repository's other files,
// which git would then record as deleted. Neither does a git dir of another kind.
// It returns l itself when folder is in the git dir, or holds the git dir, a link
// on the way to it or a protected file that would lose its protection. The
// same folders are refused on both systems.
// It also returns l where the git data would stay granted in a repository at /tmp:
// bubblewrap's private /tmp hides that repository's other files from git.
func (l GitLayout) narrowedTo(folder string, mode Mode) GitLayout {
	gitDirs := []string{l.GitDir, l.CommonDir}
	holds := func(path string) bool { return rootAround([]string{folder}, path, false) != "" }
	if folder == l.WorktreeRoot || rootAround(gitDirs, folder, false) != "" || slices.ContainsFunc(append(gitDirs, l.pointer), holds) {
		return l
	}
	if mode == ModeRestricted || l.Kind != MainCheckout || l.OutsideRefused {
		if slices.ContainsFunc(l.ProtectedPaths, holds) {
			return l
		}
		return GitLayout{Kind: NonGit, WorktreeRoot: folder, narrowedFrom: l.WorktreeRoot}
	}
	if l.WorktreeRoot == "/tmp" {
		return l
	}
	narrowed := newLayout(l.Kind, folder, l.GitDir, l.CommonDir)
	narrowed.ProtectedPaths = dedupeRoots(slices.Concat(narrowed.ProtectedPaths, l.ProtectedPaths))
	narrowed.links, narrowed.otherConfigs = l.links, l.otherConfigs
	narrowed.narrowedFrom = l.WorktreeRoot
	return narrowed
}

// pointerLinked reports that the path in the .git pointer file goes through a
// link, which acceptOutsideGitDir refuses for a git dir outside.
func (l GitLayout) pointerLinked() bool {
	return l.Kind != MainCheckout && l.pointer != l.GitDir
}

// gitLink is a link git reads the repository through: its place, its target as
// written, and the canonical place it leads to. gitDir marks a .git that is a
// link to a git directory.
type gitLink struct {
	entry, target, place string
	gitDir               bool
}

// intact reports whether the link still has the recorded target and leads to
// its recorded place, a git directory still being there.
func (g gitLink) intact() bool {
	target, err := os.Readlink(g.entry)
	return err == nil && target == g.target && physicalLanding(g.entry) == g.place && (!g.gitDir || isRealDir(g.place))
}

// sameAs reports whether g and other are the same link leading to one place.
func (g gitLink) sameAs(other gitLink) bool {
	return g.target == other.target && g.place == other.place
}

// changedGitLinkRefusal is the refusal of a sandbox where a link git reads the
// repository through is no longer the one the policy was built from.
func changedGitLinkRefusal(rp ResolvedPolicy, link gitLink) error {
	return rp.refuse(RefusalDefinitive,
		fmt.Sprintf("%s is no longer the symbolic link to %s (at %s) that this session's sandbox was built from; commands run again once that link is restored",
			link.entry, link.target, link.place))
}

// protectReadThrough protects paths, which git reads the repository through, and
// records those that are links. A protected surface that is a link to a folder
// (.git/hooks) has that folder protected as well.
func (l *GitLayout) protectReadThrough(paths []string) {
	surfaces, known := slices.Clone(l.ProtectedPaths), len(l.links)
	for _, p := range paths {
		l.ProtectedPaths = appendUnique(l.ProtectedPaths, p)
	}
	l.recordLinks(paths)
	for _, link := range l.links[known:] {
		if slices.Contains(surfaces, link.entry) && isRealDir(link.place) {
			l.ProtectedPaths = appendUnique(l.ProtectedPaths, link.place)
		}
	}
}

// recordLinks records those of paths that are links.
func (l *GitLayout) recordLinks(paths []string) {
	for _, p := range paths {
		if target, err := os.Readlink(p); err == nil && l.linkAt(p) == (gitLink{}) {
			l.links = append(l.links, gitLink{entry: p, target: target, place: physicalLanding(p)})
		}
	}
}

// linkAt returns the recorded link at path, or the zero gitLink.
func (l GitLayout) linkAt(path string) gitLink {
	for _, g := range l.links {
		if g.entry == path {
			return g
		}
	}
	return gitLink{}
}

// mountedSurfaces returns the protected paths that get a mount of their own: all
// but the recorded links, which each spawn checks.
func (l GitLayout) mountedSurfaces() []string {
	return slices.DeleteFunc(slices.Clone(l.ProtectedPaths), func(p string) bool { return l.linkAt(p) != gitLink{} })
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
// plus commondir, the redirect file a linked-worktree git dir carries: it names
// the shared common dir git reads config from, core.hooksPath included. It is set once
// at `git worktree add` and never rewritten by a commit, so protecting it cannot
// regress the commit path. newLayout protects an entry's other redirect file,
// gitdir (the worktree back-pointer), which git reads nowhere else.
var gitProtectedLeaves = []string{"config", "config.worktree", "hooks", "commondir"}

// worktreeConfigLeaves are the config files of a linked worktree's entry
// (<common>/worktrees/<id>) that stay write-denied for every worktree.
var worktreeConfigLeaves = []string{"config.worktree", "config"}

// ClassifyWorkspace is classifyWorkspaceLayout plus the protections git's
// include.path directives add, which read the repository's config files. A caller
// that needs only a directory's worktree identity uses classifyWorkspaceLayout.
func ClassifyWorkspace(cwd string, ceilings []string) (GitLayout, error) {
	return classifyWorkspace(cwd, ceilings, nil)
}

func classifyWorkspace(cwd string, ceilings, extraWritable []string) (GitLayout, error) {
	layout, err := classifyWorkspaceLayout(cwd, ceilings)
	if err != nil || layout.Kind == NonGit {
		return layout, err
	}
	return withIncludeProtections(layout, extraWritable...)
}

// classifyWorkspaceLayout resolves cwd's git layout structurally from its .git
// entry alone (reading .git entries directly; it never forks the git binary and
// opens a config file only to read core.worktree, through a reader that refuses
// a FIFO or a device) into a GitLayout. Optional ceilings apply git's
// GIT_CEILING_DIRECTORIES boundary: the upward search stops before a ceiling
// directory, so a workspace nested inside another repository is classified as
// its own non-Git root; a .git entry at cwd itself is still found before any
// ceiling is consulted. It returns an error only on an unreadable or
// unrecognized .git pointer shape — a fail-closed signal the resolver turns
// into a refusal rather than guessing a grant set.
func classifyWorkspaceLayout(cwd string, ceilings []string) (GitLayout, error) {
	cwd = resolvedPlace(cwd)

	holder, isDir, ok := findGitEntry(cwd, ceilings)
	if !ok {
		return GitLayout{Kind: NonGit, WorktreeRoot: cwd}, nil
	}
	entry := filepath.Join(holder, ".git")

	if isDir {
		target, err := os.Readlink(entry)
		linked := err == nil
		pointer := entry
		if linked {
			pointer = filepath.Clean(joinedTo(holder, target))
		}
		// Resolve a symlinked .git to its real target so protected surfaces point
		// at the real config/hooks (not the symlink) — otherwise a subtractive
		// backend would deny the symlink while the real config sits writable.
		gitDir := identifier.ResolveClean(entry)
		layout := newLayout(MainCheckout, holder, gitDir, gitDir)
		layout.pointer = pointer
		if !acceptOutsideGitDir(layout, pointer) {
			layout = withoutOutsideGrants(layout)
		}
		// A symlinked .git entry is itself a redirection surface: repointing it
		// swaps in an attacker-controlled git dir. Protect the symlink from writes.
		// (A real .git DIRECTORY must stay writable — its metadata lives inside.)
		if linked {
			layout.protectReadThrough([]string{entry})
			for i := range layout.links {
				layout.links[i].gitDir = true
			}
		}
		return layout, nil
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
	pointer = filepath.Clean(joinedTo(holder, pointer))
	gitDir := resolvedPlace(pointer)

	// A git dir under a ".git/modules" segment is a submodule's, its own common
	// dir. The <name> segment is the submodule's path in the superproject and
	// can itself contain directories, so the ".git/modules" pair is detected
	// anywhere. A git dir under "worktrees" is a linked worktree's entry,
	// <main>/.git/worktrees/<id>, whose common dir is <main>/.git. A git dir
	// matching both is tried as both, the submodule first: its grant is
	// narrower.
	var shapes []GitLayout
	if gitDirUnderModules(gitDir) {
		shapes = append(shapes, newLayout(Submodule, holder, gitDir, gitDir))
	}
	if filepath.Base(filepath.Dir(gitDir)) == "worktrees" {
		shapes = append(shapes, newLayout(LinkedWorktree, holder, gitDir, filepath.Dir(filepath.Dir(gitDir))))
	}
	if len(shapes) == 0 {
		return GitLayout{}, fmt.Errorf("unrecognized .git pointer shape %q at %s", gitDir, holder)
	}
	layout := withoutOutsideGrants(shapes[0])
	for _, shape := range shapes {
		if acceptOutsideGitDir(shape, pointer) {
			layout = shape
			break
		}
	}
	// The .git pointer file itself lives inside the writable worktree; rewriting
	// it ("gitdir: ./evil") redirects git to an attacker-planted dir. Protect it.
	// So is every link in its place, and the file they lead to.
	layout.protectReadThrough(physicalPlaces(entry))
	layout.pointer = pointer
	return layout, nil
}

// gitConfigMaxBytes caps a git config, include or pointer file classification
// reads. A real one is a few kilobytes.
const gitConfigMaxBytes = 1 << 20

// acceptOutsideGitDir reports whether a layout's git dir and common dir may be
// granted. One inside the worktree always may. One outside must prove it belongs
// to this worktree:
//
//   - the pointer, or the link's target, as written and joined to the worktree
//     root, reaches the git dir with no symlink on the way;
//   - the common dir holds HEAD, objects and refs;
//   - the git dir names this worktree, in whatever letter case the volume takes
//     for it: a linked worktree's <gitdir>/gitdir is this worktree's .git, and
//     the core.worktree (config.worktree, else config) of a submodule or a
//     linked .git's git dir is this worktree.
func acceptOutsideGitDir(l GitLayout, pointer string) bool {
	if identifier.PathUnder(l.GitDir, l.WorktreeRoot) && identifier.PathUnder(l.CommonDir, l.WorktreeRoot) {
		return true
	}
	if pointer != l.GitDir {
		return false
	}
	for _, name := range []string{"HEAD", "objects", "refs"} {
		if _, err := os.Lstat(filepath.Join(l.CommonDir, name)); err != nil {
			return false
		}
	}
	switch l.Kind {
	case LinkedWorktree:
		back, err := identifier.ReadRegularNoFollow(filepath.Join(l.GitDir, "gitdir"), gitConfigMaxBytes)
		// The entry names a .git by its own place, which can hold a link to the
		// pointer file.
		folder, name := filepath.Split(strings.TrimSpace(string(back)))
		return err == nil && samePlace(filepath.Join(resolveAgainst(l.GitDir, folder), name), filepath.Join(l.WorktreeRoot, ".git"))
	case Submodule, MainCheckout:
		for _, name := range []string{"config.worktree", "config"} {
			data, err := identifier.ReadRegularNoFollow(filepath.Join(l.GitDir, name), gitConfigMaxBytes)
			if err != nil {
				continue
			}
			if worktree, ok := coreWorktree(string(data)); ok {
				return samePlace(resolveAgainst(l.GitDir, worktree), l.WorktreeRoot)
			}
		}
	}
	return false
}

// joinedTo returns p, joined to dir when relative.
func joinedTo(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

// samePlace reports whether canonical paths a and b are one place as the
// filesystem spells it (onDiskSpelling). A path that now runs through a link is
// not the place the link leads to.
func samePlace(a, b string) bool {
	return a == b || onDiskSpelling(a) == onDiskSpelling(b)
}

// resolveAgainst resolves p against dir when relative, through its symlinks.
func resolveAgainst(dir, p string) string {
	if p == "" {
		return ""
	}
	return resolvedPlace(joinedTo(dir, p))
}

// resolvedPlace returns p resolved through its symlinks, or for a p that does not
// exist yet, where creating it would put it.
func resolvedPlace(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	landing, _ := walkPhysical(p, nil)
	return landing
}

// coreWorktree returns the core.worktree value of git config text, the last
// assignment winning as in git.
func coreWorktree(text string) (string, bool) {
	value, found, inCore := "", false, false
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			end := strings.Index(line, "]")
			inCore = end > 0 && strings.EqualFold(strings.TrimSpace(line[1:end]), "core")
			continue
		}
		key, v, ok := strings.Cut(line, "=")
		if inCore && ok && strings.EqualFold(strings.TrimSpace(key), "worktree") {
			value, found = strings.Trim(strings.TrimSpace(v), `"`), true
		}
	}
	return value, found
}

// withoutOutsideGrants drops every grant a layout makes outside its worktree:
// the read grants and the writable metadata there. Protected surfaces stay
// listed; outside every writable root they are neither created nor bound.
func withoutOutsideGrants(l GitLayout) GitLayout {
	l.OutsideRefused = true
	l.ReadGrantPaths = nil
	var writable []string
	for _, w := range l.WritablePaths {
		if identifier.PathUnder(w, l.WorktreeRoot) {
			writable = append(writable, w)
		}
	}
	l.WritablePaths = writable
	return l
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
			ceiling[resolvedPlace(c)] = struct{}{}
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
		WorktreeRoot: resolvedPlace(worktreeRoot),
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
	// The worktree's own git dir is granted WHOLE when it lies outside the
	// worktree (a linked worktree's, a submodule's, a linked .git's): a commit
	// writes files DIRECTLY in it (index.lock beside index, COMMIT_EDITMSG,
	// ORIG_HEAD, HEAD, MERGE_MSG) — grants on individual leaves like `index` leave the sibling
	// `index.lock` on a read-only parent (the vmm6 failure). Its config.worktree +
	// config + hooks stay in ProtectedPaths and are re-bound read-only ON TOP of
	// this grant, mirroring ControlPolicy's writable-registry treatment.
	if gitDir != commonDir || !identifier.PathUnder(gitDir, l.WorktreeRoot) {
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
		l.ProtectedPaths = appendUnique(l.ProtectedPaths, filepath.Join(gitDir, "gitdir"))
	}
	// Submodule config/hook surfaces of nested modules (protect .git/modules/*/config).
	for _, mp := range moduleConfigProtections(commonDir) {
		l.ProtectedPaths = appendUnique(l.ProtectedPaths, mp)
	}

	// A git dir outside the worktree (linked worktree, submodule, linked .git)
	// must be read-granted so git can read its common config/objects from the
	// worktree.
	if kind != MainCheckout || !identifier.PathUnder(commonDir, l.WorktreeRoot) {
		l.ReadGrantPaths = appendUnique(l.ReadGrantPaths, commonDir)
	}

	// A protected surface must never be reachable through a writable grant, or a
	// write would slip past the config/hook denial. gitWritableLeaves and
	// gitProtectedLeaves are disjoint sibling names, so this holds by construction;
	// the classifier keeps the sets disjoint rather than relying on the caller.
	l.WritablePaths = removeProtectedFromWritable(l.WritablePaths, l.ProtectedPaths)
	return l
}

// pinnedPaths returns the workspace's .git entry, the resolved git directory it
// leads to, and the parent directories of both, deepest first within each chain.
// Seatbelt keeps them in place in every mode; what they contain stays as writable
// as the rest of the policy makes it. A submodule's git directory belongs to its
// superproject and is not listed.
func (l GitLayout) pinnedPaths() []string {
	if l.Kind == NonGit {
		return nil
	}
	starts := []string{filepath.Join(l.WorktreeRoot, ".git")}
	if l.Kind != Submodule {
		starts = append(starts, l.GitDir)
	}
	var out []string
	for _, start := range starts {
		for p := start; p != filepath.Dir(p); p = filepath.Dir(p) {
			out = appendUnique(out, p)
		}
	}
	return out
}

// gitDirProtectedSurfaces returns the config + hook surfaces of a single git dir
// that stay write-denied: its own config, config.worktree, and hooks, PLUS each
// per-worktree worktrees/<id>/config.worktree (and config), which can independently
// carry a core.hooksPath redirect. Paths are listed whether or not they exist yet
// (protecting a not-yet-created surface denies a plant).
func gitDirProtectedSurfaces(gitDir string) []string {
	out := make([]string, 0, len(gitProtectedLeaves)+2)
	for _, leaf := range gitProtectedLeaves {
		out = append(out, filepath.Join(gitDir, leaf))
	}
	worktreesRoot := worktreeRegistry(gitDir)
	entries, err := os.ReadDir(worktreesRoot)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() {
			wtDir := filepath.Join(worktreesRoot, e.Name())
			for _, leaf := range worktreeConfigLeaves {
				out = append(out, filepath.Join(wtDir, leaf))
			}
		}
	}
	return out
}

// worktreeRegistry returns where git keeps the entries of the worktrees linked
// to commonDir.
func worktreeRegistry(commonDir string) string { return filepath.Join(commonDir, "worktrees") }

// moduleConfigProtections walks <commonDir>/modules (if present) and returns the
// config + hook surfaces of every nested submodule git dir, so classifying a
// superproject protects its submodules' persistence vectors too. It prunes the
// large content subtrees (objects/refs/logs) — which never hold a config surface —
// so the walk is a config-surface scan, not a full object-store traversal.
func moduleConfigProtections(commonDir string) []string {
	modulesRoot := filepath.Join(commonDir, "modules")
	info, err := os.Stat(modulesRoot)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []string
	// A submodule git dir is any directory under modules/ that holds a "config"
	// file; protect its full surface set (incl. its own per-worktree configs).
	_ = filepath.WalkDir(modulesRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip unreadable entries; never abort the walk
		}
		if d.IsDir() {
			switch d.Name() {
			case "objects", "refs", "logs", "worktrees":
				return fs.SkipDir // no config surface here; worktrees handled per git dir
			}
			return nil
		}
		if d.Name() == "config" {
			out = append(out, gitDirProtectedSurfaces(filepath.Dir(path))...)
		}
		return nil
	})
	return out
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
// writable region (the worktree content root, the common dir or the writable
// git-metadata paths).
// An include whose target cannot be resolved to a concrete file yet could reach a
// writable region (a glob path) fails closed with an error the resolver turns into
// a *RefusalError.
func withIncludeProtections(l GitLayout, extraWritable ...string) (GitLayout, error) {
	writable := append([]string{l.WorktreeRoot}, l.WritablePaths...)
	if !l.OutsideRefused {
		// Bubblewrap binds the whole common dir (commonDirWriteGrant).
		writable = append(writable, l.CommonDir)
	}
	ownWritable := slices.Concat(writable, extraWritable)
	ownSeen, othersSeen := map[string]bool{}, map[string]bool{}
	inWritable := func(p string) bool { return isUnderAnyRoot(p, writable) }
	var own, others []string
	for _, p := range l.ProtectedPaths {
		if base := filepath.Base(p); base != "config" && base != "config.worktree" {
			continue // only config files carry include directives (skip hooks dir, .git pointer)
		}
		_, ofWorktree := worktreeConfigSurface(p)
		isOwn := !ofWorktree || filepath.Dir(p) == l.GitDir
		scanRoots, scanSeen := writable, othersSeen
		if isOwn {
			scanRoots, scanSeen = ownWritable, ownSeen
		}
		found, err := scanConfigIncludes(p, scanRoots, scanSeen, 0)
		if err != nil {
			return GitLayout{}, err
		}
		if isOwn {
			own = append(own, found...)
			continue
		}
		places := physicalPlaces(p)[1:]
		l.otherConfigs = append(l.otherConfigs, places...)
		others = append(others, slices.DeleteFunc(found, func(f string) bool { return slices.Contains(places, f) && !inWritable(f) })...)
	}
	l.protectReadThrough(slices.Concat(own, others))
	// A file the session's own git reads is protected as such.
	l.otherConfigs = slices.DeleteFunc(dedupeRoots(l.otherConfigs), func(p string) bool { return slices.Contains(own, p) })
	l.recordLinks(l.otherConfigs)
	// Adding include targets can, in pathological cases, overlap a writable git-
	// metadata path; keep the two sets disjoint.
	l.WritablePaths = removeProtectedFromWritable(l.WritablePaths, l.ProtectedPaths)
	return l, nil
}

// scanConfigIncludes reads one git config file, following links to it as git
// does, and recurses into every include target it names. For each file it returns
// where it leads and every link on the way when any of them is within a writable
// region, and its spelling when that is.
// configFile is as git spells it, not cleaned: a ".." after a link is the parent
// of where the link leads. A missing/unreadable file has no includes to follow. A
// glob include path that could reach a writable region is unresolvable → error
// (fail closed).
func scanConfigIncludes(configFile string, writable []string, seen map[string]bool, depth int) ([]string, error) {
	if depth > gitConfigIncludeMaxDepth {
		return nil, fmt.Errorf("git config include chain exceeds depth %d at %s", gitConfigIncludeMaxDepth, configFile)
	}
	// Every link on the way decides which file git reads, so each place counts.
	var out []string
	places, spelled := physicalPlaces(configFile), filepath.Clean(configFile)
	inWritable := func(p string) bool {
		return isUnderAnyRoot(p, writable) || isUnderAnyRoot(onDiskSpelling(p), writable)
	}
	if slices.ContainsFunc(places, inWritable) {
		landing := places[len(places)-1]
		for _, p := range places {
			if p == landing || inWritable(p) {
				out = append(out, p)
			}
		}
	}
	if inWritable(spelled) {
		out = append(out, spelled)
	}
	// Relative includes start from the folder that holds the config, or the link
	// to it.
	folder, name := filepath.Split(configFile)
	configDir := physicalLanding(folder)
	place := filepath.Join(configDir, name)
	if seen[place] {
		return out, nil
	}
	seen[place] = true

	// Read through the guarded reader: a config or include target is
	// workspace-controlled, so a FIFO, a device or an oversized file is not read
	// and has no includes to follow.
	data, err := identifier.ReadRegularNoFollow(places[len(places)-1], gitConfigMaxBytes)
	if err != nil {
		return out, nil //nolint:nilerr // a not-yet-created/unreadable config has no includes to follow
	}
	for _, v := range parseIncludePaths(string(data)) {
		v = expandHome(v)
		if strings.ContainsAny(v, "*?[") {
			if globCouldReachWritable(v, configDir, writable) {
				return nil, fmt.Errorf("git config %s has include path %q that could resolve into a writable root and cannot be evaluated safely", configFile, v)
			}
			continue // glob confined to a non-writable area
		}
		target := v
		if !filepath.IsAbs(target) {
			target = configDir + "/" + target
		}
		sub, err := scanConfigIncludes(target, writable, seen, depth+1)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	return out, nil
}

// parseIncludePaths extracts the `path` values of [include] and [includeIf "..."]
// sections from git config text. It ignores the includeIf CONDITION — we treat
// every include as active (fail closed) rather than trying to evaluate it — and
// returns only the raw, quote-trimmed path values. It is a deliberately small
// git-config reader: enough to find include directives, handling both the
// canonical multi-line form and a same-line "[include] path = x".
func parseIncludePaths(text string) []string {
	var out []string
	inInclude := false
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(raw)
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
					out = append(out, p)
				}
			}
			continue
		}
		if !inInclude {
			continue
		}
		if p := includePathValue(line); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// isIncludeSectionHeader reports whether a "[section ...]" header names the
// include or includeIf section (case-insensitive, matching git).
func isIncludeSectionHeader(header string) bool {
	h := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(header), "["), "]")
	h = strings.TrimSpace(h)
	if i := strings.IndexAny(h, " \t\""); i >= 0 {
		h = h[:i]
	}
	return strings.EqualFold(h, "include") || strings.EqualFold(h, "includeIf")
}

// includePathValue returns the path value of a "path = <value>" config line
// (empty if the line is not a path key). It strips surrounding double quotes and,
// for an unquoted value, an inline # or ; comment.
func includePathValue(line string) string {
	key, value, found := strings.Cut(line, "=")
	if !found {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(key), "path") {
		return ""
	}
	val := strings.TrimSpace(value)
	if len(val) >= 2 && val[0] == '"' {
		if parsed, ok := quotedIncludePathValue(val); ok {
			return parsed
		}
		return ""
	}
	if c := strings.IndexAny(val, "#;"); c >= 0 {
		val = strings.TrimSpace(val[:c])
	}
	return val
}

// quotedIncludePathValue returns the first complete double-quoted git-config
// value. Git permits escaped quotes and backslashes in a quoted value; scanning
// the closing quote rather than using strings.Index prevents an escaped quote in
// an include path from truncating the path and bypassing include protection.
func quotedIncludePathValue(value string) (string, bool) {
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

// expandHome replaces a leading "~/" or "~user/" with that home directory, as
// git does in an include path. A home it cannot tell leaves the path as it is.
func expandHome(v string) string {
	name, rest, ok := strings.Cut(v, "/")
	if !ok || !strings.HasPrefix(name, "~") {
		return v
	}
	home, err := userdirs.HomeDir()
	if name != "~" {
		var u *user.User
		if u, err = user.Lookup(name[1:]); err == nil {
			home = u.HomeDir
		}
	}
	if err != nil {
		return v
	}
	return home + "/" + rest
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

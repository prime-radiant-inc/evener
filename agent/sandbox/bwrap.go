package sandbox

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/identifier"
)

// buildBwrapArgv turns a ResolvedPolicy into the bubblewrap flag vector (the
// arguments AFTER the bwrap binary and BEFORE the "--" that precedes the real
// command). It implements the spec's flat-roots model: a read baseline (`--ro-bind
// / /` for read-anywhere modes, `--tmpfs /` + per-root `--ro-bind` for the
// worktree-only restricted mode), writable `--bind` roots layered on top, git
// config/hook surfaces re-mounted read-only, the secrets + pseudo-fs denylist
// masked, a fresh PID-namespace `/proc`, a minimal `/dev`, a non-shared `/tmp`
// with the session's scratch and temp directories bound writable inside it, and
// `--unshare-net` when egress is denied.
//
// It is NOT the ~2700-line codex synthetic-mount machinery: masks and protections
// are applied as flat, ordered mounts (later mounts win over earlier ones), with
// no per-symlink TOCTOU snapshotting or proxy routing. It stats the host to decide
// dir-vs-file for each mask (a tmpfs hides a directory; a read-only /dev/null bind
// hides a file), so its output depends on the on-disk shape of the resolved roots.
func buildBwrapArgv(rp ResolvedPolicy, dirs SessionDirs, cwd string) []string {
	var a []string
	add := func(xs ...string) { a = append(a, xs...) }

	// The namespace may lack a link the host reaches cwd through.
	if cwd != "" {
		cwd = resolveExistingPrefix(cwd)
	}

	// Hardening base. --unshare-user is requested explicitly rather than relying
	// on bwrap's auto-enable (skipped when the caller is uid 0). --unshare-pid +
	// a fresh --proc make host process state invisible. --die-with-parent kills
	// the sandbox if evener exits; --new-session severs the controlling terminal
	// (defeats TIOCSTI input injection).
	add("--unshare-user")
	add("--unshare-pid")
	add("--die-with-parent")
	add("--new-session")
	if !rp.Network {
		// net=off: no network namespace interfaces at all — no TCP, no UDP, no DNS.
		add("--unshare-net")
	}

	// Filesystem read baseline.
	sp := rp.Spawned
	writeRoots := bwrapWriteRoots(rp)
	if sp.Read == ReadAnywhere {
		// Reads anywhere minus the masks applied below: bind the whole tree
		// read-only, then re-open writable roots and re-mask denied subpaths.
		add("--ro-bind", "/", "/")
	} else {
		// Worktree-only (restricted): start from an empty root and add ONLY the
		// resolved read roots (worktree + system roots the process needs to run).
		add("--tmpfs", "/")
		for _, r := range sp.ReadRoots {
			// Each read root is bound where it resolved when the policy was
			// built, which the spawn check opens without following links; its
			// own spelling is made to reach it below (linkSpelling). One inside
			// a writable root is a protected name, bound once the writable
			// roots are.
			at := rp.spawnedReadRootAt(r)
			if isUnderAnyRoot(at, writeRoots) {
				continue
			}
			if pathExists(at) {
				add("--ro-bind", at, at)
			}
		}
	}

	// A minimal /dev (null/zero/full/random/urandom/tty, no /dev/mem) and a fresh
	// pid-namespace /proc. These overlay whatever the read baseline exposed, so
	// host /dev/mem and host process state are gone regardless of the base.
	add("--dev", "/dev")
	add("--proc", "/proc")

	// A non-shared /tmp, with the session's scratch and temp directories bound
	// writable inside it. The tmpfs discards everything else under /tmp; those two
	// are real host directories reachable at their host paths.
	add("--tmpfs", "/tmp")
	sessionDirs := dirs.List()
	// bindWritable binds root writable and keeps the directories inside it that
	// must not move in place (pinnedDirs, and any writable root): each becomes a
	// mountpoint, which the kernel refuses to rename or remove, and root is bound
	// again on top, so what they hold stays writable and moves freely across them.
	// bwrap applies mounts in argument order, so a protection inside one of them
	// has to come later.
	pinned := slices.Concat(writeRoots, pinnedDirs(rp.spawnNames(), slices.Concat(writeRoots, sessionDirs)))
	slices.Sort(pinned)
	pinned = slices.Compact(pinned)
	bindWritable := func(root string) {
		add("--bind", root, root)
		covers := false
		for _, d := range pinned {
			if d != root && identifier.PathUnder(d, root) && isRealDir(d) {
				add("--ro-bind", d, d)
				covers = true
			}
		}
		if covers {
			add("--bind", root, root)
		}
	}
	for _, dir := range sessionDirs {
		bindWritable(dir)
	}

	// A read-granted root that falls under /tmp was just shadowed by the /tmp
	// tmpfs. Re-bind such roots read-only (mirroring the writable re-bind below) so
	// a read-only worktree or read grant under /tmp survives — otherwise --chdir
	// into a /tmp cwd aborts the sandbox. Write roots under /tmp are re-bound
	// writable below and win (later mounts win), so a root that is both read- and
	// write-granted ends up writable. The session's directories (already bound
	// writable) and the /tmp tmpfs root itself are left untouched.
	//
	// The fresh --dev shadows /dev/shm the same way: a workspace kept there (or a
	// grant of /dev/shm itself) would otherwise be an empty private directory in
	// which "writes" succeed and vanish. Only /dev/shm is re-bound — a tmpfs of
	// ordinary files — never any other /dev path, whose device nodes the minimal
	// --dev hides on purpose.
	//
	// A read-anywhere mode also re-binds the root session's scratch trees
	// (rootScratchTrees), one of which holds the session's scratch. Its file tools
	// read them, and delegates are routinely handed files from their parent's
	// scratch, so the shell must see them too. The rest of the host /tmp stays private for its Unix sockets (docs/internals/sandbox-internals.md
	// explains the private /tmp in its Modes section).
	//
	// Accepted residual, documented there too: a read-only bind does not block
	// connect(), so a socket another session of the same root put in its own
	// scratch is reachable from this shell. It reaches only what that session's
	// sandbox already allows, and no other session's temp directory is re-bound.
	// Binding only chosen files would not avoid it (a socket is a file), and
	// hiding the tree is what #4170 reported as friction.
	//
	// It re-binds the command's directory too, which it could read anywhere else,
	// and the whole repository of a folder that was narrowed to: git needs to see
	// the files beside the folder, or it takes them for deleted. Restricted mode
	// reads only the roots its policy names.
	var readRootsAt []string
	for _, r := range sp.ReadRoots {
		readRootsAt = append(readRootsAt, rp.spawnedReadRootAt(r))
	}
	candidates := slices.Clone(readRootsAt)
	if sp.Read == ReadAnywhere {
		candidates = append(append(candidates, cwd), rootScratchTrees(dirs.Scratch)...)
		if rp.Git.Kind != NonGit {
			candidates = append([]string{rp.Git.narrowedFrom}, candidates...)
		}
	}
	var reboundRO []string
	for _, r := range candidates {
		if r == "" || r == "/tmp" || (r != "/dev/shm" && !identifier.PathUnder(r, "/tmp") && !identifier.PathUnder(r, "/dev/shm")) {
			continue
		}
		// A root inside a writable root is reached through that root's bind.
		if isUnderAnyRoot(r, sessionDirs) || isUnderAnyRoot(r, writeRoots) || slices.Contains(reboundRO, r) || !pathExists(r) {
			continue
		}
		reboundRO = append(reboundRO, r)
		add("--ro-bind", r, r)
	}
	// A re-bound root can contain a session directory (the scratch tree, or a
	// /dev/shm workspace whose session scratch lives beneath it); its read-only
	// mount would cover the writable bind above, so bind that directory again on
	// top.
	for _, dir := range sessionDirs {
		if isUnderAnyRoot(dir, reboundRO) {
			bindWritable(dir)
		}
	}

	// Writable roots: the ones the user chose and, for a linked worktree or
	// submodule, its common git dir (bwrapWriteRoots). Every path is the
	// canonical one recorded when the policy was built, and the spawn check
	// (checkSpawn) refused the command if any of them now holds a link, so
	// the bind lands on the directory the policy names. A root that does not
	// exist is skipped, because bwrap requires bind targets to exist. One inside
	// another is writable through that one's bind, and a mount of its own would
	// stop moves between the two.
	//
	// Git metadata always lies inside one of these, so it needs no bind of
	// its own: permission to create a name belongs to its parent directory,
	// and binding the common dir whole lets git create packed-refs.lock,
	// index.lock and the rest, while the protected surfaces below are bound
	// read-only on top of it.
	for _, w := range writeRoots {
		if pathExists(w) && holdingRoot(w, writeRoots) == "" {
			bindWritable(w)
		}
	}

	// A root named through a link is bound at the path the link leads to, never at
	// its own spelling: where another bind already shows the host's link there, a
	// mount at the spelling cannot be made or checked.
	// linkSpelling recreates the link where the namespace lacks the host's, so
	// the configured spelling reaches that bind with everything mounted on it:
	// everywhere in restricted mode, whose root starts empty, and under the
	// private /tmp and the minimal /dev (which hides /dev/shm) in the
	// read-anywhere modes. A spelling at or under a bound root needs none, nor
	// does one under a spelling already linked, so outer spellings come first.
	bound := slices.Concat(readRootsAt, writeRoots, sessionDirs, reboundRO)
	linkSpelling := func(spelled, canon string) {
		hidden := sp.Read != ReadAnywhere || identifier.PathUnder(spelled, "/tmp") || identifier.PathUnder(spelled, "/dev")
		if spelled != canon && hidden && !isUnderAnyRoot(spelled, bound) {
			add("--symlink", canon, spelled)
			bound = append(bound, spelled)
		}
	}
	spellings := make(map[string]string)
	maps.Copy(spellings, rp.extraRootsAt)
	for _, r := range rp.relinkedReadRoots() {
		spellings[r] = rp.spawnedReadRootAt(r)
	}
	for _, spelled := range slices.Sorted(maps.Keys(spellings)) {
		if canon := spellings[spelled]; pathExists(canon) {
			linkSpelling(spelled, canon)
		}
	}

	// Bind each relinked read root that lies inside a writable root read-only.
	if sp.Read != ReadAnywhere {
		for _, r := range rp.relinkedReadRoots() {
			if at := rp.spawnedReadRootAt(r); holdingRoot(at, writeRoots) != "" && pathExists(at) {
				add("--ro-bind", at, at)
			}
		}
	}

	// Cache roots served read-real / write-private via overlay: warm reads from
	// the real cache, writes land in a per-mount tmpfs upper discarded at session
	// end, so a sandboxed build can never poison a cache a later build consumes.
	// Only on an overlay-capable host (this dev box's bubblewrap lacks overlay, so
	// CacheStrategy is CacheSessionPrivate here and the env floor redirects the
	// cache vars into the session tmp instead — same no-poisoning floor, cold).
	//
	// A cache root that does not exist yet has no lower to overlay and a mount
	// target bwrap cannot create in the read-only tree; NewWrapper creates the
	// missing ones (prepareCacheRoots), so one is skipped here only when that
	// failed.
	if rp.CacheStrategy == CacheOverlay {
		// Only a directory can be an overlay lower (overlayfs rejects anything
		// else and bwrap would abort the whole sandbox over it), and only one
		// still safe to overlay is served (liveCacheRoots).
		//
		// The overlay is mounted at the cache root itself, so the root is a
		// mountpoint: go clean -modcache empties a standalone GOMODCACHE (in
		// the session's private layer) and then reports the root busy.
		// Mounting its parent instead would overlay unrelated directories.
		for _, c := range liveCacheRoots(rp) {
			add(overlayFlags(rp.cacheRootAt(c), c)...)
		}
	}

	// Re-protect git config + hook surfaces read-only. They sit INSIDE the
	// writable worktree/gitdir, so without this a writable-root bind would make
	// .git/config and .git/hooks writable and a planted hook would fire later,
	// unsandboxed. Applied after the writable binds — including the common-dir
	// grant above — so the protection wins.
	//
	// A worktree registry comes first: one read-only bind covers the entries of
	// all other worktrees, then the session's own is bound writable again, and
	// its protected files follow with the rest.
	for _, registry := range rp.readOnlyRegistries() {
		maskReadOnly(&a, registry, true, writeRoots)
		for _, dir := range rp.writableInRegistry(registry) {
			if isRealDir(dir) {
				add("--bind", dir, dir)
			}
		}
	}
	for _, p := range rp.pinnedSurfaces() {
		_, dir := rp.Git.inertContent(p)
		maskReadOnly(&a, p, dir, writeRoots)
	}

	// Mask the secrets + pseudo-fs denylist last so masks win over every bind.
	// The pseudo-fs floor entries handled by a namespace mount are skipped: /proc
	// is the fresh pid-ns mount (--proc), and /dev/* are excluded by the minimal
	// --dev (host /dev/mem is absent, /dev/fd is a safe symlink to the sandbox's
	// own /proc/self/fd). Re-masking them would clobber those mounts (bwrap cannot
	// bind over the /dev symlink). /sys and /run/user still need explicit masks.
	// masked tracks resolved mask targets so aliases of the same path (e.g.
	// /var/run/docker.sock -> /run/docker.sock) are not double-mounted.
	masked := make(map[string]bool)
	for _, m := range rp.MaskedPaths {
		if maskHandledByNamespace(m) {
			continue
		}
		maskInvisible(&a, masked, m)
	}
	// The roots carved out of the mask (installed plugins and the user skills
	// directory) are re-bound read-only on top of it. Like the masks, they are
	// bound at their symlink-resolved real path, where the mask landed. A root
	// listed under two spellings (a symlinked home or config dir) resolves to
	// one directory and is bound once.
	//
	// A .git inside a carve-out stays masked (see ResolvedPolicy.Masks). bwrap
	// cannot mask by pattern, so the existing ones are found at each spawn and
	// masked after every carve-out bind, so no later bind covers them; one
	// cloned in mid-command is masked from the next spawn on. A root still
	// under a mask that is too large to inspect within gitWalkBudget is not
	// re-granted at all, so it stays masked rather than exposing an unseen
	// .git.
	//
	// Skill discovery advertises a root's literal spelling, so one named through
	// a symlink gets that link (linkSpelling).
	granted := make(map[string]bool)
	var carvedGitDirs []string
	for _, r := range rp.UnmaskedRoots {
		// Checked again here: a symlink can appear after resolution. Like
		// every bind's source, the resolved path is opened again without
		// following links before the spawn, and admission confirms bubblewrap
		// mounted what was opened.
		resolved, err := filepath.EvalSymlinks(r)
		if err != nil || !rp.CarveOutResolvesTo(r, resolved) {
			continue
		}
		ok, seen := granted[resolved]
		if !seen {
			// Only a carve-out still under a mask keeps its .git masked, so
			// only then must the walk vouch for it: with the user's own
			// removal of Evener's config mask, its .git is as readable as the
			// file tools say (Masks), and the tree is bound as it is.
			ok = true
			if (rp.MasksWrite(r) || rp.MasksWrite(resolved)) && !rp.ManagedWalkExempt(resolved) {
				var gitDirs []string
				gitDirs, ok = gitDirsUnder(resolved, gitWalkBudget)
				if ok {
					carvedGitDirs = append(carvedGitDirs, gitDirs...)
				}
			}
			granted[resolved] = ok
			if ok {
				add("--ro-bind", resolved, resolved)
			}
		}
		if ok {
			linkSpelling(r, resolved)
		}
	}
	for _, g := range carvedGitDirs {
		maskInvisible(&a, masked, g)
	}

	// ModeReadOnly and WriteBlocked allow only session scratch and temp writes.
	// Remount /tmp after all binds and masks have created their mountpoints: doing it
	// earlier prevents bwrap from creating a shadowed cwd/read-root destination
	// in the fresh tmpfs. No command runs before this fence. --remount-ro is
	// non-recursive, so the separate session directory binds remain writable
	// while writes elsewhere in the /tmp tmpfs fail EROFS.
	if rp.Mode == ModeReadOnly || rp.WriteBlocked {
		add("--remount-ro", "/tmp")
	}

	// Enter the working directory (bound above) so relative paths resolve.
	if cwd != "" {
		add("--chdir", cwd)
	}
	return a
}

// maskInvisible appends the flags that make path unreadable inside the sandbox:
// an empty tmpfs over a directory (its contents vanish) or a read-only /dev/null
// bind over a file. It masks the SYMLINK-RESOLVED real target, not the literal
// path, for two reasons: (1) a symlinked credential dir (~/.ssh -> real dir,
// common with dotfile managers) or a symlinked path component (/var/run -> /run)
// would otherwise make bwrap refuse to mount through the symlink and abort the
// whole sandbox; (2) masking the real inode hides the secret through every alias
// that reaches it. A path that does not exist (or a broken symlink) needs no mask
// — there is nothing to hide. seen dedups masks that resolve to the same target.
func maskInvisible(a *[]string, seen map[string]bool, path string) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return
	}
	if seen[resolved] {
		return
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return
	}
	seen[resolved] = true
	if fi.IsDir() {
		*a = append(*a, "--tmpfs", resolved)
		return
	}
	*a = append(*a, "--ro-bind", "/dev/null", resolved)
}

// maskReadOnly appends the flags that make a git config/hook surface readable but
// write-denied. Only a surface under a writable root needs them: one outside
// every writable root (a linked worktree's common .git, or any surface in a
// read-only session) is already read-only. An existing path is re-bound
// read-only (writes fail EROFS, and the mountpoint cannot be unlinked). A
// missing path is pinned so it cannot be CREATED; pinning one under a read-only
// parent would make bwrap fail to create the mountpoint (EROFS) and abort the
// sandbox. A directory surface (hooks, a worktree registry) is pinned as a
// read-only empty tmpfs, a file surface (config, config.worktree, the gitdir
// pointer) as a read-only /dev/null bind.
func maskReadOnly(a *[]string, path string, dir bool, writeRoots []string) {
	if !isUnderAnyRoot(path, writeRoots) {
		return
	}
	if pathExists(path) {
		*a = append(*a, "--ro-bind", path, path)
		return
	}
	if dir {
		*a = append(*a, "--tmpfs", path, "--remount-ro", path)
		return
	}
	*a = append(*a, "--ro-bind", "/dev/null", path)
}

// pinnedSurfaces returns the protected git surfaces that bubblewrap mounts one by
// one: those no read-only registry already holds in place. It leaves out the files
// of a worktree removed since the policy was resolved. Bubblewrap creates every
// mountpoint, parents included, so pinning one would bring the worktree's registry
// entry back.
func (rp ResolvedPolicy) pinnedSurfaces() []string {
	registry := worktreeRegistry(rp.Git.CommonDir)
	return slices.DeleteFunc(rp.outsideReadOnlyRegistries(rp.Git.mountedSurfaces()), func(p string) bool {
		entry := filepath.Dir(p)
		if filepath.Dir(entry) != registry {
			return false
		}
		_, err := os.Lstat(entry)
		return os.IsNotExist(err)
	})
}

// commonDirWriteGrant returns the shared common git dir when the bwrap argv must
// bind it WRITABLE as a whole directory, or "" when it must not.
//
// It applies exactly to the layouts whose common dir lives outside the worktree
// (linked worktree, submodule) in a mode that already grants writes inside that
// common dir. A main checkout is excluded: its .git already sits under the
// worktree write root. A read-only mode is excluded for free — it has no write
// roots under the common dir, so nothing here can widen it. A common dir that
// did not prove it belongs to the worktree (GitLayout.OutsideRefused) is never
// granted.
func commonDirWriteGrant(rp ResolvedPolicy) string {
	cd := rp.Git.CommonDir
	if cd == "" || rp.Git.OutsideRefused || !pathExists(cd) {
		return ""
	}
	if isUnderAnyRoot(cd, chosenWriteRoots(rp)) {
		return "" // already writable through a parent root (main checkout)
	}
	for _, w := range rp.Spawned.WriteRoots {
		if identifier.PathUnder(w, cd) {
			return cd
		}
	}
	return ""
}

// overlayFlags is the read-real / write-private overlay mount bwrap makes over a
// cache root: --overlay-src is the root as the lower, --tmp-overlay mounts the
// per-session upper at the root itself. buildBwrapArgv emits exactly this pair,
// and the per-root capability probe (bwrapOverlayProbeArgs) runs exactly it, so
// the probe's verdict is about the mount the spawn will really make (#4220).
func overlayFlags(lower, root string) []string {
	return []string{"--overlay-src", lower, "--tmp-overlay", root}
}

// bwrapWriteRoots returns the roots the bwrap argv binds writable: the roots
// the user chose (chosenWriteRoots) plus the directory-level common-dir grant.
// It is what decides whether a MISSING protected surface can be created inside
// the sandbox, so both the argv's protection pass and the pre-creation step ask
// it.
func bwrapWriteRoots(rp ResolvedPolicy) []string {
	roots := chosenWriteRoots(rp)
	if cd := commonDirWriteGrant(rp); cd != "" {
		roots = append(roots, cd)
	}
	return roots
}

// chosenWriteRoots returns the spawned write roots the user chose, the
// worktree and any extra writable roots, without the git metadata grants
// Resolve lists beside them (those lie inside the worktree or the common dir).
func chosenWriteRoots(rp ResolvedPolicy) []string {
	var out []string
	for _, w := range rp.Spawned.WriteRoots {
		if !slices.Contains(rp.Git.WritablePaths, w) {
			out = append(out, w)
		}
	}
	return out
}

// holdingRoot returns the deepest of roots that holds name strictly beneath
// it, or "" when none does.
func holdingRoot(name string, roots []string) string {
	holder := ""
	for _, r := range roots {
		if r != "" && name != r && identifier.PathUnder(name, r) && len(r) > len(holder) {
			holder = r
		}
	}
	return holder
}

// pinnedDirs returns the directories that must keep their place under roots so
// that names keep theirs, parents first: every directory strictly between the
// outermost root that holds a name and that name. A root on that way is one of
// them.
func pinnedDirs(names, roots []string) []string {
	var dirs []string
	seen := make(map[string]bool)
	for _, name := range names {
		// Names in one directory need the same directories pinned.
		in := filepath.Dir(name)
		if seen[in] {
			continue
		}
		seen[in] = true
		outer := holdingRoot(name, roots)
		for r := outer; r != ""; r = holdingRoot(r, roots) {
			outer = r
		}
		dirs = append(dirs, dirsBetween(outer, name)...)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// dirsBetween returns the directories strictly between root and name, outermost
// first. It is empty when root is "".
func dirsBetween(root, name string) []string {
	if root == "" {
		return nil
	}
	var dirs []string
	for d := filepath.Dir(name); d != root && identifier.PathUnder(d, root); d = filepath.Dir(d) {
		dirs = append([]string{d}, dirs...)
	}
	return dirs
}

// isRealDir reports whether path is a directory and not a link to one.
func isRealDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// isUnderAnyRoot reports whether path is at or beneath any of roots.
func isUnderAnyRoot(path string, roots []string) bool {
	for _, r := range roots {
		if r != "" && (path == r || identifier.PathUnder(path, r)) {
			return true
		}
	}
	return false
}

// maskHandledByNamespace reports whether a masked path is already isolated by a
// namespace mount rather than an explicit mask: /proc (the fresh pid-ns --proc)
// and everything under /dev (the minimal --dev, which omits /dev/mem and makes
// /dev/fd a safe self-referential symlink). Masking these again would clobber the
// namespace mount, so the caller skips them. /dev/shm is the exception: a read
// root under it is re-bound after --dev, so a secret there is visible again and
// needs its explicit mask.
func maskHandledByNamespace(path string) bool {
	if path == "/dev/shm" || identifier.PathUnder(path, "/dev/shm") {
		return false
	}
	return path == "/proc" || path == "/dev" || strings.HasPrefix(path, "/dev/")
}

// gitWalkBudget bounds how many entries gitDirsUnder visits below one carve-out
// root at each spawn. Installed plugins and user skills are small trees; one
// past this bound is left masked for spawned processes instead of walked.
const gitWalkBudget = 50_000

// gitReadDirChunk reads up to n entries of an open directory (os.File.ReadDir),
// a seam for tests.
var gitReadDirChunk = func(f *os.File, n int) ([]os.DirEntry, error) { return f.ReadDir(n) }

// gitDirsUnder returns the .git entries (directories or gitdir files) at any
// depth below root, without descending into them or following symlinks (the
// bind exposes a symlink's target only where it is already visible), and
// whether it saw the whole tree within budget entries, every directory listed.
// Directories are read in chunks, so the budget bounds the reading itself.
//
// A .git that is a symlink is masked at its target when that lies inside root;
// one pointing anywhere else (the workspace's .git, or /) makes the tree count
// as uninspectable, since masking its target would hide something unrelated.
func gitDirsUnder(root string, budget int) ([]string, bool) {
	var found []string
	visited := 0
	chunk := min(256, budget+1)
	pending := []string{root}
	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		f, err := os.Open(dir)
		if err != nil {
			// A directory the walk cannot list may still hold a .git
			// reachable by name (search without read permission).
			return found, false
		}
		for {
			entries, err := gitReadDirChunk(f, chunk)
			for _, e := range entries {
				if visited++; visited > budget {
					_ = f.Close()
					return found, false
				}
				p := filepath.Join(dir, e.Name())
				switch {
				case isGitName(e.Name()) && e.Type()&os.ModeSymlink != 0:
					target, terr := filepath.EvalSymlinks(p)
					if terr != nil || !identifier.PathUnder(target, root) {
						_ = f.Close()
						return found, false
					}
					found = append(found, target)
				case isGitName(e.Name()):
					found = append(found, p)
				case e.IsDir():
					pending = append(pending, p)
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				_ = f.Close()
				return found, false
			}
		}
		_ = f.Close()
	}
	return found, true
}

// pathExists reports whether path exists on the host (following symlinks).
func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

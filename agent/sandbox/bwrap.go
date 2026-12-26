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
// with the session tmp bound writable inside it, and `--unshare-net` when egress
// is denied.
//
// It is NOT the ~2700-line codex synthetic-mount machinery: masks and protections
// are applied as flat, ordered mounts (later mounts win over earlier ones), with
// no per-symlink TOCTOU snapshotting or proxy routing. It stats the host to decide
// dir-vs-file for each mask (a tmpfs hides a directory; a read-only /dev/null bind
// hides a file), so its output depends on the on-disk shape of the resolved roots.
func buildBwrapArgv(rp ResolvedPolicy, sessionTmp, cwd string) []string {
	var a []string
	add := func(xs ...string) { a = append(a, xs...) }
	// bindWritable binds root writable and keeps the workspace's git dir in place
	// inside it: each pinned path below root is made a mountpoint, which the
	// kernel refuses to rename or remove, as root is already. Binding root again
	// on top covers those mounts, so the contents stay writable and a rename in
	// or out of .git crosses no mount boundary. A symlink cannot be a mountpoint.
	bindWritable := func(root string) {
		add("--bind", root, root)
		pinned := false
		for _, p := range slices.Backward(rp.Git.pinnedPaths()) {
			if p != root && identifier.PathUnder(p, root) && pathExists(p) && !isSymlink(p) {
				add("--ro-bind", p, p)
				pinned = true
			}
		}
		if pinned {
			add("--bind", root, root)
		}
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
	// linkedFile reports whether read root r is a link to a file that another
	// granted read root already exposes, and returns that file. Such a root is
	// recreated as a link: a bind over the link's path would put the target file
	// there, and a program reached through the link (the go on PATH) locates its
	// toolchain by where the link ends. A directory link (/bin into /usr/bin on
	// a merged-usr host) is bound at its path as it always was.
	linkedFile := func(r string) (string, bool) {
		if !isSymlink(r) {
			return "", false
		}
		resolved, err := filepath.EvalSymlinks(r)
		if err != nil || !isUnderAnyRoot(resolved, sp.ReadRoots) {
			return "", false
		}
		if info, err := os.Stat(resolved); err != nil || info.IsDir() {
			return "", false
		}
		return resolved, true
	}
	// insideAnotherRoot reports whether path lies inside a granted read root
	// other than itself. That tree is bound, so it already carries the host's
	// own link at the path.
	insideAnotherRoot := func(path string) bool {
		for _, root := range sp.ReadRoots {
			if root != path && identifier.PathUnder(path, root) {
				return true
			}
		}
		return false
	}
	if sp.Read == ReadAnywhere {
		// Reads anywhere minus the masks applied below: bind the whole tree
		// read-only, then re-open writable roots and re-mask denied subpaths.
		add("--ro-bind", "/", "/")
	} else {
		// Worktree-only (restricted): start from an empty root and add ONLY the
		// resolved read roots (worktree + system roots the process needs to run).
		add("--tmpfs", "/")
		for _, r := range sp.ReadRoots {
			if pathExists(r) {
				if target, ok := linkedFile(r); ok && !insideAnotherRoot(r) {
					add("--symlink", target, r)
				} else {
					add("--ro-bind", r, r)
				}
			}
		}
	}

	// A minimal /dev (null/zero/full/random/urandom/tty, no /dev/mem) and a fresh
	// pid-namespace /proc. These overlay whatever the read baseline exposed, so
	// host /dev/mem and host process state are gone regardless of the base.
	add("--dev", "/dev")
	add("--proc", "/proc")

	// A non-shared /tmp, with the per-session tmp bound writable inside it. The
	// tmpfs discards everything else under /tmp; the session dir is a real host
	// directory (cleaned at session end) reachable at its host path.
	add("--tmpfs", "/tmp")
	if sessionTmp != "" {
		bindWritable(sessionTmp)
	}

	// A read-granted root that falls under /tmp was just shadowed by the /tmp
	// tmpfs. Re-bind such roots read-only (mirroring the writable re-bind below) so
	// a read-only worktree or read grant under /tmp survives — otherwise --chdir
	// into a /tmp cwd aborts the sandbox. Write roots under /tmp are re-bound
	// writable below and win (later mounts win), so a root that is both read- and
	// write-granted ends up writable. The session tmp (already bound writable) and
	// the /tmp tmpfs root itself are left untouched.
	//
	// The fresh --dev shadows /dev/shm the same way: a workspace kept there (or a
	// grant of /dev/shm itself) would otherwise be an empty private directory in
	// which "writes" succeed and vanish. Only /dev/shm is re-bound — a tmpfs of
	// ordinary files — never any other /dev path, whose device nodes the minimal
	// --dev hides on purpose.
	//
	// A read-anywhere mode also re-binds the root session's scratch tree holding
	// the session tmp. Its file tools read that tree, and delegates are routinely
	// handed files from their parent's scratch, so the shell must see it too. The
	// rest of the host /tmp stays private for its Unix sockets (docs/internals/sandbox-internals.md
	// explains the private /tmp in its Modes section).
	//
	// Accepted residual, documented there too: a read-only bind does not block
	// connect(), so a socket another session of the same root put in its own
	// scratch is reachable from this shell. It reaches only what that session's
	// sandbox already allows, and an unsandboxed root's TMPDIR is not in the tree.
	// Binding only chosen files would not avoid it (a socket is a file), and
	// hiding the tree is what #4170 reported as friction.
	candidates := append([]string{cwd}, sp.ReadRoots...)
	if sp.Read == ReadAnywhere {
		candidates = append(candidates, scratchTreeOf(sessionTmp))
	}
	reboundRO := make(map[string]bool)
	for _, r := range candidates {
		if r == "" || r == "/tmp" || (r != "/dev/shm" && !identifier.PathUnder(r, "/tmp") && !identifier.PathUnder(r, "/dev/shm")) {
			continue
		}
		if r == sessionTmp || (sessionTmp != "" && identifier.PathUnder(r, sessionTmp)) {
			continue
		}
		if reboundRO[r] || !pathExists(r) {
			continue
		}
		reboundRO[r] = true
		if target, ok := linkedFile(r); ok {
			add("--symlink", target, r)
		} else {
			add("--ro-bind", r, r)
		}
	}
	// A re-bound root can contain the session tmp (the scratch tree, or a
	// /dev/shm workspace whose session scratch lives beneath it); its read-only
	// mount would cover the writable session tmp bound above, so bind the
	// session tmp again on top.
	if sessionTmp != "" {
		for r := range reboundRO {
			if identifier.PathUnder(sessionTmp, r) {
				bindWritable(sessionTmp)
				break
			}
		}
	}

	// Writable roots (worktree, git-metadata write subset, extra roots). Bound
	// after the read baseline so they win; a non-existent root is skipped, because
	// bwrap requires bind targets to exist. Where a writable PARENT root covers it
	// (a main checkout's whole worktree, a linked worktree's per-worktree git dir),
	// a leaf git creates lazily — packed-refs and its packed-refs.lock /
	// packed-refs.new siblings, index.lock, logs — is still creatable through that
	// parent, so skipping the leaf costs nothing. An existing leaf is left to that
	// parent too: git replaces index and packed-refs by rename, which the kernel
	// refuses on a mountpoint.
	for _, w := range sp.WriteRoots {
		if pathExists(w) && !coveredByWriteRoot(w, bwrapWriteRoots(rp)) {
			bindWritable(w)
		}
	}

	// A linked worktree's / submodule's COMMON dir has no writable parent, so its
	// granted metadata entries would be bound leaf by leaf — and a bind target must
	// exist, so every entry git had not created yet (packed-refs and its
	// packed-refs.lock / packed-refs.new siblings, logs, index, rr-cache) was
	// skipped and git could not create it. Permission to CREATE a name belongs to
	// the parent directory, and pre-mounting the name would only turn git's
	// O_CREAT|O_EXCL into EEXIST, so the grant is taken at DIRECTORY level: bind
	// the common dir writable, and let the ProtectedPaths re-binds below land on
	// top of it — the same shape a linked worktree's per-worktree git dir already
	// uses. Seatbelt reaches the same OUTCOME by matching path strings, so it keeps
	// its narrower named grant; this is parity of outcome, not of mechanism.
	if cd := commonDirWriteGrant(rp); cd != "" {
		bindWritable(cd)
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
			add(overlayFlags(c)...)
		}
	}

	// Re-protect git config + hook surfaces read-only. They sit INSIDE the
	// writable worktree/gitdir, so without this a writable-root bind would make
	// .git/config and .git/hooks writable and a planted hook would fire later,
	// unsandboxed. Applied after the writable binds — including the common-dir
	// grant above — so the protection wins.
	protectionRoots := bwrapWriteRoots(rp)
	removed := removedWorktreePins(rp.Git)
	for _, p := range rp.Git.ProtectedPaths {
		if removed(p) {
			continue
		}
		maskReadOnly(&a, p, protectionRoots)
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
	// The restricted namespace starts empty, so a root named through a symlink
	// gets that spelling recreated as a link to the real path: skill discovery
	// advertises the literal spelling, and the link reaches only the bind and
	// its masks. A read-anywhere namespace already has the host's link,
	// except under its private /tmp.
	granted := make(map[string]bool)
	var carvedGitDirs []string
	for _, r := range rp.UnmaskedRoots {
		// Checked again here: a symlink can appear after resolution. Like
		// every bind in this argv (see buildBwrapArgv), the source is a path
		// bwrap opens when it starts, so a swap between this check and that
		// open is not caught here. Only a writer outside the sandbox can make
		// one: the carve-out and the config directory above it are read-only
		// or masked for every sandboxed process, and the next spawn's check
		// refuses the swapped root.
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
		// The host's link is missing where the namespace has no host view:
		// everywhere in restricted mode, and under the private /tmp and the
		// minimal /dev (which hides /dev/shm) in the read-anywhere modes.
		// A spelling already exposed by an earlier bind (a read root, or a
		// cwd or scratch tree re-bound under /tmp) needs no link.
		hidden := sp.Read != ReadAnywhere || identifier.PathUnder(r, "/tmp") || identifier.PathUnder(r, "/dev")
		exposed := isUnderAnyRoot(r, sp.ReadRoots) || isUnderAnyRoot(r, slices.Collect(maps.Keys(reboundRO))) ||
			(sessionTmp != "" && identifier.PathUnder(r, sessionTmp))
		if ok && r != resolved && hidden && !exposed {
			add("--symlink", resolved, r)
		}
	}
	for _, g := range carvedGitDirs {
		maskInvisible(&a, masked, g)
	}

	// ModeReadOnly and WriteBlocked allow only session scratch writes. Remount
	// /tmp after all binds and masks have created their mountpoints: doing it
	// earlier prevents bwrap from creating a shadowed cwd/read-root destination
	// in the fresh tmpfs. No command runs before this fence. --remount-ro is
	// non-recursive, so the separate sessionTmp bind remains writable while
	// writes elsewhere in the /tmp tmpfs fail EROFS.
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
// write-denied. An existing path is re-bound read-only (writes fail EROFS, and
// the mountpoint cannot be unlinked). A missing path is pinned so it cannot be
// CREATED — but ONLY when it sits under a writable root: a missing surface whose
// parent is read-only (e.g. a linked worktree's common .git, which is read-granted
// but never writable) can never be created anyway, and trying to pin it makes
// bwrap fail to create the mountpoint under the read-only parent (EROFS) and abort
// the sandbox. A directory surface (hooks) is pinned as a read-only empty tmpfs, a
// file surface (config, config.worktree, the gitdir pointer) as a read-only
// /dev/null bind.
func maskReadOnly(a *[]string, path string, writeRoots []string) {
	if pathExists(path) {
		*a = append(*a, "--ro-bind", path, path)
		return
	}
	if !isUnderAnyRoot(path, writeRoots) {
		return
	}
	if filepath.Base(path) == "hooks" {
		*a = append(*a, "--tmpfs", path, "--remount-ro", path)
		return
	}
	*a = append(*a, "--ro-bind", "/dev/null", path)
}

// removedWorktreePins reports which protected paths belong to a worktree removed
// since the policy was resolved. bwrap creates every mountpoint, parents included,
// so pinning one would bring the worktree's registry entry back. The registry is
// read once here, for all of them. If it cannot be read, nothing in it counts as
// removed and every pin stays.
func removedWorktreePins(git GitLayout) func(path string) bool {
	registry := filepath.Join(git.CommonDir, "worktrees")
	entries, err := os.ReadDir(registry)
	if err != nil && !os.IsNotExist(err) {
		return func(string) bool { return false }
	}
	registered := make(map[string]bool, len(entries))
	for _, e := range entries {
		registered[e.Name()] = true
	}
	return func(path string) bool {
		entry := filepath.Dir(path)
		return filepath.Dir(entry) == registry && !registered[filepath.Base(entry)]
	}
}

// commonDirWriteGrant returns the shared common git dir when the bwrap argv must
// bind it WRITABLE as a whole directory, or "" when it must not.
//
// It applies exactly to the layouts whose common dir lives outside the worktree
// (linked worktree, submodule) in a mode that already grants writes inside that
// common dir. A main checkout is excluded: its .git already sits under the
// worktree write root. A read-only mode is excluded for free — it has no write
// roots under the common dir, so nothing here can widen it.
func commonDirWriteGrant(rp ResolvedPolicy) string {
	cd := rp.Git.CommonDir
	if cd == "" || !pathExists(cd) {
		return ""
	}
	if isUnderAnyRoot(cd, rp.Spawned.WriteRoots) {
		return "" // already writable through a parent root (main checkout)
	}
	for _, w := range rp.Spawned.WriteRoots {
		if identifier.PathUnder(w, cd) {
			return cd
		}
	}
	return ""
}

// coveredByWriteRoot reports whether another of roots already makes path
// writable. A path that leads out of that root through a symlink is not covered.
func coveredByWriteRoot(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool {
		return r != path && identifier.PathUnder(path, r) &&
			identifier.PathUnder(identifier.ResolveClean(path), identifier.ResolveClean(r))
	})
}

// overlayFlags is the read-real / write-private overlay mount bwrap makes over a
// cache root: --overlay-src is the root as the lower, --tmp-overlay mounts the
// per-session upper at the root itself. buildBwrapArgv emits exactly this pair,
// and the per-root capability probe (bwrapOverlayProbeArgs) runs exactly it, so
// the probe's verdict is about the mount the spawn will really make (#4220).
func overlayFlags(root string) []string {
	return []string{"--overlay-src", root, "--tmp-overlay", root}
}

// bwrapWriteRoots returns the roots the bwrap argv actually binds writable: the
// resolved spawned write roots plus the directory-level common-dir grant. It is
// what decides whether a MISSING protected surface can be created inside the
// sandbox, so both the argv's protection pass and the pre-creation step ask it —
// the common-dir grant is an argv-local widening the resolved policy does not
// carry, and a protection pass reading rp.Spawned.WriteRoots alone would leave
// the common dir's own config/hook surfaces creatable.
func bwrapWriteRoots(rp ResolvedPolicy) []string {
	cd := commonDirWriteGrant(rp)
	if cd == "" {
		return rp.Spawned.WriteRoots
	}
	return append(append([]string{}, rp.Spawned.WriteRoots...), cd)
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

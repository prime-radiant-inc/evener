package sandbox

import (
	_ "embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The static SBPL sections, embedded verbatim (mirrors Codex's include_str!): a
// deny-default base every policy starts from, the network service allows added
// only when egress is on, and the macOS system read-roots added only for
// restricted mode. Embedding (rather than generating) keeps them auditable as
// plain policy text and guarantees the base is byte-identical across every
// generated policy.
//
//go:embed seatbelt_base.sbpl
var seatbeltBasePolicy string

//go:embed seatbelt_sysctl_floor.sbpl
var seatbeltSysctlFloor string

//go:embed seatbelt_network.sbpl
var seatbeltNetworkPolicy string

//go:embed seatbelt_platform_defaults.sbpl
var seatbeltPlatformDefaults string

// DirParam is a single `sandbox-exec -D KEY=path` definition. Every filesystem
// root, excluded subpath, and protected git surface reaches the SBPL policy ONLY
// as one of these params, referenced inside the policy text via (param "KEY").
// Path TEXT never enters the policy string, so a crafted worktree path
// containing a quote, paren, or newline cannot terminate a literal or open a new
// SBPL form — it is an opaque -D value the kernel substitutes. This is a
// stronger injection defense than escaping interpolated path text (there is no
// interpolation to escape), which is why the generator carries no SBPL string
// escaper: the only inputs that could be adversarial (paths) are fully
// param-ized. See FuzzSeatbeltPolicyNoInterpolation, which asserts the
// no-interpolation invariant against arbitrary path bytes.
type DirParam struct {
	Key  string
	Path string
}

// Canonicalizer resolves a filesystem root to the canonical (symlink-resolved)
// form Seatbelt matches on before it becomes a -D param value. macOS canonical
// paths differ from their conventional spellings (/tmp -> /private/tmp, /var ->
// /private/var, firmlinked $HOME under /Users), so a policy that referenced the
// conventional path would silently never match. It is injected so unit tests use
// the identity (host-independent golden output) and the darwin invocation path
// uses filepath.EvalSymlinks. A root that fails to canonicalize is passed
// through unchanged, never dropped (a dropped write root is a silent grant loss;
// a dropped exclusion is a silent widening).
type Canonicalizer func(string) string

// identityCanon returns paths unchanged — the unit-test canonicalizer, which
// keeps golden SBPL output independent of the host's real symlink layout.
func identityCanon(p string) string { return p }

// canonicalizeLongestPrefix resolves p to the canonical path Seatbelt matches on
// even when trailing components do not exist yet: it resolves the longest
// existing ancestor via eval (an EvalSymlinks-shaped resolver) and re-appends the
// non-existent tail. A not-yet-created protected surface (e.g.
// .git/config.worktree) therefore still inherits the canonical prefix
// (/tmp -> /private/tmp, /var -> /private/var) its existing parent has. This is
// load-bearing: Seatbelt matches a -D param string against the kernel's CANONICAL
// path, so an exclusion left in the conventional spelling while its granting root
// was canonicalized would silently miss and re-expose the protected surface. The
// darwin canonicalizer is realCanonicalizer (eval = filepath.EvalSymlinks); unit
// tests inject a fake so the walk is exercised on Linux.
func canonicalizeLongestPrefix(p string, eval func(string) (string, error)) string {
	p = filepath.Clean(p)
	if resolved, err := eval(p); err == nil {
		return resolved
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p // reached the filesystem root with nothing resolvable
	}
	return filepath.Join(canonicalizeLongestPrefix(dir, eval), filepath.Base(p))
}

// evalSymlinksSharingParents returns an equivalent of filepath.EvalSymlinks for
// clean absolute paths that resolves each directory once for all the paths in
// it. What it resolved is kept as long as the returned function, which serves
// the paths of one profile.
func evalSymlinksSharingParents(lstat func(string) (fs.FileInfo, error)) func(string) (string, error) {
	resolved := make(map[string]string)
	var eval func(string) (string, error)
	eval = func(p string) (string, error) {
		dir := filepath.Dir(p)
		if dir == p {
			return p, nil
		}
		fi, err := lstat(p)
		if err != nil {
			return "", err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return filepath.EvalSymlinks(p)
		}
		at, ok := resolved[dir]
		if !ok {
			if at, err = eval(dir); err != nil {
				return "", err
			}
			resolved[dir] = at
		}
		return filepath.Join(at, filepath.Base(p)), nil
	}
	return eval
}

// SeatbeltPolicy turns a ResolvedPolicy's SPAWNED-process layer into an SBPL
// policy and its -D dir params. Seatbelt confines spawned commands (the shell,
// rg, MCP-stdio servers, hook commands) and every descendant they fork; the
// in-process file-tool layer (rp.FileTool) is enforced separately by M2, so this
// mirrors the bwrap backend in reading rp.Spawned.
//
// Sections are assembled deny-default base -> read allow -> write allow ->
// network allow -> platform defaults. Every section is additive on top of the
// base's (deny default): a granted path matches an (allow ...) rule, a denied
// path matches none and falls through to the default deny. net=off is therefore
// the ABSENCE of the network section, not an explicit deny — fail-closed by
// construction. The platform-defaults (macOS system read roots) are appended
// only for restricted mode, whose spawned layer reads the worktree only and so
// cannot dyld-load system frameworks without them; read-only and workspace-write
// read the whole disk minus the denylist and never include them.
//
// Its only host access is the injected canonicalizer and the .git walk of
// carve-outs that exist (unmaskedSection), so its golden output and the M1
// contract suite run on any host.
func SeatbeltPolicy(rp ResolvedPolicy, dirs SessionDirs, canon Canonicalizer) (string, []DirParam) {
	if canon == nil {
		canon = identityCanon
	}
	// Writable roots and session directories were canonicalized when the session
	// started (Resolve, NewWrapper). They are named as recorded, never by where
	// a link put in their place since then leads.
	recorded := slices.Concat(rp.spawnedWritesAt(), dirs.List())
	ps := &paramSet{canon: func(p string) string {
		if slices.Contains(recorded, p) {
			return p
		}
		return canon(p)
	}}

	readKeys := readRootKeys(rp, dirs, ps)
	gitReadKeys := linkedGitReadKeys(rp, ps)
	read := buildAllowRule("file-read*", slices.Concat(readKeys, gitReadKeys))
	write := buildAllowRule("file-write*", writeRootKeys(rp, dirs, ps))
	network := networkSection(rp, readKeys)
	denials := denySection(rp, ps)

	base := strings.Replace(seatbeltBasePolicy, "; __SYSCTL_FLOOR__\n", seatbeltSysctlFloor, 1)
	sections := []string{base}
	if read != "" {
		sections = append(sections, "; read grants\n"+read)
	}
	if write != "" {
		sections = append(sections, "; write grants\n"+write)
	}
	if network != "" {
		sections = append(sections, "; network\n"+network)
	}
	// The macOS system read-roots a worktree-only process needs to exec/dyld-load.
	if rp.Mode == ModeRestricted {
		sections = append(sections, seatbeltPlatformDefaults)
	}
	// Authoritative denials come LAST so they override every allow above —
	// including the static platform-defaults' broad system grants. Under Seatbelt
	// the last matching rule wins, so an explicit (deny ...) is the only way to
	// carve a masked/protected path out of a broad allow; a require-not inside one
	// allow would leave a later allow (e.g. platform-defaults' /tmp) free to
	// re-grant it. (This mirrors Codex's own trailing (deny file-read* ...) for
	// unreadable globs.)
	if denials != "" {
		sections = append(sections, "; authoritative denials (override every allow above)\n"+denials)
	}
	if pins := pinSection(rp, dirs, ps); pins != "" {
		sections = append(sections, "; directories that may not be renamed or removed\n"+pins)
	}
	// The roots carved out of the mask (installed plugins and the user skills
	// directory) are re-granted read-only after the denials, for the same
	// last-match-wins reason, so they override the mask and nothing else.
	if regrants := unmaskedSection(rp, ps); regrants != "" {
		sections = append(sections, "; read-only roots carved out of the mask\n"+regrants)
	}

	return strings.Join(sections, "\n"), ps.params
}

// pinSection denies unlinking or renaming each chosen writable root, the
// session's scratch and temp, every directory inside them that must keep its
// place (pinnedDirs), and the workspace's .git with the directories holding it
// (GitLayout.pinnedPaths). The protected-name denies match canonical paths, so
// the directories above each name stay where they are. The rule names only the
// paths themselves, so what is inside them is unaffected. A per-worktree config
// surface pins only up to its worktrees root, whose scoped deny covers every
// entry.
func pinSection(rp ResolvedPolicy, dirs SessionDirs, ps *paramSet) string {
	sessionDirs := dirs.List()
	roots, names := worktreeConfigRoots(slices.Concat(rp.protectedNames(), rp.Git.otherConfigs))
	if rp.Git.CommonDir != "" {
		// denySection seeds this worktrees root's scoped deny.
		roots = append(roots, filepath.Join(rp.Git.CommonDir, "worktrees"))
	}
	for _, root := range roots {
		names = append(names, filepath.Join(root, "entry"))
	}
	// The git paths are already canonical, except that .git itself may be a
	// symlink, and then it is the link that keeps its place.
	pinned := rp.Git.pinnedPaths()
	if slices.Contains(rp.Spawned.WriteRoots, rp.Git.GitDir) {
		// A submodule's, whose place pinnedPaths leaves to its superproject:
		// granted whole here, it holds protected names.
		pinned = append(pinned, rp.Git.GitDir)
	}
	for _, dir := range slices.Concat(chosenWriteRoots(rp), sessionDirs, pinnedDirs(names, slices.Concat(rp.Spawned.WriteRoots, sessionDirs))) {
		pinned = append(pinned, ps.canon(dir))
	}
	slices.Sort(pinned)
	var literals strings.Builder
	for i, dir := range slices.Compact(pinned) {
		for _, k := range ps.defineCanonicalBothSpellings(fmt.Sprintf("PINNED_%d", i), dir) {
			literals.WriteString(" (literal (param " + quoteParam(k) + "))")
		}
	}
	if literals.Len() == 0 {
		return ""
	}
	return "(deny file-write-unlink" + literals.String() + ")"
}

// paramSet allocates uniquely-keyed -D dir params, applying the canonicalizer to
// each path exactly once as it is defined so callers never handle raw paths.
type paramSet struct {
	params []DirParam
	canon  Canonicalizer
}

// define records a KEY=canon(path) param and returns the key for reference in
// the policy text. Keys are generated (uppercase, digits, underscore) so they
// are always safe to quote directly — no path text ever becomes a key.
func (ps *paramSet) define(key, path string) string {
	ps.params = append(ps.params, DirParam{Key: key, Path: ps.canon(path)})
	return key
}

// readRootKeys allocates the read allow's root params. ReadAnywhere (read-only,
// workspace-write) grants "/" — reads are "anywhere minus the denylist", with the
// denylist subtracted authoritatively by denySection. Worktree-only (restricted)
// grants each read root plus the session's scratch and temp directories.
func readRootKeys(rp ResolvedPolicy, dirs SessionDirs, ps *paramSet) []string {
	if rp.Spawned.Read == ReadAnywhere {
		return []string{ps.define("READABLE_ROOT_0", "/")}
	}
	roots := dedupeRoots(slices.Concat(rp.Spawned.ReadRoots, dirs.List()))
	keys := make([]string, 0, len(roots))
	for i, root := range roots {
		keys = append(keys, ps.defineRead(fmt.Sprintf("READABLE_ROOT_%d", i), root)...)
	}
	return keys
}

// linkedGitReadKeys allocates file-read params for guarded linked git data
// targets in worktree-only modes without feeding them to networkSection.
func linkedGitReadKeys(rp ResolvedPolicy, ps *paramSet) []string {
	if rp.Spawned.Read == ReadAnywhere {
		return nil
	}
	targets := rp.guardedLinkedGitReadTargets()
	keys := make([]string, 0, len(targets))
	for i, target := range targets {
		keys = append(keys, ps.define(fmt.Sprintf("GIT_READABLE_ROOT_%d", i), target))
	}
	return keys
}

// defineRead records the read-grant param(s) for ONE read root: the canonical
// path, plus — when the root is named through a SYMLINK, so its literal spelling
// differs from that canonical path — a second KEY_LINK param for the literal
// spelling.
//
// Both names are needed, and neither alone widens the grant. Seatbelt evaluates
// the path a process ACTUALLY NAMES rather than the resolved one, so opening
// ~/.gitconfig with only its symlink TARGET granted is refused at the link
// itself ("unable to access '<home>/.gitconfig': Operation not permitted") —
// the exact shape in which a dotfile-managed global git config was unreadable
// under restricted mode. Verified against the live kernel in both directions:
// the converse grant, the link spelling alone, does NOT make an ungranted (or
// masked) target readable through the link. The literal param is therefore a
// SPELLING alias, never extra reach — the read-side counterpart of the firmlink
// alias defineBothSpellings emits, for the same reason.
func (ps *paramSet) defineRead(key, root string) []string {
	keys := []string{ps.define(key, root)}
	if literal := filepath.Clean(root); ps.canon(root) != literal {
		linkKey := key + "_LINK"
		ps.params = append(ps.params, DirParam{Key: linkKey, Path: literal})
		keys = append(keys, linkKey)
	}
	return keys
}

// writeRootKeys allocates the write allow's root params: each spawned write root
// plus the session's scratch and temp directories. The worktree root grants all
// of its .git (objects, refs,
// index, logs, HEAD, COMMIT_EDITMSG, …) — matching the bwrap backend, which binds
// the whole worktree writable — and denySection then subtracts the protected
// config/hook surfaces, so a commit works while a core.hooksPath redirect cannot
// be persisted. A linked worktree's external git-metadata roots are separate
// write roots; the main repo's config is under no write root (write-denied) yet
// stays readable.
func writeRootKeys(rp ResolvedPolicy, dirs SessionDirs, ps *paramSet) []string {
	roots := dedupeRoots(slices.Concat(rp.spawnedWritesAt(), dirs.List()))
	keys := make([]string, 0, len(roots))
	for i, root := range roots {
		keys = append(keys, ps.define(fmt.Sprintf("WRITABLE_ROOT_%d", i), root))
	}
	return keys
}

// denySection emits the authoritative trailing denials, each path a -D param
// referenced as BOTH a (literal ...) (the path itself, denying first-time
// creation) and a (subpath ...) (everything beneath it):
//
//   - Every masked path (secrets + pseudo-fs denylist) is denied for read AND
//     write, so no allow — the "/" read grant, a granted read root, or the
//     platform-defaults' broad system reads — can re-expose it. /dev/fd is the one
//     exception: it is process-local on macOS (the child's own fd table; evener's
//     fds never leak in) and is needed for shell process substitution, so the base
//     grants it and it is NOT re-denied here — the same treatment bwrap gives it
//     via its minimal --dev. The resolver still lists /dev/fd in MaskedPaths; the
//     backend realizes it safely rather than by denial.
//   - Every protected git surface (config, config.worktree, hooks, the .git
//     pointer, submodule configs, resolved config includes) is denied for WRITE
//     only (reads are allowed — git must read config), so a write to it is denied
//     even when it falls under a broad allow (e.g. a worktree placed under /tmp,
//     which platform-defaults would otherwise make writable).
//
// Each deny is emitted for BOTH firmlink spellings of its path (see
// defineBothSpellings):
// macOS firmlinks give a data-volume file a second real path that EvalSymlinks
// does not collapse, so a deny for one spelling alone is bypassable via the other.
//
// The per-worktree git config surfaces (<worktreesRoot>/<id>/config and
// config.worktree) are the one exception to per-path params: they are compacted
// into O(1) root-scoped denies (see worktreeConfigSurface). sandbox-exec
// recompiles the whole policy at every process start and its compile cost grows
// superlinearly with the rule and param count, so one literal per worktree made
// every sandboxed command on a worktree-heavy repository pay seconds of
// compilation before its command even began.
func denySection(rp ResolvedPolicy, ps *paramSet) string {
	var rules []string
	mi := 0
	for _, m := range rp.MaskedPaths {
		if isDeviceFloorException(m) {
			continue
		}
		for _, k := range ps.defineBothSpellings(fmt.Sprintf("MASKED_%d", mi), m) {
			rules = append(rules, "(deny file-read* file-write* "+literalAndSubpath(k)+")")
			// A unix-socket grant is a subpath of the read root, and a file mask
			// does not govern connect(), so deny outbound sockets under the mask
			// too: a gpg-agent socket inside the worktree's ~/.gnupg must stay
			// unreachable in restricted mode.
			if rp.Mode == ModeRestricted && rp.Network {
				rules = append(rules, unixSocketDeny(k))
			}
		}
		mi++
	}
	roots, others := worktreeConfigRoots(rp.Git.ProtectedPaths)
	denied := make(map[string]bool)
	deny := func(at string) {
		if denied[at] {
			return
		}
		for _, k := range ps.defineCanonicalBothSpellings(fmt.Sprintf("PROTECTED_%d", len(denied)), at) {
			rules = append(rules, "(deny file-write* "+literalAndSubpath(k)+")")
		}
		denied[at] = true
	}
	// A link is denied at its own place.
	denyLink := func(p string) { deny(filepath.Join(ps.canon(filepath.Dir(p)), filepath.Base(p))) }
	for _, p := range others {
		if slices.Contains(rp.Git.otherConfigs, p) {
			continue // denied below, by the links that lead there now
		}
		if link := rp.Git.linkAt(p); link != (gitLink{}) {
			denyLink(p)
			if isRealDir(link.place) {
				continue // writable, but for the protected paths in it
			}
		}
		deny(ps.canon(p))
	}
	// Seed the common git dir's worktrees root even when the checkout had no
	// linked worktrees at Resolve time: the first worktree created during the
	// session must have its config surfaces denied from session start — the
	// content-root grant would otherwise make them writable. dedupeRoots
	// merges this with any root the enumeration found.
	if rp.Git.CommonDir != "" {
		roots = append(roots, filepath.Join(rp.Git.CommonDir, "worktrees"))
	}
	roots = dedupeRoots(roots)
	// A config surface the scoped rule does not cover — a symlink escape, whether
	// it resolves outside the worktrees root or to a differently named file inside
	// it — gets a per-path deny in both firmlink spellings: the root-scoped rule
	// only matches the config-leaf shape, and git reads a symlinked config as
	// worktree configuration wherever it points.
	for _, root := range roots {
		for _, p := range linkedWorktreeConfigs(root) {
			places := physicalPlaces(p)
			last := len(places) - 1
			for _, link := range places[:last] {
				if !worktreeConfigScopedCovered(link, root) {
					denyLink(link)
				}
			}
			if c := ps.canon(places[last]); !worktreeConfigScopedCovered(c, root) {
				deny(c)
			}
		}
	}
	// One require-all rule per firmlink spelling of each worktrees root: the
	// subpath param scopes the deny to the root, and the regex tail matches
	// the per-worktree config surfaces beneath it (plus anything planted under
	// those names, mirroring the literal+subpath pair the per-path form
	// emitted). The tail is anchored by the spelling's component count — see
	// anchoredWorktreeConfigRegex — because seatbelt searches the regex over
	// the full resolved path; the root itself travels only as a -D param.
	for i, root := range roots {
		for _, k := range ps.defineBothSpellings(fmt.Sprintf("WORKTREE_CONFIG_%d", i), root) {
			rules = append(rules, "(deny file-write* (require-all "+subpathParam(k)+" (regex #\""+anchoredWorktreeConfigRegex(ps.pathForKey(k))+"\")))")
		}
	}
	return strings.Join(rules, "\n")
}

// pathForKey returns the path a defined param key carries.
func (ps *paramSet) pathForKey(key string) string {
	for _, p := range ps.params {
		if p.Key == key {
			return p.Path
		}
	}
	return ""
}

// worktreeConfigScopedCovered reports whether the root-scoped worktree-config
// rule for root covers canonical path p. It mirrors anchoredWorktreeConfigRegex
// exactly: the regex matches paths whose second component under the root is
// config or config.worktree, plus their descendants. A symlinked config
// surface resolving anywhere else stays outside the scoped rule and needs its
// own per-path deny.
func worktreeConfigScopedCovered(p, root string) bool {
	rel, ok := strings.CutPrefix(p, root+"/")
	if !ok {
		return false
	}
	segs := strings.Split(rel, "/")
	return len(segs) >= 2 && (segs[1] == "config" || segs[1] == "config.worktree")
}

// linkedWorktreeConfigs returns the config surfaces of the entries in worktrees
// directory root that a link redirects, whether the file is a link or its entry
// is. It looks each config name up in every entry, on every spawn, and that is
// the one part of a profile that grows with the worktree count. A lookup is all
// an entry without one costs.
func linkedWorktreeConfigs(root string) []string {
	entries, _ := os.ReadDir(root)
	var linked []string
	for _, e := range entries {
		for _, leaf := range worktreeConfigLeaves {
			p := filepath.Join(root, e.Name(), leaf)
			if e.Type()&fs.ModeSymlink != 0 || isSymlink(p) {
				linked = append(linked, p)
			}
		}
	}
	return linked
}

// anchoredWorktreeConfigRegex builds the worktree-config deny tail for one
// firmlink spelling of a worktrees root: the config segment must sit exactly
// one component past the worktree-id component of that spelling, so an
// ancestor directory named "config" cannot match the pattern through a suffix
// (seatbelt searches the regex over the full resolved path). The component
// count is the only root-derived value in the pattern — a number expressed as
// repeated groups, never path text — keeping the no-interpolation invariant.
// A worktrees root always ends in its "worktrees" segment, so the count is
// never zero.
func anchoredWorktreeConfigRegex(rootPath string) string {
	n := 0
	for seg := range strings.SplitSeq(strings.Trim(rootPath, "/"), "/") {
		if seg != "" {
			n++
		}
	}
	return "^" + strings.Repeat("(/[^/]+)", n) + `/[^/]+/(config|config\.worktree)(/.*)?$`
}

// worktreeConfigSurface reports whether p is a per-worktree git config surface —
// <root>/<id>/config or <root>/<id>/config.worktree, the shape
// gitDirProtectedSurfaces enumerates for every worktree directory — and returns
// the worktrees root.
//
// Recognition is shape-based, not restricted to the session's own admin roots:
// a protected include target under some content directory named "worktrees"
// groups too, over-denying writes to its siblings' config files (deny-side
// only). That trade buys submodule worktree roots — whose git dirs are neither
// CommonDir nor GitDir — the same O(1) treatment. Grouping by root also covers
// worktrees created after the policy resolved.
func worktreeConfigSurface(p string) (root string, ok bool) {
	if !slices.Contains(worktreeConfigLeaves, filepath.Base(p)) {
		return "", false
	}
	root = filepath.Dir(filepath.Dir(p))
	if filepath.Base(root) != "worktrees" {
		return "", false
	}
	return root, true
}

// worktreeConfigRoots separates names into the worktrees roots of the
// per-worktree config surfaces among them, each root once, and the others.
func worktreeConfigRoots(names []string) (roots, others []string) {
	seen := make(map[string]bool)
	for _, name := range names {
		root, ok := worktreeConfigSurface(name)
		if !ok {
			others = append(others, name)
		} else if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	return roots, others
}

// unmaskedSection re-grants each of rp.UnmaskedRoots for reading, under both
// firmlink spellings, since the mask it overrides was denied under both. For a
// root still under a mask it then denies any .git inside again (see
// ResolvedPolicy.Masks), matching the component with a path-free regex inside
// the root's subpath so no path text enters the policy. Seatbelt matches a file
// by its resolved path, so a .git symlinked to another directory in the root
// is denied at that target as well, found by the same walk bwrap uses; a tree
// that walk cannot vouch for gets no grant. With the user's own removal of
// Evener's config mask nothing masks the root, so no .git is denied.
func unmaskedSection(rp ResolvedPolicy, ps *paramSet) string {
	var grants, gitDenials []string
	for i, r := range rp.UnmaskedRoots {
		// Canonicalized once and granted at exactly the validated path, so a
		// root redirected in between (a symlink can appear after resolution)
		// cannot steer the grant elsewhere.
		canonical := ps.canon(r)
		if !rp.CarveOutResolvesTo(r, canonical) {
			continue
		}
		masked := rp.MasksWrite(r) || rp.MasksWrite(canonical)
		var linkedGitDirs []string
		// A root missing on the host has nothing to walk.
		if _, err := os.Lstat(canonical); masked && err == nil && !rp.ManagedWalkExempt(canonical) {
			found, complete := gitDirsUnder(canonical, gitWalkBudget)
			if !complete {
				continue
			}
			for _, g := range found {
				if !isGitName(filepath.Base(g)) {
					linkedGitDirs = append(linkedGitDirs, g)
				}
			}
		}
		gitBelow := gitBelowRootRegex(canonical)
		for _, k := range ps.defineCanonicalBothSpellings(fmt.Sprintf("UNMASKED_%d", i), canonical) {
			grants = append(grants, "(allow file-read* "+literalAndSubpath(k)+")")
			if masked {
				gitDenials = append(gitDenials, "(deny file-read* file-write* (require-all "+subpathParam(k)+" (regex #\""+gitBelow+"\")))")
			}
		}
		for j, g := range linkedGitDirs {
			for _, k := range ps.defineCanonicalBothSpellings(fmt.Sprintf("UNMASKED_%d_GIT_%d", i, j), g) {
				gitDenials = append(gitDenials, "(deny file-read* file-write* "+literalAndSubpath(k)+")")
			}
		}
		// Seatbelt checks a symlink on the way by the path the process names,
		// so reaching the root by its literal spelling (the base_directory a
		// skill advertises, through a dotfile-managed ~/.config/evener) needs
		// each link on that spelling readable as metadata. That exposes the
		// link itself, never its target: the target is granted above or not
		// at all.
		for j, link := range ps.symlinksOnSpelling(r) {
			key := fmt.Sprintf("UNMASKED_%d_LINK_%d", i, j)
			ps.params = append(ps.params, DirParam{Key: key, Path: link})
			grants = append(grants, "(allow file-read-metadata (literal (param "+quoteParam(key)+")))")
		}
	}
	return strings.Join(append(grants, gitDenials...), "\n")
}

// gitBelowRootRegex returns the path-free regex matching a .git component
// below root: one more .git component than root's own path has. Seatbelt
// matches it against the whole path, so a root under a .git directory (a
// config kept in a dotfiles repository's .git) must not count that one; both
// firmlink spellings of a root have the same count.
func gitBelowRootRegex(root string) string {
	n := 0
	for c := range strings.SplitSeq(root, string(filepath.Separator)) {
		if isGitName(c) {
			n++
		}
	}
	return strings.Repeat(`/\.[Gg][Ii][Tt](/.*)?`, n) + `/\.[Gg][Ii][Tt](/|$)`
}

// symlinksOnSpelling returns the directories on path's literal spelling, path
// included, that are symlinks: those whose canonical form is not their
// parent's canonical form plus their name.
func (ps *paramSet) symlinksOnSpelling(path string) []string {
	var links []string
	for p := filepath.Clean(path); filepath.Dir(p) != p; p = filepath.Dir(p) {
		if ps.canon(p) != filepath.Join(ps.canon(filepath.Dir(p)), filepath.Base(p)) {
			links = append(links, p)
		}
	}
	return links
}

// dataVolumePrefix is the APFS data-volume mount point macOS firmlinks a file's
// root-level spelling onto: /Users/x and /System/Volumes/Data/Users/x are the
// same inode. filepath.EvalSymlinks does not collapse a firmlink, so both
// spellings reach the kernel unresolved and each must be denied independently.
const dataVolumePrefix = "/System/Volumes/Data"

// firmlinkAlias returns the OTHER firmlink spelling of an already-canonical macOS
// path: the stripped root spelling for a path already under the data volume, or
// the data-volume alias for any other path. It returns path unchanged only for
// the data-volume mount point itself, which has no distinct alias.
func firmlinkAlias(path string) string {
	if path == dataVolumePrefix {
		return path
	}
	if rest, ok := strings.CutPrefix(path, dataVolumePrefix+"/"); ok {
		return "/" + rest
	}
	return dataVolumePrefix + path
}

// defineBothSpellings records a param KEY=canon(path) plus, when the canonical
// path has a distinct firmlink spelling, a second KEY_ALIAS param for that
// spelling, and returns the key(s) to reference in the rule. Emitting a deny for
// both spellings closes the firmlink-alias bypass (see firmlinkAlias), and a
// re-grant over such a deny needs both spellings to match it. It is used only by
// the Seatbelt policy generator, so the alias transform — which is macOS
// specific — never reaches the bwrap backend, which builds its own denials.
func (ps *paramSet) defineBothSpellings(key, path string) []string {
	return ps.defineCanonicalBothSpellings(key, ps.canon(path))
}

// defineCanonicalBothSpellings is defineBothSpellings for a path already
// canonicalized, so the param names exactly the path the caller validated.
func (ps *paramSet) defineCanonicalBothSpellings(key, canonical string) []string {
	ps.params = append(ps.params, DirParam{Key: key, Path: canonical})
	keys := []string{key}
	if alias := firmlinkAlias(canonical); alias != canonical {
		aliasKey := key + "_ALIAS"
		ps.params = append(ps.params, DirParam{Key: aliasKey, Path: alias})
		keys = append(keys, aliasKey)
	}
	return keys
}

// isDeviceFloorException reports whether a masked path is one the base policy
// intentionally grants and must not be re-denied: /dev/fd (process-local, needed
// for stdio/process-substitution).
func isDeviceFloorException(path string) bool {
	return path == "/dev/fd"
}

// literalAndSubpath renders the two filters that together deny a path itself and
// everything beneath it: (literal (param K)) (subpath (param K)).
func literalAndSubpath(key string) string {
	return "(literal (param " + quoteParam(key) + ")) (subpath (param " + quoteParam(key) + "))"
}

// unixSocketDeny denies outbound connects to a unix socket at key or beneath it.
// It takes the same MASKED_i params the file deny uses, so the two always name
// the same masked paths and spellings.
func unixSocketDeny(key string) string {
	return "(deny network-outbound (remote unix-socket (literal (param " + quoteParam(key) +
		"))) (remote unix-socket (subpath (param " + quoteParam(key) + "))))"
}

// buildAllowRule renders an (allow <action> (subpath (param KEY)) ...) rule over
// the given root param keys, or "" when there are none. Masked/protected paths
// that fall under a root are NOT carved out here; denySection subtracts them
// authoritatively after every allow.
func buildAllowRule(action string, rootKeys []string) string {
	if len(rootKeys) == 0 {
		return ""
	}
	comps := make([]string, 0, len(rootKeys))
	for _, k := range rootKeys {
		comps = append(comps, subpathParam(k))
	}
	return "(allow " + action + "\n  " + strings.Join(comps, "\n  ") + "\n)"
}

// networkSection is the network allow, appended only when egress is on.
//
// Restricted mode gets a closed outbound set instead of the blanket allow:
// TCP/UDP, the mDNSResponder resolver socket, and a unix-socket grant
// per read root (the params the file-read allow already defines, so no read-root
// path text enters the policy). Read-only and workspace-write keep the blanket
// allow byte-for-byte; the ruling is documented in docs/internals/sandbox-internals.md.
// net=off returns "" — the base's (deny default) then blocks all egress with no
// explicit deny.
func networkSection(rp ResolvedPolicy, readKeys []string) string {
	if !rp.Network {
		return ""
	}
	var out strings.Builder
	if rp.Mode != ModeRestricted {
		out.WriteString("(allow network-outbound)\n")
	} else {
		out.WriteString("(allow network-outbound\n  (remote tcp)\n  (remote udp)\n  (literal \"/private/var/run/mDNSResponder\"))\n")
		// ReadAnywhere has no roots to name, and (subpath "/") would restore the
		// blanket this branch exists to remove. Resolve never pairs it with
		// restricted mode; a hand-built policy gets TCP/UDP and no unix grant.
		if rp.Spawned.Read != ReadAnywhere {
			for _, key := range readKeys {
				out.WriteString("(allow network-outbound (remote unix-socket " + subpathParam(key) + "))\n")
			}
		}
	}
	out.WriteString("(allow network-inbound)\n")
	out.WriteString(seatbeltNetworkPolicy)
	return out.String()
}

// seatbeltArgs assembles the full sandbox-exec argv:
//
//	[execPath, "-p", policyText, "-DKEY=path"..., "--", argv...]
//
// It is pure (execPath is passed in, not resolved) so it is exercised on any
// host; the darwin wrapper supplies the hard-coded /usr/bin/sandbox-exec path.
// The "--" separates sandbox-exec's own flags from the confined command, and
// each -D param carries a root/exclusion path out-of-band so no path text enters
// the policy string.
func seatbeltArgs(execPath, policyText string, params []DirParam, argv []string) []string {
	out := make([]string, 0, 3+len(params)+1+len(argv))
	out = append(out, execPath, "-p", policyText)
	for _, p := range params {
		out = append(out, "-D"+p.Key+"="+p.Path)
	}
	out = append(out, "--")
	out = append(out, argv...)
	return out
}

// subpathParam renders a (subpath (param "KEY")) grant.
func subpathParam(key string) string { return "(subpath (param " + quoteParam(key) + "))" }

// quoteParam double-quotes a generated param key. Keys are produced by this
// package from a fixed alphabet (uppercase letters, digits, underscore), never
// from path text, so a raw double-quote wrap needs no escaping — TestParamKeys
// pins that invariant.
func quoteParam(key string) string { return `"` + key + `"` }

// appendNonEmpty appends v to s only when it is not blank, so a missing
// directory never becomes an empty grant root.
func appendNonEmpty(s []string, v string) []string {
	if strings.TrimSpace(v) != "" {
		return append(s, v)
	}
	return s
}

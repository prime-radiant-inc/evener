package execenv

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
)

// This file holds sandboxFS's platform-independent policy logic — denial
// classification, root containment, and path arithmetic — and builds on every
// platform. The fd-anchored enforcement operations live in
// securepath_fdops_unix.go (linux/darwin); securepath_other.go supplies
// fail-closed stand-ins elsewhere.

// sandboxFS enforces a resolved sandbox policy on file operations using
// fd-anchored, symlink-refusing primitives. It is the in-process (privileged)
// enforcement layer described in the sandboxing design's "Race-safe path
// enforcement" section: it never re-opens a path after checking it, so a
// concurrent symlink swap between the check and the I/O makes the operation fail
// rather than redirect.
//
// A sandboxFS is built once per LocalExecutionEnvironment from its resolved
// policy (see e.sandbox()) and is only ever constructed for a policy that
// confines the file tools — every enforced mode, plus the write-blocked off
// policy a read-only delegate degrades to where no OS backend can enforce one.
// Plain off mode / a nil policy never builds one, so those paths keep today's
// afero/os behavior byte-for-byte. It caches an O_DIRECTORY fd for each allowed
// root the first time that root is used, so a later swap of the root directory
// itself cannot redirect resolution.
//
// The file-operation methods are safe for concurrent use with each other. close()
// is NOT — it releases the cached root fds — so it never runs while an operation
// holds the layer: the environment retires a layer it stops handing out (a
// rebuild after the session scratch moved, a policy replacement, or teardown),
// and the layer closes itself once retired AND drained, whichever of the two
// comes last (retire, release).
type sandboxFS struct {
	apps   *os.File // Borrowed pinned root, kept live while this layer is in use.
	policy *sandbox.ResolvedPolicy

	// grant, when its path is non-empty, is a single per-invocation grant (M7
	// escalation approve). It widens ONLY root-containment for EXACTLY one
	// operation: a read/write of grant.path lands at grant.target, the location
	// the human approved, opened through a "/"-anchored open that refuses EVERY
	// symlink (parent and leaf). The operation is refused when grant.path no
	// longer resolves to grant.target, so a symlink retargeted after approval
	// cannot redirect it. It never overrides masking or git-protection, and never
	// widens a sibling or a subtree. It is set only on a short-lived clone
	// (WithSandboxInvocationGrant) used for one tool re-dispatch, never on a
	// durable env, so it cannot outlive the invocation.
	grant invocationGrant

	// refusal, when set, is the stored refusal of an environment whose
	// sandbox could not be built; every denial reports it instead.
	refusal error

	// canonicalRecheck mirrors canonicalRecheckRequired by default and lives
	// per-instance so tests exercising case/normalization-insensitive rechecks
	// on Linux never mutate a package global (which would race under
	// parallel go test -race runs).
	canonicalRecheck bool

	mu      sync.Mutex
	rootFds map[string]int // canonical root path → cached O_DIRECTORY fd
	// staleFds are carve-out root fds dropped from rootFds once they no longer
	// held their pinned place. An operation may still be using one, so they
	// are closed once the layer drains (release) or closes, not at once; no
	// operation that starts later can reach them.
	staleFds []int

	// inUse counts the file-tool operations currently holding this layer: the
	// environment acquires it for an operation under sbMu when it hands the
	// layer out, and the operation releases it on completion. retired is set
	// once the environment stops handing the layer out; the layer closes when
	// it is both retired and drained, from whichever of retire and release
	// observes that last. closed is set by close; the root fds are gone from
	// then on.
	inUse   atomic.Int32
	retired atomic.Bool
	closed  atomic.Bool
}

// acquire records an operation holding s; nil-safe so a caller can pair it
// unconditionally with release. Only a layer the environment still hands out
// is ever acquired (under sbMu), so a retired layer's count only falls.
func (s *sandboxFS) acquire() {
	if s != nil {
		s.inUse.Add(1)
	}
}

// release records the completion of an operation acquire counted, and closes
// the layer if it was retired meanwhile and this was its last operation.
func (s *sandboxFS) release() {
	if s == nil {
		return
	}
	if s.inUse.Add(-1) == 0 {
		if s.retired.Load() {
			s.close()
			return
		}
		s.closeStaleFds()
	}
}

// retire takes s out of service: it closes now if no operation holds it, and
// otherwise on the completing release. close is idempotent, so the retire and
// the release that both observe "retired and drained" cannot double-free.
func (s *sandboxFS) retire() {
	if s == nil {
		return
	}
	s.retired.Store(true)
	if s.inUse.Load() == 0 {
		s.close()
	}
}

// rootDead reports whether root is gone from beneath a running session: its
// descriptor references a directory unlinked from the filesystem (link count
// zero), or, for a root never opened yet, its path no longer names a directory.
// A root that openRootDir cannot open for a policy reason (a carve-out swapped
// for a symlink) is NOT dead — that is the operation's own refusal to report, so
// it is left for the normal resolution and never replaced with this one. A live
// directory whose logical path merely happens to be missing (a rename swap, or
// the confined-file root of TestConfinedFileRecoveryCapturedHost, which is
// pre-opened and cached at construction) keeps a positive link count and opens
// normally, so it is not dead either. rootFd caches the descriptor it returns,
// exactly as the subsequent operation would.
func (s *sandboxFS) rootDead(root string) bool {
	fd, err := s.rootFd(root)
	if err != nil {
		return isAbsentRemove(err)
	}
	return fdUnlinked(fd)
}

// newSandboxFS builds a sandboxFS for a file-tool-confining resolved policy. The
// caller (e.sandbox()) guarantees policy != nil and policy.FileToolConfined().
//
// sessionDirs are the concrete session scratch and temp directories (via the
// env's Wrapper or, for a wrapper-less write-blocked env, the ones it owns)
// folded into the policy's file-tool grants via WithSessionScratch: Resolve ran
// before they existed, so p alone never carries them. A caller with neither (an
// unsandboxed one, or a policy resolved without them) leaves p untouched.
func newSandboxFS(p *sandbox.ResolvedPolicy, sessionDirs ...string) *sandboxFS {
	policy := p
	for _, dir := range sessionDirs {
		granted := policy.WithSessionScratch(dir)
		policy = &granted
	}
	return &sandboxFS{
		policy:           policy,
		canonicalRecheck: canonicalRecheckRequired || policyNeedsCaseRecheck(policy),
		rootFds:          map[string]int{},
	}
}

// newScratchSandboxFS builds the narrow fd-anchored layer used by an
// unsandboxed environment for its already-provisioned session scratch root.
// The ordinary sandbox policy cannot be used here: ModeOff intentionally keeps
// the workspace's existing byte-for-byte behavior, while this one root still
// needs the same no-symlink, race-safe write primitive as an enforced grant.
func newScratchSandboxFS(root string) *sandboxFS {
	policy := &sandbox.ResolvedPolicy{
		Mode: sandbox.ModeRestricted,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{root},
			WriteRoots: []string{root},
		},
	}
	return newSandboxFS(policy)
}

// Denial reasons. A masked (credential/pseudo-fs) reason also marks the denial
// Sensitive, so sandbox.DeniedError.Redacted collapses the path to a <denied>
// token (the basename of a secret path is itself sensitive); the others redact
// to a basename.
const (
	denyReasonMasked       = "credential or pseudo-filesystem path is masked"
	denyReasonProtected    = "git config/hook surface is read-only under sandbox"
	denyReasonOutsideRead  = "outside the sandbox's readable roots"
	denyReasonOutsideWrite = "outside the sandbox's writable roots"
	denyReasonWriteDenied  = "writes are denied in this sandbox mode"
	denyReasonSymlink      = "refuses to traverse a symlinked or non-directory path component"
	denyReasonEscape       = "path resolves outside the sandbox root"
	denyReasonRootTarget   = "cannot operate on a sandbox root itself"
)

// invocationGrant is one approved per-invocation grant: path is the spelling the
// tool call names, and target is where the human approved the operation
// landing (grantTarget of path when the approval card was raised).
type invocationGrant struct {
	path, target string
}

// grantTarget returns where a granted operation on abs lands: abs with every
// symlink in its parent directory resolved. The final component is kept as
// spelled, because the file tools never follow a symlinked final component. ok
// is false when the parent cannot be resolved (it does not exist), since a
// grant never creates directories.
func grantTarget(abs string) (target string, ok bool) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", false
	}
	return filepath.Join(parent, filepath.Base(abs)), true
}

// isGranted reports whether abs is exactly this fs's single per-invocation granted
// path (never a sibling, never a subtree — precisely one leaf).
func (s *sandboxFS) isGranted(abs string) bool {
	return s.grant.path != "" && abs == s.grant.path
}

// underMasked reports whether the resolved policy masks abs (a secrets/pseudo-fs
// path not inside a root carved out of the mask; see ResolvedPolicy.Masks).
func (s *sandboxFS) underMasked(abs string) bool {
	return s.underMaskedFold(abs, false)
}

// denyOutsideRoots builds a containment denial for abs. It names, as
// GrantTarget, the location an approval would reach, and only when a grant
// could complete the operation there, so an approval card is never offered for
// an operation the grant would refuse after Allow (sandbox.DeniedError.
// GrantTarget). The denial the model sees is the plain containment denial
// either way: what the filesystem outside the roots looks like — a symlink, a
// masked target, a missing directory — never reaches the model through it.
func (s *sandboxFS) denyOutsideRoots(tool, abs, reason string, write bool) error {
	if s.refusal != nil {
		return s.refusal
	}
	d := s.denial(tool, abs, reason)
	d.GrantTarget = s.grantableTarget(abs, write)
	return d
}

// grantableTarget returns where a grant for abs would land, or "" when the
// grant would refuse there: the parent does not exist, the final component is
// a symlink, either spelling is masked, or (for a write) either spelling is a
// git-protected surface.
func (s *sandboxFS) grantableTarget(abs string, write bool) string {
	target, ok := grantTarget(abs)
	if !ok {
		return ""
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return ""
		}
		// A read card's preflight opens the target before the human approves
		// it, and a special file can act at open: a nonblocking read of a FIFO
		// connects a reader and releases a waiting producer, losing its output.
		// Only a regular file or a directory is a safe preflight target.
		if !write && !info.Mode().IsRegular() && !info.IsDir() {
			return ""
		}
	}
	masked := s.underMasked
	if write {
		masked = s.underMaskedForWrite
	}
	if masked(abs) || masked(target) {
		return ""
	}
	if write && (s.underProtected(abs) || s.underProtected(target)) {
		return ""
	}
	// Match the card to the recheck a grant applies after Allow: a case variant
	// on a case-insensitive volume, or the macOS data-volume firmlink, passes
	// the textual checks above while the kernel's canonical path names a masked
	// or git-protected surface. Offering that card would promise an operation
	// the grant then refuses (#6115).
	if s.grantFdRecheckRefuses(target, write) {
		return ""
	}
	return target
}

// deny reports a file-tool denial: the layer's stored refusal when it has one,
// otherwise a typed *sandbox.DeniedError (denial).
func (s *sandboxFS) deny(tool, denyPath, reason string) error {
	if s.refusal != nil {
		return s.refusal
	}
	return s.denial(tool, denyPath, reason)
}

// denial builds a typed *sandbox.DeniedError for a file-tool denial. Its
// Redacted method is the ONE rule that turns the path into an audit-safe form.
// Command/OutputSoFar are left empty — those belong to the shell/kernel denials
// M3 populates.
func (s *sandboxFS) denial(tool, denyPath, reason string) *sandbox.DeniedError {
	// A masked (credential/pseudo-fs) denial is Sensitive: neither the model
	// message nor DeniedError.Redacted may echo even the basename (id_rsa,
	// credentials, environ would reveal which secret was probed). Other reasons —
	// outside a root, a read-only git surface, a symlink component — carry an
	// informative non-secret path, so they keep the basename.
	sensitive := reason == denyReasonMasked
	modelReason := reason
	if !sensitive {
		// Tell the model the box is immutable — a per-session policy no tool call can
		// relax — so it stops retrying the same denied path. Mode-agnostic and
		// accurate for every mode.
		modelReason = reason + "; this sandbox policy is fixed for the session"
	}
	if reason == denyReasonSymlink {
		// The confined open (openat2/RESOLVE_NO_SYMLINKS on Linux, an O_NOFOLLOW
		// tail walk on darwin) already made the security decision and cannot say
		// WHICH path component was the symlink — the kernel returns one ELOOP for
		// the whole resolution. This is a purely informational, best-effort re-walk
		// AFTER the denial to make the message name the actual offending component,
		// never a second vote on whether to allow anything.
		if diag := s.symlinkDenialDiagnostic(denyPath); diag != "" {
			modelReason = modelReason + "; " + diag
		}
	}
	return &sandbox.DeniedError{
		Mode:       s.policy.Mode,
		Tool:       tool,
		Path:       denyPath,
		Reason:     modelReason,
		Sensitive:  sensitive,
		ReasonKind: denialReasonKind(reason),
	}
}

// symlinkDenialDiagnostic best-effort walks deniedPath component by component
// with plain (unconfined) os.Lstat, looking for the first component that is
// itself a symlink, and returns a message naming it and its resolved target —
// or "" if the walk finds nothing to report. It exists only to make a
// DenialSymlink message more useful: the confined resolver that produced the
// denial cannot say which component was the symlink (see deny()'s comment), so
// this re-derives that fact for humans/models from the outside.
//
// Where the walk STARTS depends on which enforcement shape produced the denial,
// via containingRoot (the same helper openRead/openWrite use):
//   - denyPath under a granted root (openInRoot): the confined resolver
//     deliberately TOLERATES a symlinked ANCESTOR of the root — the root fd is
//     opened once with a plain, symlink-following open (see
//     TestReadToleratesSymlinkedAncestor) — and only refuses a symlink
//     COMPONENT INSIDE the root. The walk is anchored at the root and covers
//     only the in-root tail, so it never reports that tolerated ancestor
//     symlink (e.g. macOS's own /var → /private/var, or a symlinked $HOME) in
//     place of the actual in-root offender.
//   - denyPath under no granted root (openAnywhereMinusMasked / a per-invocation
//     grant): that shape opens from "/" refusing EVERY symlink with no
//     ancestor tolerance at all, so walking the full path from "/" is exactly
//     what matches its enforcement and correctly finds the offender there too.
//
// Safety: this NEVER decides whether anything is allowed — the denial already
// happened — and it never opens or reads through the symlink, only its own
// target string via os.Readlink. It degrades silently (returns "") on any
// error: the path may no longer exist (TOCTOU, fine for a diagnostic), a
// component may be unreadable, or nothing along the path may be a symlink from
// this vantage point (e.g. confinement gives a different view than the raw
// filesystem). A failure here must never surface as an error from deny() — it
// can only make the message plainer, never break the denial itself.
func (s *sandboxFS) symlinkDenialDiagnostic(deniedPath string) string {
	abs, err := filepath.Abs(deniedPath)
	if err != nil {
		return ""
	}
	abs = filepath.Clean(abs)

	// Anchor at the containing root when there is one — the walk must stay
	// below it so a tolerated ancestor symlink is never reported. Outside every
	// granted root, that enforcement shape refuses every symlink from "/" with
	// no ancestor tolerance, so walking the full path from "/" matches it.
	root := string(filepath.Separator)
	rel := strings.TrimPrefix(abs, string(filepath.Separator))
	if r, rl, ok := containingRoot(s.policy.FileTool.ReadRoots, abs); ok {
		root, rel = r, rl
	} else if r, rl, ok := containingRoot(s.policy.FileTool.WriteRoots, abs); ok {
		root, rel = r, rl
	}

	cur := root
	for _, comp := range sandbox.RelComponents(rel) {
		cur = filepath.Join(cur, comp)
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			return "" // gone or unreadable by probe time: no report, not an error
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, rerr := os.Readlink(cur)
		if rerr != nil {
			return ""
		}
		return fmt.Sprintf("%q is a symlink to %q; scope the request below the resolved location instead of through the symlink", cur, target)
	}
	return ""
}

// denialReasonKind maps a display-text reason to its typed classification, so the
// two never diverge from one place (deny() is the single construction site). M7's
// escalation eligibility keys on the typed kind, never on this text.
func denialReasonKind(reason string) sandbox.DenialReason {
	switch reason {
	case denyReasonOutsideRead:
		return sandbox.DenialOutsideReadRoots
	case denyReasonOutsideWrite:
		return sandbox.DenialOutsideWriteRoots
	case denyReasonWriteDenied:
		return sandbox.DenialWritesDisabled
	case denyReasonMasked:
		return sandbox.DenialMasked
	case denyReasonProtected:
		return sandbox.DenialGitProtected
	case denyReasonSymlink:
		return sandbox.DenialSymlink
	case denyReasonEscape:
		return sandbox.DenialEscape
	case denyReasonRootTarget:
		return sandbox.DenialRootTarget
	default:
		return sandbox.DenialUnspecified
	}
}

// underMaskedForWrite is underMasked for a write: the carve-outs are read-only,
// so a write into one is denied like a write into the rest of the mask.
func (s *sandboxFS) underMaskedForWrite(abs string) bool {
	return s.underMaskedFold(abs, true)
}

// underMaskedFold checks exact policy masking and, when canonicalRecheck is
// active, also matches masked paths under Unicode case folding while preserving
// unmasked read-only carve-outs (and keeping .git masked inside them). This
// closes case-insensitive mounts whose kernel fd path echoes lookup casing
// (e.g. "/work/.ENV" or "/home/u/.SSH/id_rsa").
func (s *sandboxFS) underMaskedFold(abs string, write bool) bool {
	if !s.canonicalRecheck {
		if write {
			return s.policy.MasksWrite(abs)
		}
		return s.policy.Masks(abs)
	}
	clean := sandbox.StripDataVolumeAlias(filepath.Clean(abs))
	if write {
		if s.policy.MasksWrite(abs) {
			return true
		}
		return slices.ContainsFunc(s.policy.MaskedPaths, func(m string) bool {
			return equalOrUnderFold(clean, sandbox.StripDataVolumeAlias(filepath.Clean(m)))
		})
	}
	exactMasked := s.policy.Masks(abs)
	if !exactMasked {
		matched := slices.ContainsFunc(s.policy.MaskedPaths, func(m string) bool {
			return equalOrUnderFold(clean, sandbox.StripDataVolumeAlias(filepath.Clean(m)))
		})
		if !matched {
			return false
		}
	}
	for _, root := range s.policy.UnmaskedRoots {
		cr := sandbox.StripDataVolumeAlias(filepath.Clean(root))
		prefix, ok := foldPrefix(clean, cr)
		if !ok {
			continue
		}
		if exactMasked && identifier.PathUnder(clean, cr) {
			// Exact match already evaluated inside Masks (e.g. .git or live overlap).
			return true
		}
		if !identifier.PathUnder(clean, cr) && !sameInode(prefix, cr) {
			// On a case-sensitive volume a sibling directory differing only in
			// letter case is distinct from the unmasked carve-out.
			continue
		}
		return s.policy.Masks(cr) || hasGitSegmentBelowFold(clean, cr)
	}
	return true
}

// sameInode compares two path spellings without following symlinks to confirm
// they name the same filesystem entry. Tests swap it to simulate case-folding
// aliases on a case-sensitive host.
var sameInode = sameInodeOnDisk

func sameInodeOnDisk(a, b string) bool {
	fa, aerr := os.Lstat(a)
	fb, berr := os.Lstat(b)
	return aerr == nil && berr == nil && os.SameFile(fa, fb)
}

// foldPrefix returns the prefix of p matching root's path depth when
// equalOrUnderFold(p, root) is true.
func foldPrefix(p, root string) (string, bool) {
	const sep = string(filepath.Separator)
	p, root = filepath.Clean(p), filepath.Clean(root)
	if !equalOrUnderFold(p, root) {
		return "", false
	}
	if root == sep {
		return sep, true
	}
	depth := strings.Count(root, sep)
	if !strings.HasPrefix(p, sep) {
		depth++
	}
	pos := 0
	for i := range depth + 1 {
		idx := strings.Index(p[pos:], sep)
		if idx < 0 {
			return p, true
		}
		if i == depth {
			return p[:pos+idx], true
		}
		pos += idx + 1
	}
	return p, true
}

// hasGitSegmentBelowFold reports whether p contains a .git component (in any
// letter case) strictly beneath root, given equalOrUnderFold(p, root) is true.
func hasGitSegmentBelowFold(p, root string) bool {
	const sep = string(filepath.Separator)
	p, root = filepath.Clean(p), filepath.Clean(root)
	if strings.EqualFold(p, root) {
		return false
	}
	if root != sep {
		for {
			_, pRest, pMore := strings.Cut(p, sep)
			_, rRest, rMore := strings.Cut(root, sep)
			if !rMore {
				p = pRest
				break
			}
			if !pMore {
				return false
			}
			p, root = pRest, rRest
		}
	} else {
		p = strings.TrimPrefix(p, sep)
	}
	for seg := range strings.SplitSeq(p, sep) {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	return false
}

// underProtected reports whether abs is at or beneath any git config/hook surface
// the resolved policy protects (write-denied even inside a writable root), or in
// a worktree registry that refuses it.
func (s *sandboxFS) underProtected(abs string) bool {
	holds := func(p string) bool { return identifier.PathUnder(abs, p) }
	return slices.ContainsFunc(s.policy.GitSurfacesHolding(abs), holds) ||
		slices.ContainsFunc(s.policy.RegistriesRefusing(abs, false), holds)
}

// equalOrUnderFold reports whether p equals or lies beneath root under Unicode
// case folding without allocating path-segment slices.
func equalOrUnderFold(p, root string) bool {
	const sep = string(filepath.Separator)
	p, root = filepath.Clean(p), filepath.Clean(root)
	if strings.EqualFold(p, root) {
		return true
	}
	if root == sep {
		return strings.HasPrefix(p, sep)
	}
	for {
		pSeg, pRest, pMore := strings.Cut(p, sep)
		rSeg, rRest, rMore := strings.Cut(root, sep)
		if !strings.EqualFold(pSeg, rSeg) {
			return false
		}
		if !rMore {
			return true
		}
		if !pMore {
			return false
		}
		p, root = pRest, rRest
	}
}

func (s *sandboxFS) denyPathPolicy(tool, orig, target string, fold, subtree bool) error {
	t := sandbox.StripDataVolumeAlias(filepath.Clean(target))
	match := func(paths []string) bool {
		for _, p := range paths {
			cp := sandbox.StripDataVolumeAlias(filepath.Clean(p))
			if t == cp || identifier.PathUnder(t, cp) || (fold && equalOrUnderFold(t, cp)) ||
				(subtree && (identifier.PathUnder(cp, t) || (fold && equalOrUnderFold(cp, t)))) {
				return true
			}
		}
		return false
	}
	if match(s.policy.MaskedPaths) {
		return s.deny(tool, orig, denyReasonMasked)
	}
	if match(s.policy.GitSurfacesHolding(t)) || match(s.policy.RegistriesRefusing(t, subtree)) {
		return s.deny(tool, orig, denyReasonProtected)
	}
	return nil
}

// ---- shared, platform-independent primitives ----

// containingRoot returns the first root that contains abs, the slash-relative
// path from that root to abs (".": abs is the root itself), and ok.
//
// It first tries a direct lexical match — the common case where a root and abs
// share a spelling — which needs no syscalls. When every root misses lexically it
// retries tolerating an ANCESTOR-spelling difference: the resolver canonicalizes a
// granted root to its real path (e.g. macOS /var → /private/var, or a symlinked
// project/home parent) while the env still spells the target through the symlinked
// ancestor, so `/private/var/…/wt` and `/var/…/wt/file` name the same worktree yet
// mismatch textually. relUnderRealAncestor resolves that mismatch by the roots'
// real paths while keeping the in-root tail LITERAL, so a symlinked ancestor of the
// root is tolerated but a symlink COMPONENT inside the root stays in the tail for
// the fd walk to refuse. A genuinely out-of-root path matches no root's real
// ancestor and stays denied (containment is not weakened).
func containingRoot(roots []string, abs string) (root, rel string, ok bool) {
	abs = filepath.Clean(abs)
	for _, r := range roots {
		if abs == r {
			return r, ".", true
		}
		if identifier.PathUnder(abs, r) {
			rl, err := filepath.Rel(r, abs)
			if err != nil {
				continue
			}
			return r, filepath.ToSlash(rl), true
		}
	}
	for _, r := range roots {
		if rel, ok := relUnderRealAncestor(r, abs); ok {
			return r, rel, true
		}
	}
	return "", "", false
}

// readAnchor returns the granted root a read of abs is anchored at, and the
// slash-relative path from that root to abs. In the read-anywhere modes the
// writable roots come first (the worktree and any extra writable roots). The
// write-blocked shapes, read-only and the degraded read-only delegate, have none,
// so their worktree arrives as a READ root instead: without an anchor, a workspace
// reached through a symlinked ancestor would be entirely unreadable. Anchoring
// widens nothing there, since reads are already allowed anywhere minus the denylist.
func (s *sandboxFS) readAnchor(abs string) (root, rel string, ok bool) {
	if s.policy.FileTool.Read != sandbox.ReadWorktreeOnly {
		if root, rel, ok = containingRoot(s.policy.FileTool.WriteRoots, abs); ok {
			return root, rel, true
		}
	}
	return containingRoot(s.policy.FileTool.ReadRoots, abs)
}

// realPathIn returns the real path of rel beneath root: root with its links
// resolved, then rel, which is opened with no link anywhere in it. The policy's
// masked and protected paths include their real paths, so judging this one finds
// them however the caller spelled the root, without the kernel's report of an
// opened fd.
func (s *sandboxFS) realPathIn(root, rel string) string {
	canon, ok := s.policy.FileToolRootAt(root)
	if !ok {
		canon = resolveDanglingSymlinks(root)
	}
	return filepath.Join(canon, filepath.FromSlash(rel))
}

// realReadPath returns the real path openRead opens for the directory abs. Outside
// every granted root that is the path itself, which is opened with no link in it. A
// per-invocation grant names one file, never a directory.
func (s *sandboxFS) realReadPath(abs string) string {
	if root, rel, ok := s.readAnchor(abs); ok {
		return s.realPathIn(root, rel)
	}
	return abs
}

// relUnderRealAncestor reports whether abs lies under root when only their ANCESTOR
// spelling differs (a symlinked ancestor of the root), returning the slash-relative
// tail from root to abs. It resolves root to its real path, then walks up abs's
// ancestors for the SHALLOWEST one whose real path equals it — shallowest so the
// tail keeps the most components literal, so an in-root symlink that resolves back
// under the root is left in the tail (the fd walk refuses it) rather than silently
// collapsed. The tail is built by lexical string splitting of abs, never from a
// symlink-resolved path, so no in-root component is ever followed here. A root that
// cannot be resolved (does not exist) contains nothing by real path.
func relUnderRealAncestor(root, abs string) (rel string, ok bool) {
	// A root that is itself a link now (a directory replaced by one, or a
	// missing root created as one) is not the directory the policy named, so
	// it contains nothing by real path; its own open refuses the link.
	if fi, err := os.Lstat(root); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	cur := abs
	var tail []string
	found := false
	rel = ""
	for {
		if curReal, rerr := filepath.EvalSymlinks(cur); rerr == nil && (curReal == realRoot || sameExistingFile(curReal, realRoot)) {
			found = true
			if len(tail) == 0 {
				rel = "."
			} else {
				rel = strings.Join(tail, "/")
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
	return rel, found
}

// sameExistingFile reports whether a and b both exist and are the same file. It
// asks the filesystem rather than comparing spellings, so a path in another
// letter case on a case-insensitive volume names the same directory while a
// different entry never matches.
func sameExistingFile(a, b string) bool {
	fa, aerr := os.Stat(a)
	fb, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(fa, fb)
}

// splitLeaf splits a slash-relative path into its parent directory and leaf. The
// root itself (".") yields an empty leaf, which callers treat as "no leaf".
func splitLeaf(rel string) (dir, leaf string) {
	rel = path.Clean(rel)
	if rel == "." || rel == "" {
		return "", ""
	}
	d, l := path.Split(rel)
	return strings.TrimSuffix(d, "/"), l
}

// dirOrDot returns "." for an empty directory (the root itself), else dir.
func dirOrDot(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

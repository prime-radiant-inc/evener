package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

var resolveAbs = filepath.Abs

// Backend names the concrete enforcement mechanism the resolver chose for a
// session on this host. It is recorded on the ResolvedPolicy so M3/M6 know which
// backend to drive; M1 selects it but nothing enforces.
type Backend int

const (
	// BackendNone: off mode — no backend, no containment.
	BackendNone Backend = iota
	// BackendBwrap: Linux bubblewrap. Serves the full mode matrix and net=off.
	BackendBwrap
	// BackendSeatbelt: macOS sandbox-exec. Deny-capable — serves the full mode
	// matrix; cache is always session-private (no overlay on macOS).
	BackendSeatbelt
)

// String returns the backend's name.
func (b Backend) String() string {
	switch b {
	case BackendNone:
		return "none"
	case BackendBwrap:
		return "bwrap"
	case BackendSeatbelt:
		return "seatbelt"
	default:
		return fmt.Sprintf("Backend(%d)", int(b))
	}
}

// CacheStrategy is how cache roots (~/.cache, ~/.npm, ~/.cargo, Go's, …) are
// served so a sandboxed session can never poison a cache a later build consumes.
type CacheStrategy int

const (
	// CacheNone: no cache write strategy needed (off and read-only never write).
	CacheNone CacheStrategy = iota
	// CacheOverlay: read-real lower + private-upper overlay (warm reads, writes
	// discarded at session end). workspace-write on a host with overlay support.
	CacheOverlay
	// CacheSessionPrivate: redirect GOCACHE/npm_config_cache/CARGO_HOME to the
	// session's temp directory (cold, never persistent-writable). The security
	// floor when overlay is unavailable, and always for restricted and Seatbelt.
	CacheSessionPrivate
)

// String returns the cache strategy's name.
func (c CacheStrategy) String() string {
	switch c {
	case CacheNone:
		return "none"
	case CacheOverlay:
		return "overlay"
	case CacheSessionPrivate:
		return "session-private"
	default:
		return fmt.Sprintf("CacheStrategy(%d)", int(c))
	}
}

// ReadScope distinguishes the two read models a layer can have.
type ReadScope int

const (
	// ReadAnywhere: reads are allowed anywhere EXCEPT the masked paths.
	ReadAnywhere ReadScope = iota
	// ReadWorktreeOnly: reads are allowed only within the layer's ReadRoots.
	ReadWorktreeOnly
)

// String returns the read scope's name.
func (r ReadScope) String() string {
	switch r {
	case ReadAnywhere:
		return "anywhere"
	case ReadWorktreeOnly:
		return "roots-only"
	default:
		return fmt.Sprintf("ReadScope(%d)", int(r))
	}
}

// AccessScope is one enforcement layer's filesystem grants. The two layers of a
// ResolvedPolicy differ deliberately: in restricted mode the FILE-TOOL layer may
// only browse the worktree, while the SPAWNED-process layer additionally reads
// system roots a process needs to run (tools = what the model may browse; kernel
// = what a process needs to execute).
type AccessScope struct {
	// Read is the read model. ReadAnywhere = anywhere minus MaskedPaths;
	// ReadWorktreeOnly = only within ReadRoots.
	Read ReadScope
	// ReadRoots are the absolute roots readable when Read == ReadWorktreeOnly
	// (the worktree, plus system read roots for the restricted spawned layer).
	ReadRoots []string
	// WriteRoots are the absolute roots a write may land beneath. Empty means no
	// writes are granted (the session's scratch and temp, tracked separately, are
	// the only writable places).
	WriteRoots []string
}

// ResolvedPolicy is the fully-resolved, backend-independent enforcement contract
// for a session: the exact grants (per-layer read/write roots), denials
// (MaskedPaths, git ProtectedPaths), network decision, cache strategy, and the
// chosen Backend that every backend (bwrap, Seatbelt) must satisfy.
// It is produced by Resolve, immutable thereafter, and carried inert on the
// execution environment until a backend consumes it (M2/M3/M6). A nil
// *ResolvedPolicy (or Mode == ModeOff) is exactly today's behavior.
type ResolvedPolicy struct {
	Mode          Mode
	WriteBlocked  bool          // true = only the session's scratch and temp are writable
	Network       bool          // true = egress allowed (--sandbox-net on)
	Backend       Backend       // enforcing backend chosen for this host
	CacheStrategy CacheStrategy // how cache roots are served (never persistent-writable)

	// SessionDir is the resolved directory the session started in. It locates
	// the npm project config (the nearest package root) without weakening the
	// Git layout's safety checks.
	SessionDir string

	// CacheRoots are the absolute language cache directories (~/.cache with
	// $XDG_CACHE_HOME, ~/.npm with $npm_config_cache, ~/.cargo with $CARGO_HOME,
	// and Go's, see goCacheRoots) served under the cache strategy: overlaid read-real/
	// write-private when CacheStrategy is CacheOverlay, or redirected via env to
	// the session's temp directory when CacheSessionPrivate. Empty when no cache handling is
	// needed (off, read-only). Populated for the writable modes.
	CacheRoots []string

	// FileTool is the in-process file-tool layer's grants (M2 satisfies).
	FileTool AccessScope
	// Spawned is the kernel-wrapped process layer's grants (M3/M6 satisfy).
	Spawned AccessScope

	// MaskedPaths are absolute paths denied in BOTH layers (the secrets +
	// pseudo-fs denylist). Enforcement treats each as a subtree prefix (masking
	// /proc masks /proc/<pid>/environ; masking ~/.ssh masks its whole tree).
	MaskedPaths []string

	// UnmaskedRoots are read-only roots carved out of MaskedPaths: the installed
	// plugin files and user skills directory (HostFacts.EvenerContentRoots),
	// readable in both layers in every mode. A root is admitted only if it holds
	// no masked path and lies outside the pseudo-fs floor, so the carve-out
	// exposes that content and nothing the credential denylist protects.
	UnmaskedRoots []string

	// ManagedContentRoots are the installed-plugin content roots among
	// UnmaskedRoots. ManagedContentClean says the store completed a full audit
	// with no Git metadata there, so both backends grant these roots without
	// walking them for .git. User skills are never in this set.
	ManagedContentRoots []string
	ManagedContentClean bool
	// managedContentRootsResolved holds each managed root's resolved spelling,
	// so a symlinked config or store directory still matches the path a backend
	// actually binds.
	managedContentRootsResolved []string
	// managedContentRootsOnDisk holds the filesystem's own case/Unicode spelling
	// of each managed root, which APFS may return to a backend even when it
	// differs from the configured spelling.
	managedContentRootsOnDisk []string

	// carveOutAt records where each of the UnmaskedRoots that existed at
	// resolution resolved to (CarveOutResolvesTo holds it to that location).
	carveOutAt map[string]string

	// carveOutMissing records which UnmaskedRoots did not exist at resolution,
	// so only a root created later may have its pin re-derived to the
	// filesystem's own spelling. A root that existed keeps its exact pin.
	carveOutMissing map[string]bool

	// configMasks are the masked entries that stand for Evener's config mask,
	// the only ones a carve-out may sit under.
	configMasks []string

	// maskResolvedAt and maskExistedAt record where each of MaskedPaths
	// resolved (or would land) at resolution and whether it existed, so a
	// mask redirected or created since is noticed.
	maskResolvedAt map[string]string
	maskExistedAt  map[string]bool

	// Git is the resolved git-surface map: writable metadata, write-protected
	// config/hook surfaces, and outside-worktree read grants. Zero for off.
	Git GitLayout

	// ToolchainBinDir is the macOS developer-toolchain bin directory the env floor
	// puts on a spawned process's PATH, ahead of the system directories, so `git`
	// and friends resolve to the real binaries instead of the /usr/bin xcrun
	// shims. The shims memoize their lookup in a per-user temp file no sandbox
	// mode makes writable, so under a sandbox each shim invocation re-runs
	// `xcodebuild -find`: stderr noise and seconds of latency, on every call.
	//
	// It is NOT a grant and never widens one — the directory sits inside the
	// read-only toolchain grant restricted mode already makes, and this field is
	// populated only when the directory survives RootGuard, is not masked, and is
	// really readable under this policy's spawned grants. Empty for off, on
	// non-darwin hosts, and whenever any of those checks fails (in which case the
	// shim path still works, just loudly).
	ToolchainBinDir string

	// spawnedReadRootsAt records where each of Spawned.ReadRoots resolved when
	// the policy was built. A read root that resolves inside a writable root
	// is bound from that recorded path (protectedNames).
	spawnedReadRootsAt map[string]string

	// fileToolRootsAt records the canonical path of each file-tool root when
	// the policy was built (FileToolRootAt).
	fileToolRootsAt map[string]string

	// extraRootsAt records the canonical path each configured extra root had
	// when the policy was built, keyed by its configured spelling.
	extraRootsAt map[string]string

	// cacheRootsAt records where each of CacheRoots resolved when the policy
	// was built (or, missing then, where creating it lands). Its overlay's
	// lower is that recorded path (cacheRootAt).
	cacheRootsAt map[string]string

	// gitWritesAt records where each of Git.WritablePaths led when the policy
	// was built. Seatbelt grants that place (spawnedWritesAt).
	gitWritesAt map[string]string

	// registries are the worktree registries (<common>/worktrees) a bubblewrap
	// command sees read-only, but for the session's own entry: this policy's
	// repository's and those of the policies it derives from. ControlPolicy,
	// whose git commands edit the registry, drops its own.
	registries []string

	// rootCommonDir is the common git dir of the root session of this policy's
	// tree, when classification accepted it (acceptOutsideGitDir); "" for a
	// root outside any repository. Resolve sets it and every derived policy
	// inherits it (AcceptDerived).
	rootCommonDir string

	// rootFolder is the folder the root session of this policy's tree was
	// narrowed to (GitLayout.narrowedTo), or "". Inherited like rootCommonDir.
	rootFolder string

	// resolveInputs and resolveHost are the request this policy was resolved
	// FROM, retained so ReRoot / ControlPolicy can re-run the root + gitdir
	// resolution against a DIFFERENT worktree (a child delegate lane, a managed
	// worktree, the manage_worktree main-repo control env) using the same
	// mode/net/denylist-deltas/extra-roots and host facts — never by copying this
	// policy's worktree-anchored roots, which would confine the child to the
	// parent's lane (a containment hole). Set by Resolve on every success path; a
	// hand-built literal leaves them zero and is not re-rootable (ReRoot passes
	// such a policy through unchanged — the M1 inert-carrier semantics).
	resolveInputs SandboxPolicy
	resolveHost   HostFacts
}

// Enforced reports whether an OS sandbox is in force for this policy. False for
// off. It is the question the kernel-wrapper layer asks — whether to build bwrap
// arguments, print the startup enforcement line, or announce a box in the prompt
// — and is deliberately NOT the question the in-process file tools ask; see
// FileToolConfined.
func (rp ResolvedPolicy) Enforced() bool { return rp.Mode != ModeOff }

// Unconfirmed reports that this is a bwrap policy resolved while the host's
// user-namespace check had not answered (HostFacts.BwrapRecheck), and no spawn
// has seen it pass since. No command runs under it until Wrapper.Confirm
// passes.
func (rp ResolvedPolicy) Unconfirmed() bool {
	recheck := rp.resolveHost.BwrapRecheck
	return rp.Backend == BackendBwrap && recheck != nil && recheck.answered() != CheckPassed
}

// FileToolConfined reports whether the in-process file-tool layer must enforce
// this policy's grants. Every enforced mode confines the file tools, and so does
// a write-blocked OFF policy: that is the read-only delegate scope degraded on a
// host with no sandbox backend, where the file tools are the only enforcement
// available and carry the whole write boundary (the shell stays unconfined, which
// both the delegate and its parent are told). A plain off policy confines
// nothing, so the file tools keep today's byte-identical os path.
func (rp ResolvedPolicy) FileToolConfined() bool { return rp.Mode != ModeOff || rp.WriteBlocked }

// FileToolCanRead reports whether the in-process file-tool layer may read
// the absolute path under this policy — the question a caller naming a path
// to the model must settle first (the pasted-image attachment note promises
// read_file, and the promise must be true). It models the policy-level
// grants: masked paths deny in every mode, ReadAnywhere allows everything
// else, and ReadWorktreeOnly requires the path to fall under a read root.
// The live-filesystem checks securepath layers on top (symlink-component
// refusal, escape detection) are TOCTOU guards around these grants and stay
// there. An unconfined policy reads with plain os and allows any path; a
// relative path cannot be proved inside any root and reads false.
func (rp ResolvedPolicy) FileToolCanRead(path string) bool {
	if !rp.FileToolConfined() {
		return true
	}
	// Containment is lexical (identifier.PathUnder) and both sides must be absolute:
	// a relative path cannot be proved inside any root, and a relative
	// root grants nothing.
	if !filepath.IsAbs(path) {
		return false
	}
	if rp.Masks(path) {
		return false
	}
	if rp.FileTool.Read == ReadAnywhere {
		return true
	}
	for _, root := range rp.FileTool.ReadRoots {
		if filepath.IsAbs(root) && identifier.PathUnder(path, root) {
			return true
		}
	}
	return false
}

// Masks reports whether path is denied by the masked set: at or beneath a
// masked path and not inside one of the UnmaskedRoots carved out of it. Inside
// a carve-out, any .git stays masked: an installed copy cloned from git keeps
// its remote URL, which may carry a token, in .git/config, and skills and hooks
// never need it. Every layer asks this one question, so the file tools, the
// policy filters and the backends agree on what a mask hides.
func (rp ResolvedPolicy) Masks(path string) bool {
	return rp.masks(path, true)
}

// masks is Masks, with live false leaving out the live overlap check: a
// grant (filterMasked) is a lasting decision that must not take in a
// transient condition, which every access judges for itself.
func (rp ResolvedPolicy) masks(path string, live bool) bool {
	// The macOS data-volume firmlink spelling names the same file as the
	// plain one, which is how masks and carve-outs are listed.
	path = StripDataVolumeAlias(path)
	if !isUnderAnyRoot(path, rp.MaskedPaths) {
		return false
	}
	for _, root := range rp.UnmaskedRoots {
		if identifier.PathUnder(path, root) {
			return insideGitDir(path, root) || (live && rp.maskOverlapsCarveOut(root))
		}
	}
	// A root that did not exist at resolution was pinned with its literal
	// trailing spelling; a directory created later may be stored under another
	// letter case, which is the spelling a layer's canonical path carries. Only
	// the same existing directory qualifies, and only while neither spelling is
	// a symlink, so a different case-fold name stays masked.
	for _, root := range rp.UnmaskedRoots {
		if !rp.carveOutMissing[root] {
			continue
		}
		parent := filepath.Dir(root)
		if !identifier.PathUnder(path, parent) {
			continue
		}
		rel, err := filepath.Rel(parent, path)
		if err != nil {
			continue
		}
		first, _, _ := strings.Cut(rel, string(filepath.Separator))
		if !strings.EqualFold(first, filepath.Base(root)) {
			continue
		}
		actual := filepath.Join(parent, first)
		if isSymlink(root) || isSymlink(actual) || !sameFile(root, actual) {
			continue
		}
		return insideGitDir(path, actual) || (live && rp.maskOverlapsCarveOut(root))
	}
	return true
}

// insideGitDir reports whether path has a .git component below root. The name
// is compared case-insensitively: on a case-insensitive filesystem (macOS by
// default) .GIT names the same directory.
func insideGitDir(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(strings.Split(rel, string(filepath.Separator)), isGitName)
}

// isGitName reports whether a path component names git metadata (.git, in any
// letter case).
func isGitName(name string) bool { return strings.EqualFold(name, ".git") }

// MasksWrite reports whether a write to path is denied by the masked set. The
// carve-outs (UnmaskedRoots) are read-only, so unlike Masks it makes no
// exception for them.
func (rp ResolvedPolicy) MasksWrite(path string) bool {
	return isUnderAnyRoot(StripDataVolumeAlias(path), rp.MaskedPaths)
}

// FileToolEnforceable reports whether this OS has an in-process file-tool
// enforcement implementation. Its race-safe primitives (openat2 /
// RESOLVE_NO_SYMLINKS on Linux, the O_NOFOLLOW tail walk on darwin) exist only
// there; every other platform's stand-ins fail closed on EVERY operation, reads
// included. Linux callers must separately prove the live process may use openat2:
// an older kernel or seccomp policy can reject the syscall even though the OS has
// the implementation. The delegate fallback combines this platform check with
// execenv's runtime probe before deriving a wrapperless policy.
func FileToolEnforceable(host HostFacts) bool {
	return host.OS == "linux" || host.OS == "darwin"
}

// RefusalKind says whether retrying a refused request can help.
type RefusalKind uint8

const (
	// RefusalDefinitive means the host answered that it cannot enforce the
	// request; a retry fails the same way until the host changes.
	RefusalDefinitive RefusalKind = iota
	// RefusalUnconfirmed means the host check that decides enforcement has not
	// answered yet; the same command may run on retry.
	RefusalUnconfirmed
	// RefusalMountMismatch means a sandbox's mounts did not match what evener
	// opened for the command, which did not run; a retry gets a new sandbox
	// and a new check.
	RefusalMountMismatch
)

// RefusalError is the typed fail-closed refusal returned when the host cannot
// enforce the requested (mode, network) — the floor's "full contract or refuse"
// rule. It is distinct from an ordinary error so the flag/session layer can
// present it as a start-time refusal.
type RefusalError struct {
	Mode Mode
	Net  bool
	Kind RefusalKind
	// Reason is the human-legible explanation surfaced to the user.
	Reason string
	// RequiredBackend names the backend that WOULD satisfy the request
	// ("bwrap", "sandbox-exec"), or "" when no backend on this OS could.
	RequiredBackend string
}

// Error implements error.
func (e *RefusalError) Error() string {
	return fmt.Sprintf("cannot enforce --sandbox %s (network=%v): %s", e.Mode, e.Net, e.Reason)
}

// defaultSystemReadRoots are the read-only system roots a RESTRICTED session's
// spawned processes need to execute (a process needs its interpreter, libraries,
// and config to run). File tools do not get these. Excludes /proc (masked).
var defaultSystemReadRoots = []string{
	"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc", "/opt", "/nix/store",
}

// sharedTempRoots are the multi-tenant scratch roots (in both macOS spellings) a
// host-derived grant root must never sit at or above: they hold every other
// session's scratch. They anchor the RootGuard alongside the home directory and
// the session's own worktree.
var sharedTempRoots = []string{"/tmp", "/private/tmp", "/var/folders", "/private/var/folders"}

// insideAnotherWorktree reports whether the Go toolchain at dir sits inside a
// worktree of the session's repository other than the worktree being resolved.
// Such a toolchain lies in a tree the session working there can write. Each
// directory on the path up from the toolchain answers from its own git entry:
// one sharing the session's common git directory below another worktree's root
// means yes. A repository of the toolchain's own does not end the search, since
// one can sit inside a worktree. Only .git entries are read, never a config
// file, and an entry that cannot be read counts as another worktree, so the
// toolchain is not granted.
func insideAnotherWorktree(dir string, layout GitLayout, worktree string, ceilings []string) bool {
	if layout.Kind == NonGit || layout.CommonDir == "" {
		return false
	}
	for at := dir; ; {
		around, err := classifyWorkspaceLayout(at, ceilings)
		if err != nil {
			return true
		}
		if around.Kind != NonGit && sameFile(around.CommonDir, layout.CommonDir) && !sameFile(around.WorktreeRoot, worktree) {
			return true
		}
		next := filepath.Dir(at)
		if around.Kind != NonGit && underByIdentity(at, around.WorktreeRoot) {
			next = filepath.Dir(around.WorktreeRoot) // step over the repository around the toolchain
		}
		if next == at {
			return false
		}
		at = next
	}
}

// guardedHostRoots filters host-derived grant candidates (the developer-toolchain
// directories, the Go toolchain root, the global git config files) through
// RootGuard, refusing any that
// sits at or above the home directory, the worktree, or a temp root. The
// candidates come from a host probe that honours configuration (`xcode-select -p`
// follows $DEVELOPER_DIR, the global config location follows $XDG_CONFIG_HOME),
// so they are treated as untrusted input like every other configured root.
func guardedHostRoots(candidates []string, home, worktree string) []string {
	if len(candidates) == 0 {
		return nil
	}
	guard := NewRootGuard(slices.Concat([]string{home, worktree}, sharedTempRoots)...)
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if root := guard.Permit(c); root != "" {
			out = append(out, root)
		}
	}
	return out
}

// Resolve turns a policy request plus host facts and the session's cwd into a
// ResolvedPolicy, or a typed *RefusalError when the host cannot enforce the
// request (the fail-closed floor). It is a pure function of its inputs (reads no
// process environment): the credential denylist anchors on host.Home, the git
// layout is resolved structurally from cwd's on-disk .git entries, and the
// project .npmrc is read from the worktree it names.
//
// PLAIN off short-circuits before any host check, so it resolves on every host
// (including Windows) — it is today's behavior with no containment. A WRITE-BLOCKED
// off policy is not that: it is the read-only delegate scope degraded on a host
// with no backend, and it confines the file tools, so it takes the ordinary path
// through the denylist, the git surface and the scope builder (skipping only the
// backend choice, which is what it has none of).
func Resolve(policy SandboxPolicy, host HostFacts, cwd string) (ResolvedPolicy, error) {
	if policy.Mode == ModeOff && !policy.WriteBlocked {
		return ResolvedPolicy{Mode: ModeOff, Network: true, Backend: BackendNone, resolveInputs: policy, resolveHost: host}, nil
	}

	// The write-blocked box has no kernel wrapper behind it, so the in-process file
	// tools ARE its enforcement. Where their race-safe primitives do not exist, every
	// file operation fails closed instead — a delegate with broken file tools rather
	// than a confined one — so refuse here, at the resolver, rather than leave it to
	// whichever caller derived the request.
	if policy.Mode == ModeOff && !FileToolEnforceable(host) {
		return ResolvedPolicy{}, &RefusalError{
			Mode: policy.Mode, Net: true,
			Reason: fmt.Sprintf("a write-blocked sandbox is enforced by the in-process file tools, which have no race-safe primitives on %s; only an unconfined --sandbox off is available there", host.OS),
		}
	}

	// Network defaults ON when sandboxed: a nil policy.Network is the unset default,
	// a non-nil value an explicit choice. Collapse to a concrete bool exactly once
	// here so the zero value can never silently disable egress.
	netOn := policy.Network == nil || *policy.Network
	if policy.Mode == ModeOff {
		// off applies no network confinement whatever the request said — there is no
		// wrapper to unshare a namespace — so reporting anything but "on" would
		// overstate, exactly as the plain-off short-circuit above hard-codes it.
		netOn = true
	}

	// A sandboxed session needs an absolute home to anchor the credential denylist.
	// Without one (e.g. the home-directory env var is unset in a bare service),
	// joining home-relative secrets yields RELATIVE paths the enforcement layers
	// never match — a silent unmask of ~/.ssh, ~/.aws, etc. Fail closed rather than
	// resolve a leaky policy.
	if !filepath.IsAbs(host.Home) {
		return ResolvedPolicy{}, &RefusalError{
			Mode:   policy.Mode,
			Net:    netOn,
			Reason: "cannot anchor the credential denylist: the session's home directory is not an absolute path; sandboxing without a resolvable home would silently unmask credential directories",
		}
	}

	// A relative cwd would flow through into relative grant roots, but
	// ResolvedPolicy documents absolute roots and the enforcement layers compare
	// absolute paths — a relative root would silently never match. Absolutize
	// fail-closed (filepath.Abs only errors if the process working directory is
	// unresolvable).
	absCwd, err := resolveAbs(cwd)
	if err != nil {
		return ResolvedPolicy{}, &RefusalError{
			Mode:   policy.Mode,
			Net:    netOn,
			Reason: fmt.Sprintf("could not resolve an absolute path for the session working directory %q: %v", cwd, err),
		}
	}
	cwd = absCwd

	// Extra roots are folded verbatim into the resolved grants, so a relative
	// entry would emit a relative grant root (same non-matching hazard as a
	// relative cwd). Refuse rather than resolve a leaky policy.
	for _, r := range slices.Concat(policy.ExtraReadRoots, policy.ExtraWritableRoots, policy.InfraReadRoots) {
		if strings.TrimSpace(r) == "" {
			continue
		}
		if !filepath.IsAbs(r) {
			return ResolvedPolicy{}, &RefusalError{
				Mode:   policy.Mode,
				Net:    netOn,
				Reason: fmt.Sprintf("extra sandbox root %q must be an absolute path", r),
			}
		}
	}

	// The judgments of this resolution share one reader, so a path's existing
	// prefix is resolved once however many masks, roots and records name it.
	// The reader ends with this call: the checks at access and spawn time read
	// the filesystem live.
	reads := &pathReads{}
	// Extra roots are canonicalized once, here: include-link protection uses
	// them, the backends bind them, and the file tools open them by this path
	// without following links.
	extraRootsAt := make(map[string]string)
	chosen := policy
	chosen.ExtraWritableRoots = canonicalRoots(policy.ExtraWritableRoots, extraRootsAt, reads)
	chosen.ExtraReadRoots = canonicalRoots(policy.ExtraReadRoots, extraRootsAt, reads)
	var extraWritable []string
	if (policy.Mode == ModeWorkspaceWrite || policy.Mode == ModeRestricted) && !policy.WriteBlocked {
		extraWritable = chosen.ExtraWritableRoots
	}
	layout, err := classifyWorkspace(cwd, host.GitCeilingDirs, extraWritable)
	if err != nil {
		return ResolvedPolicy{}, &RefusalError{
			Mode:   policy.Mode,
			Net:    netOn,
			Reason: fmt.Sprintf("could not resolve the git layout of %s: %v", cwd, err),
		}
	}

	// Read-only grants no write to the workspace, so it needs no narrowing.
	if policy.Mode == ModeWorkspaceWrite || policy.Mode == ModeRestricted {
		if root, _ := rootHoldingState(host, []string{layout.WorktreeRoot}); root != "" {
			layout = layout.narrowedTo(resolvedPlace(cwd), policy.Mode)
		}
	}

	// A write-blocked off policy chooses no backend — it exists precisely because
	// none is available, and asking would reproduce the refusal it replaces.
	backend := BackendNone
	if policy.Mode != ModeOff {
		chosen, refusal := chooseBackend(policy, host, netOn)
		if refusal != nil {
			return ResolvedPolicy{}, refusal
		}
		backend = chosen
	}

	masked, configMasks := withEvenerConfigMask(policy.EffectiveDenylist(host.Home), host, policy, reads)
	masked, configMasks = withResolvedMasks(masked), withResolvedMasks(configMasks)
	masked = withResolvedMasks(withEvenerSecretMasks(masked, host, layout.WorktreeRoot, backend == BackendBwrap))
	worktree := layout.WorktreeRoot

	rp := ResolvedPolicy{
		Mode:                policy.Mode,
		WriteBlocked:        policy.WriteBlocked,
		Network:             netOn,
		Backend:             backend,
		CacheStrategy:       cacheStrategyFor(policy.Mode, backend, host),
		CacheRoots:          cacheRootsForSession(policy.Mode, host, layout.WorktreeRoot, cwd, reads),
		SessionDir:          identifier.ResolveClean(cwd),
		MaskedPaths:         masked,
		Git:                 layout,
		ManagedContentRoots: host.EvenerManagedContentRoots,
		ManagedContentClean: host.EvenerManagedContentClean,
		resolveInputs:       policy,
		resolveHost:         host,
	}
	if backend == BackendSeatbelt {
		rp.Git.ProtectedPaths = slices.DeleteFunc(slices.Clone(layout.ProtectedPaths), func(p string) bool { return slices.Contains(layout.otherConfigs, p) })
	}
	rp.extraRootsAt = extraRootsAt
	rp.FileTool, rp.Spawned = scopesFor(chosen, host, layout, worktree)
	rp.configMasks = configMasks
	// The masks' state is recorded before admission judges them, so a mask
	// that changes in between differs from this record and is judged again
	// at access (maskOverlapsCarveOut), rather than becoming the baseline.
	rp.maskResolvedAt = make(map[string]string, len(masked))
	rp.maskExistedAt = make(map[string]bool, len(masked))
	for _, m := range masked {
		rp.maskResolvedAt[m] = reads.existingPrefix(m)
		_, err := os.Lstat(m)
		rp.maskExistedAt[m] = err == nil
	}
	rp.UnmaskedRoots, rp.carveOutAt, rp.carveOutMissing = unmaskedContentRoots(host.EvenerContentRoots, masked, configMasks,
		slices.Concat(rp.FileTool.WriteRoots, rp.Spawned.WriteRoots), host.Home, worktree, host.OS == "darwin", reads)
	rp.managedContentRootsResolved = resolveRootSpellings(rp.ManagedContentRoots, reads)
	rp.managedContentRootsOnDisk = onDiskRootSpellings(rp.ManagedContentRoots, reads)

	// Fail-closed invariant: never grant a root that is at or under a masked path.
	// Read roots are filtered against the whole mask, carve-outs included: a
	// read grant inside a carve-out would become a file-tool anchor of its own
	// that the carve-out's open-time checks never see, and the carve-out root
	// itself covers it. Spawned processes keep the whole mask too: the
	// backends grant a read root at its canonical path at every spawn and do
	// not re-check a carve-out, so a carve-out swapped for a symlink would
	// widen their grant. Only the file tools, which re-validate where they
	// open a carve-out root, get the carve-out.
	wholeMask := rp
	wholeMask.UnmaskedRoots = nil
	rp.FileTool.ReadRoots = filterMasked(rp.FileTool.ReadRoots, wholeMask)
	rp.FileTool.WriteRoots = filterMasked(rp.FileTool.WriteRoots, rp)
	rp.Spawned.ReadRoots = filterMasked(rp.Spawned.ReadRoots, wholeMask)
	rp.Spawned.WriteRoots = filterMasked(rp.Spawned.WriteRoots, rp)
	// Caches are overlaid, and a missing root is created on the host, so a
	// cache root must never be a masked path either (#4542 review).
	rp.CacheRoots = filterMasked(rp.CacheRoots, wholeMask)
	rp.CacheRoots = dropCacheRootsSharingWriteRoots(rp.CacheRoots, bwrapWriteRoots(rp))
	rp.cacheRootsAt = make(map[string]string, len(rp.CacheRoots))
	for _, c := range rp.CacheRoots {
		// Where a link leads even when nothing is there yet: a drive that is
		// not mounted.
		rp.cacheRootsAt[c] = physicalLanding(c)
	}

	rp.gitWritesAt = make(map[string]string, len(layout.WritablePaths))
	for _, p := range layout.WritablePaths {
		rp.gitWritesAt[p] = physicalLanding(p)
	}

	// File-tool read roots: restricted needs the grant, and the read-anywhere
	// modes' file tools use it as an open anchor.
	rp.FileTool.ReadRoots = dedupeRoots(slices.Concat(rp.FileTool.ReadRoots, rp.UnmaskedRoots))

	if layout.Kind != NonGit && !layout.OutsideRefused {
		rp.rootCommonDir = layout.CommonDir
	}
	if layout.narrowedFrom != "" {
		rp.rootFolder = layout.WorktreeRoot
	}
	if rp.Backend == BackendBwrap && layout.CommonDir != "" {
		rp.registries = []string{worktreeRegistry(layout.CommonDir)}
	}
	rp.spawnedReadRootsAt = recordRoots(nil, reads, rp.Spawned.ReadRoots...)
	writeRoots := slices.Concat(rp.FileTool.WriteRoots, bwrapWriteRoots(rp))
	rp.Git.ProtectedPaths = appendTempTreeProtections(rp.Git.ProtectedPaths, host.TempBases, writeRoots)
	if err := refuseWritableState(rp, host); err != nil {
		return ResolvedPolicy{}, err
	}

	rp.ToolchainBinDir = toolchainBinDir(host, rp, worktree)
	rp.fileToolRootsAt = recordRoots(nil, reads, slices.Concat(rp.FileTool.ReadRoots, rp.FileTool.WriteRoots)...)
	return rp, nil
}

// recordRoots returns a copy of at with the canonical path of each of roots
// added: the root resolved through its links, or for a root that does not exist
// yet, its longest existing prefix resolved and the rest as spelled. reads
// holds what the judgments of one resolution have read.
func recordRoots(at map[string]string, reads *pathReads, roots ...string) map[string]string {
	out := maps.Clone(at)
	if out == nil {
		out = make(map[string]string, len(roots))
	}
	for _, r := range roots {
		out[r] = reads.existingPrefix(r)
	}
	return out
}

// FileToolRootAt returns the canonical path file-tool root r had when the
// policy was built, and false for a policy not built by Resolve. The file
// tools open that recorded path with no symlink anywhere in it, so a root
// later replaced by a link, or a missing root later created as one, is
// refused.
func (rp ResolvedPolicy) FileToolRootAt(r string) (string, bool) {
	canon, ok := rp.fileToolRootsAt[r]
	return canon, ok
}

// refuseWritableState refuses a policy with a writable root that contains the
// session's state dir or one of evener's state roots (its own and the hub's):
// they hold evener's own state.
func refuseWritableState(rp ResolvedPolicy, host HostFacts) error {
	if root, state := rootHoldingState(host, rp.writableRoots()); root != "" {
		return rp.refuse(RefusalDefinitive,
			fmt.Sprintf("writable root %s contains evener's state at %s; choose a narrower workspace or turn the sandbox off", root, state))
	}
	return nil
}

// rootHoldingState returns the first of roots that contains evener's state, and
// that state's path, or "" for both.
func rootHoldingState(host HostFacts, roots []string) (root, state string) {
	for _, state := range append([]string{host.SessionStateDir}, host.EvenerStateRoots...) {
		if state == "" {
			continue
		}
		if abs, err := filepath.Abs(state); err == nil {
			state = abs
		}
		if root := rootAround(roots, state, false); root != "" {
			return root, state
		}
	}
	return "", ""
}

// writableRoots returns the roots this policy lets the file tools or commands
// write.
func (rp ResolvedPolicy) writableRoots() []string {
	return slices.Concat(rp.FileTool.WriteRoots, bwrapWriteRoots(rp))
}

// rootAround returns the first of roots that holds path, or "". A root holds path when any place a write to
// path touches is in it (physicalPlaces): where path would land, existing yet
// or not, or a link on the way there. With strictly, a root does not hold path
// by being it.
func rootAround(roots []string, path string, strictly bool) string {
	places := physicalPlaces(path)
	if strictly {
		for i, p := range places {
			places[i] = filepath.Dir(p)
		}
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		at := physicalLanding(root)
		if slices.ContainsFunc(places, func(p string) bool { return underByIdentity(p, at) }) {
			return root
		}
	}
	return ""
}

// spawnedReadRootAt returns where read root r resolved when the policy was
// built, or r itself for a root the policy did not record.
func (rp ResolvedPolicy) spawnedReadRootAt(r string) string {
	if at, ok := rp.spawnedReadRootsAt[r]; ok {
		return at
	}
	return r
}

// cacheRootAt returns where cache root c resolved when the policy was built,
// or c itself for a root the policy did not record.
func (rp ResolvedPolicy) cacheRootAt(c string) string {
	if at, ok := rp.cacheRootsAt[c]; ok {
		return at
	}
	return c
}

// spawnedWritesAt returns the canonical paths of the roots a command may write.
func (rp ResolvedPolicy) spawnedWritesAt() []string {
	out := slices.Clone(rp.Spawned.WriteRoots)
	for i, r := range out {
		if at, ok := rp.gitWritesAt[r]; ok {
			out[i] = at
		}
	}
	return out
}

// linkedGitWriteTargets returns the recorded targets of git metadata entries
// in Spawned.WriteRoots that resolved through a symlink to a different path.
func (rp ResolvedPolicy) linkedGitWriteTargets() []string {
	var out []string
	for _, r := range rp.Spawned.WriteRoots {
		if at, ok := rp.gitWritesAt[r]; ok && at != r {
			out = append(out, at)
		}
	}
	return dedupeRoots(out)
}

// guardedLinkedGitReadTargets returns linked git metadata targets that pass
// the shared-tree guard, so a repository-controlled symlink cannot expand
// Seatbelt's restricted read scope to /, $HOME, the worktree, or a temp root.
func (rp ResolvedPolicy) guardedLinkedGitReadTargets() []string {
	return guardedHostRoots(rp.linkedGitWriteTargets(), rp.resolveHost.Home, rp.Git.WorktreeRoot)
}

// protectedNames returns every path that must not change under a writable root
// while a command runs: each mask, each protected git surface (the temp trees
// included), and the recorded location of each relinked read root of a
// worktree-only spawned scope, which the backend binds by that location.
func (rp ResolvedPolicy) protectedNames() []string {
	names := slices.Concat(rp.MaskedPaths, rp.Git.ProtectedPaths)
	if rp.Spawned.Read != ReadAnywhere {
		for _, r := range rp.relinkedReadRoots() {
			names = append(names, rp.spawnedReadRootAt(r))
		}
	}
	return names
}

// readOnlyRegistries returns the worktree registries a bubblewrap command sees
// read-only, outermost first: those of rp.registries that lie under a writable
// root and are not a root the user chose.
func (rp ResolvedPolicy) readOnlyRegistries() []string {
	writeRoots := bwrapWriteRoots(rp)
	var out []string
	for _, r := range rp.registries {
		if holdingRoot(r, writeRoots) != "" && !slices.Contains(writeRoots, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

// writableInRegistry returns the directories in a read-only registry that stay
// writable: the session's own git dir and any root the user chose there.
func (rp ResolvedPolicy) writableInRegistry(registry string) []string {
	dirs := chosenWriteRoots(rp)
	if !rp.Git.OutsideRefused {
		dirs = append(dirs, rp.Git.GitDir)
	}
	return dedupeRoots(slices.DeleteFunc(dirs, func(d string) bool { return holdingRoot(d, []string{registry}) == "" }))
}

// RegistriesRefusing returns the read-only registries in which a file tool may
// not write at path, so that it writes where a command could. A registry allows
// what is below a directory that stays writable in it. It also allows path on
// the way to such a directory, unless the operation takes the whole tree there.
func (rp ResolvedPolicy) RegistriesRefusing(path string, tree bool) []string {
	return slices.DeleteFunc(rp.readOnlyRegistries(), func(registry string) bool {
		return slices.ContainsFunc(rp.writableInRegistry(registry), func(dir string) bool {
			if tree {
				return path != dir && identifier.PathUnder(path, dir)
			}
			return identifier.PathUnder(path, dir) || identifier.PathUnder(dir, path)
		})
	})
}

// outsideReadOnlyRegistries returns names without those a read-only registry
// already holds in place, so a command costs the same however many worktrees
// the registry lists.
func (rp ResolvedPolicy) outsideReadOnlyRegistries(names []string) []string {
	for _, registry := range rp.readOnlyRegistries() {
		writable := rp.writableInRegistry(registry)
		names = slices.DeleteFunc(names, func(n string) bool {
			return identifier.PathUnder(n, registry) && !isUnderAnyRoot(n, writable)
		})
	}
	return names
}

// GitSurfacesHolding returns the protected git surfaces that count for a file
// tool writing at path. A link to a folder is protected itself, but not what is
// beneath it.
func (rp ResolvedPolicy) GitSurfacesHolding(path string) []string {
	surfaces := slices.Concat(rp.Git.ProtectedPaths, rp.Git.otherConfigs)
	for _, link := range rp.Git.links {
		beneath := len(path) > len(link.entry) && strings.EqualFold(path[:len(link.entry)+1], link.entry+"/")
		if beneath && !link.gitDir && isRealDir(link.place) {
			surfaces = slices.DeleteFunc(surfaces, func(p string) bool { return p == link.entry })
		}
	}
	return surfaces
}

// spawnNames returns the protected names to walk before each command. The list
// has the same length however many linked worktrees there are. On bubblewrap a
// read-only registry stands for the names in it. On Seatbelt a worktrees
// directory stands for the config files of every linked worktree in it: the
// profile denies those files by one rule for the whole directory. A link that is
// a config file in the session's own entry is named beside the directory.
func (rp ResolvedPolicy) spawnNames() []string {
	if rp.Backend != BackendSeatbelt {
		return append(rp.outsideReadOnlyRegistries(rp.protectedNames()), rp.readOnlyRegistries()...)
	}
	roots, others := worktreeConfigRoots(rp.protectedNames())
	for _, link := range rp.Git.links {
		if _, ofWorktree := worktreeConfigSurface(link.entry); ofWorktree && filepath.Dir(link.entry) == rp.Git.GitDir {
			others = append(others, link.entry)
		}
	}
	return append(others, roots...)
}

// relinkedReadRoots returns the spawned read roots whose recorded location
// differs from their spelling (a dotfiles link into the workspace). A read
// root that lies inside a writable root by its own path is granted writable
// there, so it is neither protected nor bound read-only.
func (rp ResolvedPolicy) relinkedReadRoots() []string {
	var out []string
	for _, r := range rp.Spawned.ReadRoots {
		if rp.spawnedReadRootAt(r) != r {
			out = append(out, r)
		}
	}
	return out
}

// canonicalRoots resolves each root through the symlinks of its longest
// existing prefix, recording each configured spelling's canonical path in at.
// reads holds what the judgments of one resolution have read.
func canonicalRoots(roots []string, at map[string]string, reads *pathReads) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if strings.TrimSpace(r) != "" {
			canon := reads.existingPrefix(filepath.Clean(r))
			at[filepath.Clean(r)] = canon
			r = canon
		}
		out = append(out, r)
	}
	return out
}

// appendTempTreeProtections adds Evener's per-user directory of each temp base
// that lies inside a writable root. It holds every session's scratch and temp,
// so it stays write-protected like a git config surface.
func appendTempTreeProtections(protected, bases, writeRoots []string) []string {
	for _, base := range bases {
		if dir := UserTempDir(base); isUnderAnyRoot(dir, writeRoots) {
			protected = appendUnique(protected, dir)
		}
	}
	return protected
}

// ManagedWalkExempt reports whether path is exactly one of the managed content
// roots, in its lexical, resolved, or recorded on-disk spelling, whose
// completed audit allows the per-spawn .git walk to be skipped. Identity is
// compared rather than a prefix so a user-skills root whose target happens to
// sit inside a managed subtree keeps its own walk.
func (rp ResolvedPolicy) ManagedWalkExempt(path string) bool {
	if !rp.ManagedContentClean {
		return false
	}
	path = StripDataVolumeAlias(filepath.Clean(path))
	for _, roots := range [][]string{rp.ManagedContentRoots, rp.managedContentRootsResolved, rp.managedContentRootsOnDisk} {
		for _, root := range roots {
			if root != "" && StripDataVolumeAlias(filepath.Clean(root)) == path {
				return true
			}
		}
	}
	return false
}

// onDiskRootSpellings returns each managed root's filesystem spelling through
// its existing ancestors, which is the spelling unmaskedContentRoots also
// admits for a carve-out on APFS. reads holds what the judgments of one
// resolution have read.
func onDiskRootSpellings(roots []string, reads *pathReads) []string {
	return rootSpellings(roots, func(root string) string {
		return onDiskSpelling(reads.existingPrefix(root))
	})
}

func rootSpellings(roots []string, transform func(string) string) []string {
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		if spelled := transform(root); spelled != "" {
			out = append(out, spelled)
		}
	}
	return out
}

// resolveRootSpellings returns each root's resolved spelling through whatever
// ancestors exist, so a root created after resolution is still matched by the
// path a backend will bind. It is what lets a symlinked config/store directory
// use the walk exemption. reads holds what the judgments of one resolution
// have read.
func resolveRootSpellings(roots []string, reads *pathReads) []string {
	return rootSpellings(roots, func(root string) string {
		if resolved := reads.existingPrefix(root); resolved != root {
			return resolved
		}
		return ""
	})
}

// toolchainBinDir decides whether the probed developer-toolchain bin directory
// may go on a spawned process's PATH. It grants nothing: the directory is
// already inside restricted mode's read-only toolchain grant, and the looser
// modes read everywhere but the denylist. The checks exist so PATH never names a
// directory the process cannot actually read — an unreadable PATH entry would
// turn a noisy `git` into a missing one, which is strictly worse.
//
//   - RootGuard, because the value derives from `xcode-select -p`, which honours
//     $DEVELOPER_DIR: it is untrusted input exactly like the read grant.
//   - Not at or beneath a masked path, which is unreadable in every mode.
//   - Under a granted spawned read root whenever the spawned layer is
//     root-limited; the read-anywhere modes need no such check.
func toolchainBinDir(host HostFacts, rp ResolvedPolicy, worktree string) string {
	bin := host.DeveloperToolBinDir
	if bin == "" {
		return ""
	}
	if len(guardedHostRoots([]string{bin}, host.Home, worktree)) == 0 {
		return ""
	}
	if len(filterMasked([]string{bin}, rp)) == 0 {
		return ""
	}
	if rp.Spawned.Read == ReadWorktreeOnly && !isUnderAnyRoot(bin, rp.Spawned.ReadRoots) {
		return ""
	}
	return bin
}

// ResolveNamed resolves a session policy from a mode NAME (the persisted/flag form)
// plus the network decision, host facts, and cwd. It is the single glue the live
// flag path (cmd/evener) and the resume path (agent.RestoreSessionFromMetaWithConfig)
// share so both build a policy identically. An empty or off name returns
// (nil, nil) — byte-identical to today, no containment; an unknown name is a typed
// parse error; otherwise it returns the Resolve result (a *RefusalError when the
// host cannot enforce the mode, surfaced as a start-time refusal by the caller).
//
// The caller supplies already-probed host facts so an OFF session can skip the
// probe entirely (see ModeIsOff); ResolveNamed never probes. infraReadRoots are
// the session's hook and MCP-server paths (SandboxPolicy.InfraReadRoots) — session
// infrastructure that must run in every mode, resolved by the caller from the
// session's actual hook/MCP config.
func ResolveNamed(modeName string, net *bool, host HostFacts, cwd string, infraReadRoots []string) (*ResolvedPolicy, error) {
	if ModeIsOff(modeName) {
		return nil, nil
	}
	mode, err := ParseMode(modeName)
	if err != nil {
		return nil, err
	}
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: net, InfraReadRoots: infraReadRoots}, host, cwd)
	if err != nil {
		return nil, err
	}
	return &rp, nil
}

// chooseBackend applies the fail-closed floor: it returns the backend that will
// enforce this (mode, net) on this host, or a *RefusalError naming the backend
// that would.
func chooseBackend(policy SandboxPolicy, host HostFacts, net bool) (Backend, *RefusalError) {
	switch host.OS {
	case "linux":
		// bwrap is the only Linux backend: it serves the full mode matrix and
		// net on/off. A Linux host that answered that bwrap cannot namespace has
		// no way to enforce any sandboxed mode, so it refuses; only --sandbox off
		// works there. A host whose check has not answered resolves to bwrap
		// unconfirmed, and its spawns wait on the recheck (Wrapper.Confirm).
		if host.BwrapAvailable() {
			return BackendBwrap, nil
		}
		return 0, noBwrapRefusal(policy.Mode, net)
	case "darwin":
		if host.SeatbeltAvailable() {
			return BackendSeatbelt, nil // deny-capable: full matrix + net on/off
		}
		return 0, &RefusalError{
			Mode: policy.Mode, Net: net, RequiredBackend: "sandbox-exec",
			Reason: "macOS sandboxing requires /usr/bin/sandbox-exec, which was not found",
		}
	default:
		return 0, &RefusalError{
			Mode: policy.Mode, Net: net, RequiredBackend: "",
			Reason: fmt.Sprintf("sandboxing is not supported on %s; only --sandbox off is available", host.OS),
		}
	}
}

// refuse returns a refusal of something asked of this policy.
func (rp ResolvedPolicy) refuse(kind RefusalKind, reason string) *RefusalError {
	return &RefusalError{Mode: rp.Mode, Net: rp.Network, Kind: kind, Reason: reason}
}

// noBwrapRefusal is the definitive refusal of a Linux host whose bwrap cannot
// create the namespaces confinement needs.
func noBwrapRefusal(mode Mode, net bool) *RefusalError {
	return &RefusalError{
		Mode: mode, Net: net, RequiredBackend: "",
		Reason: "no sandbox backend is available (bubblewrap is required on Linux but is not usable on this host); only --sandbox off is supported",
	}
}

// npmConfigCacheEnv is npm's cache-location variable. It is spelled lowercase by
// npm itself and is not an evener environment variable, so it lives here rather
// than in envvars.
const npmConfigCacheEnv = "npm_config_cache"

// npm's config-file location variables, like npmConfigCacheEnv not evener's own.
// npm reads its environment configuration case-insensitively, so the probe
// matches these with envValueFold.
const (
	npmConfigUserConfigEnv   = "npm_config_userconfig"
	npmConfigGlobalConfigEnv = "npm_config_globalconfig"
	npmConfigPrefixEnv       = "npm_config_prefix"
)

// defaultCacheRoots are the language cache directories served under the cache
// strategy, expressed relative to $HOME. $XDG_CACHE_HOME joins ~/.cache when
// set, npm's and cargo's join ~/.npm and ~/.cargo when $npm_config_cache and
// $CARGO_HOME set them, and Go's roots follow the host's go settings
// (goCacheRoots). A host that moves a cache this way would otherwise leave the
// real cache outside every overlay root, read-only to a cold build (#4225).
var defaultCacheRoots = []string{".npm", ".cargo"}

// cacheRootsForSession returns the absolute cache roots for a mode: the writable
// modes serve caches (overlaid or redirected), off/read-only need none. Every root
// passes the shared-tree guard, and none lies inside the worktree: an overlay
// over the worktree, a directory holding it, the home directory or a temp root
// would hide the real files behind an upper layer discarded at session end, so
// edits there would silently vanish.
//
// sessionDir is the session's own directory, which locates an independent nested
// package's npm config. Callers that only know the worktree pass it here too.
// reads holds what the judgments of one resolution have read.
func cacheRootsForSession(mode Mode, host HostFacts, worktree, sessionDir string, reads *pathReads) []string {
	switch mode {
	case ModeWorkspaceWrite, ModeRestricted:
		// ~/.cache stays served alongside $XDG_CACHE_HOME, for tools that
		// write it whatever XDG says.
		out := []string{filepath.Join(host.Home, ".cache")}
		out = append(out, absRoots(host.XDGCacheHome)...)
		// Likewise the $HOME npm/cargo defaults above stay served alongside a
		// configured value.
		for _, rel := range defaultCacheRoots {
			out = append(out, filepath.Join(host.Home, rel))
		}
		roots := guardedHostRoots(slices.Concat(out, npmCargoCacheRoots(host, worktree, sessionDir), goCacheRoots(host)), host.Home, worktree)
		// A root that is not a directory yet (a file, a dangling link to an
		// unmounted drive) stays: each spawn decides whether it is overlaid
		// (liveCacheRoots), so one that becomes available is served.
		roots = slices.DeleteFunc(roots, func(r string) bool {
			rr := reads.existingPrefix(r)
			// bwrap mounts a private /tmp and /dev before the overlays, so a
			// root whose resolution follows a link in or into those would be
			// overlaid where the sandbox cannot see that link, not at the
			// storage it names. Spellings are compared exactly; a worktree
			// matched only by letter case on a case-insensitive Linux volume
			// is not recognized by this cache-overlay check.
			return identifier.PathUnder(r, worktree) || identifier.PathUnder(rr, worktree) || linksThroughPrivateMount(r)
		})
		return dedupeRoots(roots)
	default:
		return nil
	}
}

// dropCacheRootsSharingWriteRoots drops each cache root that shares storage
// with a persistent write root (an extra writable root, a linked worktree's
// git metadata): the cache at or inside the write root, or the write root
// inside the cache, by spelling or by where each lands with every link
// followed, dangling ones included, and any link on the write root's way
// (physicalPlaces). An overlay there would discard writes the user granted
// for good. Such a cache is simply not overlaid: the granted root is bound
// writable as usual, the env floor sends the Go cache variables that pointed
// there to the session's temp directory (ApplyEnvFloor), and other writes into
// it fail where they happen instead of vanishing.
//
// This is judged at resolution, for the scratch at wrapper creation, and
// again at each spawn (servableCacheRoot), so a granted root retargeted since
// is caught too.
//
// Containment compares resolved spellings exactly, so two spellings that differ
// only by letter case on a case-insensitive Linux volume are not matched by
// this cache-overlay check.
func dropCacheRootsSharingWriteRoots(cacheRoots, writeRoots []string) []string {
	within := func(c, w string) bool { return c == w || identifier.PathUnder(c, w) }
	return slices.DeleteFunc(cacheRoots, func(c string) bool {
		rc := physicalLanding(c)
		return slices.ContainsFunc(writeRoots, func(w string) bool {
			return within(c, w) || within(w, c) || slices.ContainsFunc(physicalPlaces(w), func(l string) bool {
				return within(rc, l) || within(l, rc)
			})
		})
	})
}

// inPrivateMount reports whether p is spelled under a directory bwrap gives
// each spawn its own copy of (a private /tmp and a minimal /dev), where host
// symlinks are not visible.
func inPrivateMount(p string) bool {
	return identifier.PathUnder(p, "/tmp") || identifier.PathUnder(p, "/dev")
}

// linksThroughPrivateMount reports whether resolving p follows a symlink that
// lies in a private mount (inPrivateMount), or after following any symlink
// reaches into one, at any step of the chain. Inside the sandbox such a link
// is hidden or leads elsewhere, so an overlay at p would not sit over the
// storage p names on the host.
func linksThroughPrivateMount(p string) bool {
	found := false
	walkPhysical(p, func(path string, link, followed bool) bool {
		found = (link || followed) && inPrivateMount(path)
		return found
	})
	return found
}

// physicalLanding returns where p lands once every symlink on its way is
// followed, dangling ones included: for a path that does not exist yet, where
// creating it would put it.
func physicalLanding(p string) string {
	places := physicalPlaces(p)
	return places[len(places)-1]
}

// physicalPlaces returns the host locations a write to p touches: each
// symlink on its way, where it sits (a spawn could replace a dangling one with
// a directory), and where p lands once every link is followed, dangling ones
// included (for a path that does not exist yet, where creating it would put
// it).
func physicalPlaces(p string) []string {
	var places []string
	landing, _ := walkPhysical(p, func(path string, link, _ bool) bool {
		if link {
			places = append(places, StripDataVolumeAlias(path))
		}
		return false
	})
	return append(places, StripDataVolumeAlias(landing))
}

// walkPhysical resolves p one component at a time as the kernel does: each
// symlink is followed (a ".." in a target climbs from where the link
// resolved, not lexically), and missing components are kept as spelled. When
// visit is non-nil it sees each symlink before it is followed (link true) and
// each path the walk then settles on (link false), with followed saying
// whether any link was followed before; returning true stops the walk. It
// returns the path reached, and false when a link cannot be read or the chain
// passes 40 links.
func walkPhysical(p string, visit func(path string, link, followed bool) bool) (string, bool) {
	pending := strings.Split(p, "/")
	cur, followed := "/", false
	for hops := 0; len(pending) > 0; {
		comp := pending[0]
		pending = pending[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
		default:
			next := filepath.Join(cur, comp)
			fi, err := os.Lstat(next)
			if err == nil && fi.Mode()&os.ModeSymlink != 0 {
				if visit != nil && visit(next, true, followed) {
					return next, true
				}
				target, err := os.Readlink(next)
				if hops++; err != nil || hops > 40 {
					return next, false
				}
				if filepath.IsAbs(target) {
					cur = "/"
				}
				followed = true
				pending = append(strings.Split(target, "/"), pending...)
				continue
			}
			cur = next
		}
		if visit != nil && visit(cur, false, followed) {
			return cur, true
		}
	}
	return cur, true
}

// goCacheRoots are the directories the go command writes caches to: pkg under
// the first GOPATH entry, which holds the default module cache and the checksum
// database, Go's default $HOME/go/pkg, plus a GOMODCACHE or GOCACHE configured
// somewhere else. A relative value, which the go command refuses, contributes
// nothing. A configured root nested in another (GOMODCACHE=$HOME/go/pkg/mod)
// is listed here; each spawn serves it through the outer overlay
// (liveCacheRoots), so go clean -modcache can remove it.
func goCacheRoots(host HostFacts) []string {
	var roots []string
	if entries := goPathEntries(host); len(entries) > 0 {
		roots = append(roots, filepath.Join(entries[0], "pkg"))
	}
	// Go's default stays served alongside a custom GOPATH: a spawn whose
	// environment does not carry that GOPATH (or the GOENV that set it) falls
	// back to $HOME/go.
	if def := goPathEntries(HostFacts{Home: host.Home}); len(def) > 0 {
		roots = append(roots, filepath.Join(def[0], "pkg"))
	}
	for _, dir := range []string{host.GoModCache, host.GoCache} {
		roots = append(roots, absRoots(dir)...)
	}
	return roots
}

// npmCargoCacheRoots are the cache directories npm and cargo move with the
// environment or npm's .npmrc files: $npm_config_cache and $CARGO_HOME, plus
// the absolute `cache=` values the probe read from the user and global .npmrc
// and the project one under worktree (#4542). A relative value, which each tool
// resolves against its own working directory, is not a stable root and
// contributes nothing — the go command's rule for its cache settings.
func npmCargoCacheRoots(host HostFacts, worktree, sessionDir string) []string {
	roots := absRoots(host.NpmConfigCache, host.CargoHome)
	// The probe only records absolute values from .npmrc files.
	roots = append(roots, host.NpmrcCaches...)
	if projectDir := npmProjectDir(sessionDir, worktree); projectDir != "" {
		roots = append(roots, readProjectNpmrcCacheRoots(filepath.Join(projectDir, ".npmrc"), npmrcHostLookup(host), host.Home)...)
	}
	return roots
}

// npmProjectDir returns the directory whose .npmrc npm uses for a session
// started in cwd: the nearest ancestor at or above cwd (and at or below
// worktree) holding package.json or node_modules, else cwd. It keeps the
// session's own package config authoritative inside a larger checkout.
func npmProjectDir(cwd, worktree string) string {
	cwd = identifier.ResolveClean(cwd)
	if cwd == "" {
		return ""
	}
	worktree = identifier.ResolveClean(worktree)
	dir := cwd
	for {
		for _, marker := range []string{"package.json", "node_modules"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir
			}
		}
		if worktree == "" || dir == worktree || !identifier.PathUnder(dir, worktree) {
			return cwd
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return cwd
		}
		dir = parent
	}
}

// absRoots returns the absolute entries of dirs, in order, dropping the rest: a
// relative configured cache location resolves against each tool's own working
// directory, so it names no stable root.
func absRoots(dirs ...string) []string {
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if filepath.IsAbs(dir) {
			out = append(out, dir)
		}
	}
	return out
}

// cacheStrategyFor picks the cache strategy: workspace-write overlays only on a
// bwrap host that supports overlay, else session-private; restricted is always
// session-private; read-only/off need none.
func cacheStrategyFor(mode Mode, backend Backend, host HostFacts) CacheStrategy {
	switch mode {
	case ModeWorkspaceWrite:
		if backend == BackendBwrap && host.OverlaySupported {
			return CacheOverlay
		}
		return CacheSessionPrivate
	case ModeRestricted:
		return CacheSessionPrivate
	default: // read-only, off
		return CacheNone
	}
}

// scopesFor builds the file-tool and spawned-process access scopes for a mode.
func scopesFor(policy SandboxPolicy, host HostFacts, layout GitLayout, worktree string) (fileTool, spawned AccessScope) {
	switch policy.Mode {
	case ModeOff, ModeReadOnly:
		// Reads anywhere (minus masked); no writes beyond the session's scratch
		// and temp.
		// ModeOff reaches here only as the write-blocked degrade — plain off never
		// calls scopesFor — and takes read-only's scope by construction, because
		// read-only is the box it stands in for.
		//
		// The worktree is a READ root even though reads are already allowed anywhere.
		// It is an ANCHOR, not a limit: openRead resolves an in-root target beneath
		// this root's fd, which tolerates a symlinked ANCESTOR of the worktree while
		// still refusing a symlink component INSIDE it. Without it every read takes
		// the "/"-anchored no-symlinks path, and a workspace reached through a
		// symlinked ancestor (a bind-mounted link, a symlinked checkout, macOS
		// /tmp) is unreadable — a workspace shape, not an attack. The other modes
		// need no equivalent: their worktree is already a WRITE root, which openRead
		// anchors at first.
		anchor := dedupeRoots([]string{worktree})
		fileTool = AccessScope{Read: ReadAnywhere, ReadRoots: anchor}
		spawned = AccessScope{Read: ReadAnywhere, ReadRoots: dedupeRoots(policy.InfraReadRoots)}

	case ModeWorkspaceWrite:
		writeFile := dedupeRoots(append([]string{worktree}, policy.ExtraWritableRoots...))
		// Spawned writes additionally reach the git metadata subset (objects/refs/
		// index/logs/packed-refs); config/hooks stay in Git.ProtectedPaths.
		writeSpawn := dedupeRoots(slices.Concat(writeFile, layout.WritablePaths))
		fileTool = AccessScope{Read: ReadAnywhere, WriteRoots: writeFile}
		spawned = AccessScope{Read: ReadAnywhere, ReadRoots: dedupeRoots(policy.InfraReadRoots), WriteRoots: writeSpawn}

	case ModeRestricted:
		// File tools stay WORKTREE-ONLY (tools = what the model may browse). The
		// common-.git read grant is a SPAWNED need (the git subprocess must read
		// common config), so it belongs to the spawned layer only — not the file
		// tools, which would otherwise let the model browse the whole main .git.
		readFile := dedupeRoots(append([]string{worktree}, policy.ExtraReadRoots...))
		writeFile := dedupeRoots(append([]string{worktree}, policy.ExtraWritableRoots...))
		// Spawned procs additionally read the common git dir + system roots (to
		// execute), the host's developer-toolchain directories (macOS ships git and
		// friends as xcrun shims that exec the real binary out of the active
		// developer directory — ruled 2026-08-06), the Go toolchain root
		// (HostFacts.GoRoot), the user's global git config
		// FILES (git fatals on a present-but-unreadable ~/.gitconfig, so without
		// them git was unusable in this mode on any host with a global config —
		// read-only and file-exact, ruled 2026-08-07), the session's hook/MCP-server
		// paths (session infrastructure, which must run in every mode — ruled
		// 2026-08-06), and write the git metadata subset. Those extra grants stay OUT
		// of readFile: a hook living in the plugin cache must be executable and the
		// git shim must reach its toolchain, but the model must not gain a file-tool
		// browse grant over either along with it.
		//
		// The other modes carry their own InfraReadRoots line above: reads are
		// already allowed anywhere minus the mask, so the grant adds nothing to
		// what a spawned process may read on the host — but a root under /tmp (or
		// /dev/shm) is shadowed by the backend's private mount there, and only a
		// ReadRoots entry re-binds it (#6208). A masked root still stays masked in
		// every mode: the fail-closed filter below applies to all of them.
		devRoots := guardedHostRoots(host.DeveloperToolRoots, host.Home, worktree)
		goRoot := guardedHostRoots([]string{host.GoRoot}, host.Home, worktree)
		if len(goRoot) == 1 && (underByIdentity(goRoot[0], worktree) || insideAnotherWorktree(goRoot[0], layout, worktree, host.GitCeilingDirs)) {
			// Admitted with a worktree of this repository, this session's or
			// another's. Naming it again would grant whatever a task working
			// in that worktree replaces it with. Containment is judged by file
			// identity: on a case-insensitive filesystem another spelling of a
			// worktree would otherwise read as outside it.
			goRoot = nil
		}
		gitConfig := guardedHostRoots(slices.Concat(host.GitGlobalConfigPaths, host.GitSystemConfigPaths), host.Home, worktree)
		readSpawn := dedupeRoots(slices.Concat(readFile, layout.ReadGrantPaths, defaultSystemReadRoots, devRoots, goRoot, gitConfig, policy.InfraReadRoots))
		writeSpawn := dedupeRoots(slices.Concat(writeFile, layout.WritablePaths))
		fileTool = AccessScope{Read: ReadWorktreeOnly, ReadRoots: readFile, WriteRoots: writeFile}
		spawned = AccessScope{Read: ReadWorktreeOnly, ReadRoots: readSpawn, WriteRoots: writeSpawn}
	}
	if policy.WriteBlocked {
		fileTool.WriteRoots = nil
		spawned.WriteRoots = nil
	}
	return fileTool, spawned
}

// dedupeRoots cleans, drops empty/whitespace-only entries, and de-duplicates a
// root list, preserving first-seen order. A whitespace-only entry ("   ") is
// dropped rather than emitted: filepath.Clean does not trim whitespace, so an
// un-dropped "   " would become a relative grant root the absolute-path
// enforcement layers never match (a silent grant). The extra-root validation
// already refuses a non-absolute non-empty entry; a whitespace-only entry is
// treated as empty here.
func dedupeRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if strings.TrimSpace(r) == "" {
			continue
		}
		c := filepath.Clean(r)
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// resolveExistingPrefix returns p with its longest existing ancestor resolved
// through symlinks and the missing rest appended, so a path that does not exist
// yet is still placed where creating it would land.
func resolveExistingPrefix(p string) string {
	return resolvePrefixWith(p, evalSymlinksSharingParents(prefixLstat))
}

// resolvePrefixWith is resolveExistingPrefix over eval, so the paths of one
// judgment can share eval and read each ancestor once between them.
func resolvePrefixWith(p string, eval func(string) (string, error)) string {
	return StripDataVolumeAlias(canonicalizeLongestPrefix(p, eval))
}

// prefixLstat reads a path without following it, to find where the path's
// existing prefix resolves through symlinks. A test swaps it to count how
// often one resolution rereads a path.
var prefixLstat = os.Lstat

// withResolvedMasks adds the symlink-resolved location of each masked path that
// is reached through a symlink (for one not created yet, where creating it
// would land), so a secret is masked under both spellings: the
// file tools compare paths, and would otherwise read a symlinked credential
// directory (or config root) by its target's name. The backends already mask
// the resolved target. The pseudo-filesystem floor is left as written: its
// entries are host paths the backends handle by mount, and its aliases (such as
// /var/run -> /run) are listed already.
func withResolvedMasks(masked []string) []string {
	out := slices.Clone(masked)
	eval := evalSymlinksSharingParents(os.Lstat)
	for _, m := range masked {
		if slices.Contains(defaultPseudoFSPaths, m) {
			continue
		}
		resolved := StripDataVolumeAlias(canonicalizeLongestPrefix(m, eval))
		// The filesystem's own spelling too (another letter case or Unicode
		// normalization than the configured path), which the kernel reports
		// for an opened file and the carve-outs are pinned to.
		for _, spelling := range []string{resolved, onDiskSpelling(resolved)} {
			if spelling != m && !slices.Contains(out, spelling) {
				out = append(out, spelling)
			}
		}
	}
	return out
}

// filterMasked drops any root the policy masks (ResolvedPolicy.Masks), upholding
// the invariant that a resolved policy never grants a denylisted/pseudo-fs path.
func filterMasked(roots []string, rp ResolvedPolicy) []string {
	if len(roots) == 0 {
		return roots
	}
	out := roots[:0:0]
	for _, r := range roots {
		if !rp.masks(r, false) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// withEvenerSecretMasks adds Evener's own credential paths, each as named and
// where its symlinks lead, unless a mask already covers it. With precreate, a
// directory that a login could create later is created now, because bubblewrap
// masks only what exists. That is best effort: one this process cannot create
// holds nothing to hide, and every spawn looks again.
func withEvenerSecretMasks(masked []string, host HostFacts, worktree string, precreate bool) []string {
	masked = slices.Clone(masked)
	secrets := host.EvenerSecretPaths
	if host.EvenerRunDir != "" {
		// The run directory is masked whole, so one that also holds the home, the
		// worktree, a temp root or a state root is left alone.
		anchors := slices.Concat([]string{host.Home, worktree}, sharedTempRoots)
		for _, s := range secrets {
			anchors = append(anchors, filepath.Dir(s.Path))
		}
		if !NewRootGuard(anchors...).holdsAnchor(CanonicalPath(host.EvenerRunDir)) {
			secrets = append(slices.Clip(secrets), userdirs.CredentialPath{Path: host.EvenerRunDir, Precreate: true})
		}
	}
	for _, s := range secrets {
		landing := physicalLanding(s.Path)
		if s.Precreate && precreate {
			_ = fsatomic.MkdirAll(landing, 0o700)
		}
		for _, p := range []string{s.Path, landing} {
			if !isUnderAnyRoot(p, masked) {
				masked = append(masked, p)
			}
		}
	}
	return masked
}

// withEvenerConfigMask returns the masked set with Evener's own config root in
// it, plus the masks that stand for that root: ~/.config/evener while the
// denylist holds it, and the host's configured root (HostFacts.EvenerConfigRoot)
// when XDG_CONFIG_HOME moved it, since the credentials live wherever the root
// is. A user who removed ~/.config/evener from the denylist removed both, and one
// who removed the relocated root itself removed that. reads holds what the
// judgments of one resolution have read.
func withEvenerConfigMask(masked []string, host HostFacts, policy SandboxPolicy, reads *pathReads) (all, configMasks []string) {
	def := filepath.Join(host.Home, ".config", "evener")
	if !slices.Contains(masked, def) {
		return masked, nil
	}
	configMasks = []string{def}
	cr := filepath.Clean(host.EvenerConfigRoot)
	// A config root the user denylisted themselves stays theirs: it is masked,
	// and nothing is carved from it, since their own entries win.
	for _, a := range policy.DenylistAdd {
		if added := resolveHomePath(a, host.Home); sameDir(added, def, reads) || sameDir(added, cr, reads) {
			configMasks = nil
		}
	}
	if !filepath.IsAbs(host.EvenerConfigRoot) || cr == def || slices.Contains(masked, cr) {
		return masked, configMasks
	}
	for _, r := range policy.DenylistRemove {
		if resolveHomePath(r, host.Home) == cr {
			return masked, configMasks
		}
	}
	if configMasks == nil {
		return append(slices.Clone(masked), cr), nil
	}
	return append(slices.Clone(masked), cr), append(configMasks, cr)
}

// sameDir reports whether a and b name the same directory: by file identity,
// since neither spelling nor resolved path tells on a case-insensitive volume
// (~/.CONFIG/EVENER is ~/.config/evener), or, for one not created yet, by
// where creating each would land, in the filesystem's own spelling of the
// existing part.
func sameDir(a, b string, reads *pathReads) bool {
	return a == b || reads.sameFile(a, b) || reads.existingPrefix(a) == reads.existingPrefix(b) ||
		onDiskSpelling(reads.existingPrefix(a)) == onDiskSpelling(reads.existingPrefix(b))
}

// identityStat reads a path's identity for the checks that compare
// directories by file. A test swaps it to count how often one resolution
// rereads a directory.
var identityStat = os.Stat

// sameFile reports whether a and b both exist and are the same file.
func sameFile(a, b string) bool {
	fa, aerr := identityStat(a)
	fb, berr := identityStat(b)
	return aerr == nil && berr == nil && os.SameFile(fa, fb)
}

// underByIdentity reports whether p, or a directory above it, is the existing
// directory dir (sameFile), so containment holds under any spelling of either.
func underByIdentity(p, dir string) bool {
	var reads pathReads
	return reads.underByIdentity(p, dir)
}

// pathReads holds what one judgment read: each path's file identity and where
// its existing prefix resolves. The same ancestors are compared with every
// mask, so a path is read once here, not once per mask, and a path's first
// answer stands for the whole judgment.
type pathReads struct {
	identities map[string]os.FileInfo // a nil entry: the path does not exist
	prefixes   map[string]string
	// one walk for the whole judgment, so the ancestors of the paths it
	// resolves are each read once between them
	eval func(string) (string, error)
}

// sameFile reports whether a and b both exist and are the same file.
func (reads *pathReads) sameFile(a, b string) bool {
	fa, aOK := reads.identity(a)
	fb, bOK := reads.identity(b)
	return aOK && bOK && os.SameFile(fa, fb)
}

// identity returns the stat of p as identityStat gives it, reading it once.
// A path that does not exist is remembered as absent for the whole judgment.
// Any other read failure is returned as not read and not remembered: the
// next judgment reads the path again, rather than judge absent a mask whose
// read failed for a moment.
func (reads *pathReads) identity(p string) (os.FileInfo, bool) {
	if info, read := reads.identities[p]; read {
		return info, info != nil
	}
	info, err := identityStat(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if reads.identities == nil {
		reads.identities = map[string]os.FileInfo{}
	}
	reads.identities[p] = info
	return info, err == nil
}

// underByIdentity reports whether p, or a directory above it, is the existing
// directory dir by file identity.
func (reads *pathReads) underByIdentity(p, dir string) bool {
	for {
		if p == dir || reads.sameFile(p, dir) {
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// existingPrefix is resolveExistingPrefix, read once for the judgment.
func (reads *pathReads) existingPrefix(p string) string {
	if prefix, read := reads.prefixes[p]; read {
		return prefix
	}
	if reads.eval == nil {
		reads.eval = evalSymlinksSharingParents(prefixLstat)
	}
	prefix := resolvePrefixWith(p, reads.eval)
	if reads.prefixes == nil {
		reads.prefixes = map[string]string{}
	}
	reads.prefixes[p] = prefix
	return prefix
}

// overlapsMaskByIdentity reports whether any of masked, other than the entries
// standing for Evener's config mask (configMasks, as resolution listed them),
// is by file identity at, above or inside the directory at. Only those exact
// entries are exempt: a user's entry naming the same directory in another
// case is theirs, and wins. reads holds what the judgments of one resolution
// have read.
func overlapsMaskByIdentity(masked, configMasks []string, at string, reads *pathReads) bool {
	return slices.ContainsFunc(masked, func(m string) bool {
		if slices.Contains(configMasks, m) {
			return false
		}
		// The mask (through any symlink: os.Stat follows it) at or above the
		// directory, the mask's spelling inside it, or where it now resolves
		// inside it.
		return reads.underByIdentity(at, m) || reads.underByIdentity(m, at) || reads.underByIdentity(reads.existingPrefix(m), at)
	})
}

// onDiskSpelling returns p as the filesystem stores it (diskSpelling: real
// letter case and Unicode normalization, read without following symlinks, the
// macOS data-volume firmlink spelling stripped), or, for a path not created
// yet or running through a link, its nearest such ancestor so spelled with the
// rest appended. Callers pass symlink-resolved paths; one that runs through a
// link therefore never matches a pinned carve-out.
func onDiskSpelling(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for {
		if s, ok := diskSpelling(p); ok {
			return StripDataVolumeAlias(filepath.Join(append([]string{s}, rest...)...))
		}
		parent := filepath.Dir(p)
		if parent == p {
			return StripDataVolumeAlias(filepath.Join(append([]string{p}, rest...)...))
		}
		rest = append([]string{filepath.Base(p)}, rest...)
		p = parent
	}
}

// unmaskedContentRoots admits the host's Evener content roots as read-only
// roots carved out of Evener's config mask. A candidate is refused when it
// fails the shared-tree guard (relative, at or above home, the worktree or a
// temp root), lies at or beneath the non-removable pseudo-fs floor, sits under
// any mask other than Evener's config mask (a user's own denylist entry above
// it wins), holds a masked path (carving it out would expose that path),
// overlaps a write root (it would not stay read-only), or resolves anywhere but
// its own place under the mask (carveOutEscapes). guardedHostRoots only cleans
// a candidate, without resolving symlinks, so these checks see its literal
// spelling: a cache -> plugins symlink is refused
// (TestEvenerContentRootsRefuseASymlinkWithinTheConfigMask). Masking is by
// path, so a hard link placed inside a carve-out to a masked file is readable
// through it, the same documented residual as a hard link in the worktree
// (docs/internals/sandbox-internals.md, "Known residuals"); the sandboxed session cannot create
// one, since it can neither write the carve-out nor see the masked file.
// reads holds what the judgments of one resolution have read.
func unmaskedContentRoots(candidates, masked, configMasks, writeRoots []string, home, worktree string, darwin bool, reads *pathReads) ([]string, map[string]string, map[string]bool) {
	// A writable root can alias a content root through a symlink, so overlap is
	// judged by resolved location as well as by spelling.
	for _, w := range slices.Clone(writeRoots) {
		if resolved, err := filepath.EvalSymlinks(w); err == nil && resolved != w {
			writeRoots = append(writeRoots, resolved)
		}
	}
	var out []string
	at := map[string]string{}
	missing := map[string]bool{}
	// A mask that is itself a symlink into a content root (~/.ssh pointing
	// under the skills dir) would make its secrets readable through the
	// carve-out. Where a mask resolves does not depend on the root.
	maskTargets := map[string]string{}
	for _, m := range masked {
		if target, err := filepath.EvalSymlinks(m); err == nil {
			maskTargets[m] = target
		}
	}
	for _, root := range guardedHostRoots(candidates, home, worktree) {
		switch {
		case isUnderAnyRoot(root, defaultPseudoFSPaths),
			slices.ContainsFunc(masked, func(m string) bool { return identifier.PathUnder(m, root) }),
			slices.ContainsFunc(masked, func(m string) bool { return identifier.PathUnder(root, m) && !slices.Contains(configMasks, m) }),
			slices.ContainsFunc(writeRoots, func(w string) bool { return identifier.PathUnder(w, root) || identifier.PathUnder(root, w) }):
			continue
		}
		// Resolved once: every check below, the pinned location and the
		// resolved spelling all use this same answer, so a swap in between
		// cannot slip a different location in.
		// One not created yet resolves to where creating it would land.
		resolved := reads.existingPrefix(root)
		if slices.ContainsFunc(writeRoots, func(w string) bool { return identifier.PathUnder(w, resolved) || identifier.PathUnder(resolved, w) }) ||
			carveOutEscapes(resolved, root, masked, reads) {
			continue
		}
		// The checks above compare spellings; on a case-insensitive volume a
		// mask spelled in another case (~/.config/evener/SKILLS) is the same
		// directory, so overlap with any mask but Evener's config mask is also
		// judged by file identity.
		if overlapsMaskByIdentity(masked, configMasks, resolved, reads) {
			continue
		}
		if slices.ContainsFunc(masked, func(m string) bool {
			target, isLink := maskTargets[m]
			return isLink && (identifier.PathUnder(target, root) || identifier.PathUnder(target, resolved))
		}) {
			continue
		}
		// The root is exempt under its resolved spelling too, which is how the
		// file tools see a directory they opened (its canonical path), and
		// under the filesystem's own spelling of it. Every spelling is held to
		// that on-disk spelling (CarveOutResolvesTo compares exactly), even for
		// a root not created yet.
		disk := onDiskSpelling(resolved)
		// Only a root that did not exist at resolution may have its pin
		// re-derived later; an existing root keeps its exact location.
		_, statErr := os.Lstat(root)
		rootMissing := statErr != nil
		out = append(out, root, resolved, disk)
		at[root], at[resolved], at[disk] = disk, disk, disk
		missing[root], missing[resolved], missing[disk] = rootMissing, rootMissing, rootMissing
		// guardedHostRoots strips the macOS data-volume firmlink spelling
		// (/System/Volumes/Data/Users/...), which names the same directory and
		// which a configured XDG_CONFIG_HOME, and so a skill's path, may carry.
		if darwin {
			alias := firmlinkAlias(root)
			out = append(out, alias)
			at[alias] = disk
			missing[alias] = rootMissing
		}
	}
	return dedupeRoots(out), at, missing
}

// CarveOutIntact reports whether root, one of the UnmaskedRoots, still resolves
// to its own place under the mask it is carved from. A root can be swapped for
// a symlink after resolution, so a layer that opens it checks again first.
func (rp ResolvedPolicy) CarveOutIntact(root string) bool {
	resolved, err := filepath.EvalSymlinks(root)
	return err == nil && rp.CarveOutResolvesTo(root, resolved)
}

// CarveOutResolvesTo reports whether resolved, a real location the carve-out
// root was found at (say the canonical path of a directory opened through it),
// is the root's own place under the mask it is carved from.
func (rp ResolvedPolicy) CarveOutResolvesTo(root, resolved string) bool {
	// A root is held to where it resolved at session start (or, not created
	// yet, where creating it would land), so redirecting an enclosing
	// directory later cannot move the grant.
	//
	// These re-checks keep the grant correct when the files around it change;
	// they are not a defence against another local process rearranging the
	// user's home mid-session, which the threat model trusts
	// (docs/internals/sandbox-internals.md, "Threat model"). Both sides are compared exactly
	// in the filesystem's own spelling (onDiskSpelling): a spelling from the
	// environment in another letter case or Unicode normalization, or the
	// macOS firmlink alias, names the same directory, while a different
	// directory never shares its on-disk spelling.
	at, ok := rp.carveOutAt[root]
	if !ok {
		return false
	}
	if onDiskSpelling(resolved) != at {
		// Only a root that did not exist at resolution was pinned with its
		// literal trailing spelling, so only it may be re-derived to the
		// spelling the filesystem stores now.
		if !rp.carveOutMissing[root] || !carveOutAtSpelling(at, root, resolved) {
			return false
		}
	}
	return !rp.maskOverlapsCarveOut(root)
}

// carveOutAtSpelling reports whether a carve-out root that did not exist at
// resolution now sits at resolved under the spelling the filesystem stores: the
// root is one existing directory whose parent is the pinned parent, and only
// the final name's case differs. A symlink at either name is refused, so a link
// planted at a reported path cannot pass for the directory it points to, and
// the parent comparison re-walks both spellings without following a link, so
// redirecting an enclosing directory still moves the grant nowhere.
func carveOutAtSpelling(at, root, resolved string) bool {
	if isSymlink(root) || isSymlink(resolved) {
		return false
	}
	if !strings.EqualFold(filepath.Base(at), filepath.Base(resolved)) {
		return false
	}
	if parent := filepath.Dir(at); parent != filepath.Dir(resolved) {
		pinnedParent, pinnedOK := diskSpelling(parent)
		resolvedParent, resolvedOK := diskSpelling(filepath.Dir(resolved))
		if !pinnedOK || !resolvedOK ||
			StripDataVolumeAlias(pinnedParent) != StripDataVolumeAlias(resolvedParent) {
			return false
		}
	}
	return sameFile(root, resolved)
}

// maskOverlapsCarveOut reports whether a mask other than Evener's config mask
// overlaps root's pinned location now, by file identity: a user's mask naming
// it in another case (for a directory created after resolution), or a mask
// whose own path or an ancestor was made a link after resolution so it
// resolves into, onto or above the carve-out (~/.docker linked to a directory
// inside the skills dir). It is asked at every carve-out open and by Masks for
// every path inside one, so a read reaching the carve-out by another spelling
// or anchor is caught too, and the carve-out comes back once the cause goes.
//
// Evener's own config-mask entries stay exempt even if their targets change
// mid-session: only another local process could retarget them, and the threat
// model trusts it (docs/internals/sandbox-internals.md, "Threat model").
//
// Because it runs on every such check, only the masks that can have come to
// overlap since admission (which judged every mask by identity) are judged
// again: one that resolves somewhere other than at resolution, or one that has
// come into or gone out of existence, such as a case- or normalization-variant
// entry for a directory created since. A mask unchanged since admission still
// does not overlap.
func (rp ResolvedPolicy) maskOverlapsCarveOut(root string) bool {
	at := rp.carveOutAt[root]
	candidates := slices.DeleteFunc(slices.Clone(rp.MaskedPaths), func(m string) bool {
		_, err := os.Lstat(m)
		return err == nil == rp.maskExistedAt[m] && resolveExistingPrefix(m) == rp.maskResolvedAt[m]
	})
	return overlapsMaskByIdentity(candidates, rp.configMasks, at, &pathReads{})
}

// carveOutEscapes reports whether resolved, the symlink-resolved location of the
// carve-out root, is anywhere but the root's own place inside the mask it is
// carved from: under another mask, under the pseudo-fs floor, or elsewhere in
// its own mask through a symlink at or below that mask.
// The backends re-grant a carve-out at its real path, so such a root would
// re-expose that other mask. Masks are compared both as written and resolved.
// reads holds what the judgments of one resolution have read.
func carveOutEscapes(resolved, root string, masked []string, reads *pathReads) bool {
	if isUnderAnyRoot(resolved, defaultPseudoFSPaths) {
		return true
	}
	// A resolution at or above any mask would re-grant that mask whole.
	for _, m := range masked {
		if identifier.PathUnder(m, resolved) {
			return true
		}
	}
	// The masks the root's own path sits under, and their resolved spellings
	// (withResolvedMasks lists both), are the mask it is carved from.
	var own []string
	for _, m := range masked {
		if identifier.PathUnder(root, m) {
			own = append(own, reads.existingPrefix(m))
		}
	}
	isOwn := func(m string) bool {
		if slices.Contains(own, m) {
			return true
		}
		return slices.Contains(own, reads.existingPrefix(m))
	}
	for _, m := range masked {
		if !identifier.PathUnder(root, m) && isOwn(m) {
			continue
		}
		if identifier.PathUnder(root, m) {
			// The mask the root is carved from: the root must resolve to its own
			// place inside it, so a symlink at or below the mask cannot redirect
			// the re-grant to the config root or the store's metadata.
			rel, err := filepath.Rel(m, root)
			if err != nil || resolved != filepath.Join(reads.existingPrefix(m), rel) {
				return true
			}
			continue
		}
		if identifier.PathUnder(resolved, m) {
			return true
		}
		if identifier.PathUnder(resolved, reads.existingPrefix(m)) {
			return true
		}
	}
	return false
}

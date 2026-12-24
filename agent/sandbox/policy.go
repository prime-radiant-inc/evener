// Package sandbox owns evener's backend-independent sandbox policy model: the
// mode enum and its flag/config parsing, the default secrets+pseudo-filesystem
// denylist, host-capability facts (probed behind an injectable interface),
// git-surface resolution, and the resolver that turns a (mode, network, host,
// cwd) request into an exact ResolvedPolicy — the grants, denials, network
// decision, cache strategy, and enforcing backend that every backend (bwrap,
// Seatbelt) is later held to via the exported contract harness.
//
// A resolved policy is live: cmd/evener turns a non-off --sandbox mode into an
// enforced session environment at session start, confining the in-process file
// tools and, on a backend the host can serve, every spawned command through the
// kernel wrapper. The milestone sequence that staged this (policy first, then
// file tools, then the kernel wrapper, then the flag flip) is not this package's
// contract; it lives in
// docs/superpowers/specs/2026-07-08-sandboxing-design.md with the rest of the
// dated design.
package sandbox

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// Mode is the sandbox enforcement mode, selected once at session start and
// immutable for the session's lifetime — no tool call can relax it. The zero
// value is ModeOff, so an absent or nil policy applies no sandbox.
type Mode int

const (
	// ModeOff applies no kernel sandbox or workspace boundary to file tools
	// and command cwd. A derived WriteBlocked role retains its file-tool scope.
	// The zero value.
	ModeOff Mode = iota
	// ModeReadOnly denies all file-tool writes (session tmp excepted) and
	// confines spawned-process writes to tmp; reads are anywhere minus the
	// denylist. A read-only session cannot commit.
	ModeReadOnly
	// ModeWorkspaceWrite grants writes to the worktree, session tmp, and
	// contained caches; reads are anywhere minus the denylist.
	ModeWorkspaceWrite
	// ModeRestricted confines file-tool reads and writes to the worktree (plus
	// tmp); spawned processes additionally read system roots. The tightest mode.
	ModeRestricted
)

// modeNames maps each Mode to the name the --sandbox flag accepts and a session
// persists. Kept in enum order so AllModes and the round-trip stay aligned.
var modeNames = [...]string{
	ModeOff:            "off",
	ModeReadOnly:       "read-only",
	ModeWorkspaceWrite: "workspace-write",
	ModeRestricted:     "restricted",
}

// AllModes returns every Mode in enum order. Used by the round-trip test and by
// callers that enumerate the mode space (e.g. flag help, the contract table).
func AllModes() []Mode {
	return []Mode{ModeOff, ModeReadOnly, ModeWorkspaceWrite, ModeRestricted}
}

// String returns the mode's wire name, or "Mode(<n>)" for an out-of-range value
// (which never occurs for a value produced by ParseMode).
func (m Mode) String() string {
	if int(m) < 0 || int(m) >= len(modeNames) {
		return fmt.Sprintf("Mode(%d)", int(m))
	}
	return modeNames[m]
}

// ModeIsOff reports whether a mode name denotes off — an empty string (the unset
// carrier) or "off", case- and space-insensitive. The live flag/restore paths use
// it to short-circuit the default (off) session BEFORE probing host capabilities,
// so an unsandboxed run never forks the bwrap/overlay/uname probes RealProber
// runs. A mistyped non-off name is not off here; it still reaches ParseMode and
// fails loudly.
func ModeIsOff(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return n == "" || n == modeNames[ModeOff]
}

// readConfinement and writeConfinement place each mode on the two confinement
// axes the lattice is ordered by; a LOWER value is MORE confined. Reads:
// off sees everything (2), the denylisted modes see anywhere-minus-denylist (1),
// restricted sees only the worktree (0). Writes: read-only writes nothing but tmp
// (0), workspace-write and restricted write only the working tree (1), off applies
// no write confinement and writes anywhere (2). Together they make the modes a
// partial (not total) order — read-only and restricted are incomparable — which is
// exactly what AtLeastAsConfining encodes for the delegate no-escalation floor.
func (m Mode) readConfinement() int {
	switch m {
	case ModeOff:
		return 2
	case ModeRestricted:
		return 0
	default: // read-only, workspace-write
		return 1
	}
}

func (m Mode) writeConfinement() int {
	switch m {
	case ModeReadOnly:
		return 0
	case ModeOff:
		return 2
	default: // workspace-write, restricted
		return 1
	}
}

// AtLeastAsConfining reports whether this mode confines at least as much as other
// on BOTH the read and write axes — the security predicate the per-delegate
// sandbox floor enforces: a delegate may request a box only if it is no looser
// than its parent's. Because the axes are independent, the modes form a partial
// order: read-only and restricted are incomparable (read-only reads outside the
// worktree restricted forbids; restricted writes the worktree read-only forbids),
// so AtLeastAsConfining is false between them in BOTH directions. Every mode is at
// least as confining as itself and as an off parent (off is loosest on both axes).
func (m Mode) AtLeastAsConfining(other Mode) bool {
	return m.readConfinement() <= other.readConfinement() &&
		m.writeConfinement() <= other.writeConfinement()
}

// ParseMode maps a mode name to its Mode, tolerating surrounding whitespace and
// case. An unknown name is a typed error rather than a silent default so a
// mistyped --sandbox value fails loudly instead of quietly disabling the box.
func ParseMode(name string) (Mode, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	for m, n := range modeNames {
		if n == norm {
			return Mode(m), nil
		}
	}
	return ModeOff, fmt.Errorf("unknown sandbox mode %q (want one of: off, read-only, workspace-write, restricted)", name)
}

// defaultPseudoFSPaths are the host pseudo-filesystems masked in every sandboxed
// mode, in BOTH the spawned-process and in-process file-tool layers. The
// file-tool masks matter independently: file-tool reads are "anywhere minus
// denylist", so without these a read_file("/proc/<evener-pid>/environ") would read
// evener's own environment — including the provider API key. "/run/user" masks the
// per-user runtime dir (agent sockets) and its subtree.
var defaultPseudoFSPaths = []string{
	"/proc",
	"/sys",
	"/dev/fd",
	"/dev/mem",
	"/run/user",
	// Privileged daemon control sockets. A read-only bind of / (read-only and
	// workspace-write modes) still exposes these, and a read-only bind mount does
	// NOT block connect() to a unix socket, nor does --unshare-net affect AF_UNIX.
	// So a session on a host where the invoking user can reach the docker/podman/
	// containerd/dbus socket could drive the daemon (e.g. `docker run -v /:/host`)
	// straight to host root, even with net=off. Masking the socket paths turns
	// connect() into ECONNREFUSED. (A broader /run policy is deferred: masking all
	// of /run would also hide legitimate runtime state; these are the well-known
	// escalation vectors.)
	"/run/docker.sock",
	"/var/run/docker.sock",
	"/run/podman/podman.sock",
	"/run/containerd/containerd.sock",
	"/run/dbus/system_bus_socket",
}

// defaultSecretHomePaths are the credential directories/files masked in every
// sandboxed mode, expressed relative to $HOME and resolved against the concrete
// home at policy-resolution time.
var defaultSecretHomePaths = slices.Concat([]string{
	".ssh",
	".aws",
	".config/gcloud",
	".netrc",
	".config/evener",
	".gnupg",
	".docker/config.json",
	".kube",
	".git-credentials",

	// System browser profiles and cookie stores hold signed-in sessions and
	// history for every site the user visits. A separate agent browser, such as
	// the one scripts/ops/agent-chrome.sh starts, keeps its own --user-data-dir
	// under TMPDIR and is driven over its DevTools port, so it is unaffected. A
	// host without a given browser simply has nothing at that path to hide.
	"Library/Application Support/Google/Chrome",
	"Library/Application Support/Google/Chrome Beta",
	"Library/Application Support/Google/Chrome Dev",
	"Library/Application Support/Google/Chrome Canary",
	"Library/Application Support/Chromium",
	"Library/Application Support/BraveSoftware",
	"Library/Application Support/Microsoft Edge",
	"Library/Application Support/Microsoft Edge Beta",
	"Library/Application Support/Microsoft Edge Dev",
	"Library/Application Support/Microsoft Edge Canary",
	"Library/Application Support/Arc",
	"Library/Application Support/Firefox",
	"Library/Application Support/Vivaldi",
	"Library/Application Support/Vivaldi Snapshot",
	"Library/Application Support/com.operasoftware.Opera",
	"Library/Safari",
	"Library/Cookies",
	"Library/Containers/com.apple.Safari",
}, underDefaultConfigHome(configHomeBrowserProfiles), []string{
	".mozilla",
	"snap/firefox",
	"snap/chromium",
	"snap/brave",
	".var/app/org.mozilla.firefox",
	".var/app/com.google.Chrome",
	".var/app/org.chromium.Chromium",
	".var/app/com.brave.Browser",
	".var/app/com.microsoft.Edge",
	".var/app/com.vivaldi.Vivaldi",
	".var/app/com.opera.Opera",
})

// configHomeBrowserProfiles are the Linux browser profile directories kept in
// the XDG config home: ~/.config by default, $XDG_CONFIG_HOME when set, since
// Chromium-family browsers and Firefox both follow that variable.
var configHomeBrowserProfiles = []string{
	"google-chrome",
	"google-chrome-beta",
	"google-chrome-unstable",
	"google-chrome-canary",
	"chromium",
	"BraveSoftware",
	"microsoft-edge",
	"microsoft-edge-beta",
	"microsoft-edge-dev",
	"vivaldi",
	"vivaldi-snapshot",
	"opera",
	"mozilla",
}

// underDefaultConfigHome returns names as home-relative paths under ~/.config.
func underDefaultConfigHome(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(".config", name))
	}
	return out
}

// DefaultDenylist returns the spec's default masked set as absolute paths: the
// host pseudo-filesystems plus every credential path resolved against home. The
// result is a freshly allocated slice on every call, so a caller mutating it
// cannot poison the shared defaults.
//
// Precondition: home must be an absolute path. The credential entries are
// home-relative, so a home of "" would yield relative paths the enforcement
// layers (which compare absolute paths) could never match — a silent unmask.
// Resolve guarantees an absolute home before calling this.
func DefaultDenylist(home string) []string {
	out := make([]string, 0, len(defaultPseudoFSPaths)+len(defaultSecretHomePaths))
	out = append(out, defaultPseudoFSPaths...)
	for _, rel := range defaultSecretHomePaths {
		out = append(out, filepath.Join(home, rel))
	}
	return out
}

// SandboxPolicy is the immutable, backend-independent policy request assembled
// at session start from the flag/config layer: the mode, the network decision,
// user extensions to the denylist (add and remove), and extra roots. It is a
// plain value — there is no mutator on it, so nothing the model does mid-session
// can change it. Resolve turns it (plus host facts and cwd) into a ResolvedPolicy.
type SandboxPolicy struct {
	// Mode is the enforcement mode. The zero value (ModeOff) is today's behavior.
	Mode Mode

	// WriteBlocked removes persistent workspace writes from the resolved file-tool
	// and spawned-process scopes while retaining the mode's read scope. It is used
	// for a read-only delegate under a restricted parent: ModeReadOnly would widen
	// that parent's reads, while this flag keeps the restricted read boundary and
	// leaves only the separately provisioned session scratch writable.
	WriteBlocked bool

	// Network reports whether egress is allowed (--sandbox-net on). It is a
	// tri-state: nil means the unset default (ON when sandboxed), a non-nil value
	// is an explicit choice. A plain bool zero value would silently mean OFF, so a
	// SandboxPolicy{Mode: ModeRestricted} would disable network by accident;
	// Resolve collapses nil to on. Only meaningful for a non-off Mode. Mirrors
	// SessionConfig.SandboxNet, which uses the same nil-means-default convention.
	Network *bool

	// DenylistAdd extends the default masked set. Entries may be absolute
	// ("/opt/secret"), home-relative ("~/.foo"), or bare-relative (".foo",
	// joined to home). Human-configured only; never model-changeable.
	DenylistAdd []string

	// DenylistRemove punches holes in the default masked set (same path forms as
	// DenylistAdd). Human-configured only.
	DenylistRemove []string

	// ExtraWritableRoots and ExtraReadRoots are human-configured additional roots
	// folded into the resolved grants. Absolute paths.
	ExtraWritableRoots []string
	ExtraReadRoots     []string

	// InfraReadRoots are the session's HOOK and MCP-SERVER paths: the plugin
	// directories whose hook scripts a session execs, and the directories holding
	// its configured stdio MCP-server programs. Ruled 2026-08-06: hooks and MCP
	// servers are session INFRASTRUCTURE and must work in every sandbox mode, so
	// these roots join the SPAWNED-process read/exec surface in all modes.
	//
	// They are deliberately NOT ExtraReadRoots: this grant is read/exec ONLY and
	// reaches the spawned layer alone, so the model does not gain a file-tool
	// browse grant over the plugin cache, and the write surface is untouched. The
	// credential/pseudo-fs denylist still wins — Resolve drops any root at or under
	// a masked path, and the backends deny masked paths after every allow.
	//
	// They are derived from the session's ACTUAL hook/MCP configuration (see
	// agent.SessionInfraRoots), never from a home-directory glob. Absolute paths.
	InfraReadRoots []string
}

// resolveHomePath turns a denylist/root entry into an absolute path: an absolute
// entry is cleaned as-is; a "~/x" or bare-relative "x" entry is joined to home.
func resolveHomePath(entry, home string) string {
	e := strings.TrimSpace(entry)
	if e == "" {
		return ""
	}
	if filepath.IsAbs(e) {
		return filepath.Clean(e)
	}
	if rest, ok := strings.CutPrefix(e, "~/"); ok {
		e = rest
	}
	return filepath.Clean(filepath.Join(home, e))
}

// EffectiveDenylist returns the absolute masked set for this policy resolved
// against home: the pseudo-filesystem floor (always present), plus the credential
// set extended by DenylistAdd and reduced by DenylistRemove. It is a pure function
// of the policy value and returns a fresh slice; it never mutates the policy or
// the shared defaults.
//
// The pseudo-fs floor (/proc, /sys, …) is NON-REMOVABLE: DenylistRemove applies
// only to the credential/user-added set. Masking /proc is load-bearing — it stops
// a read of /proc/<evener-pid>/environ from leaking evener's own provider API key —
// so a stray or malicious DenylistRemove of /proc can never re-open that path.
// Only the credential dirs (and user additions) are user-removable.
func (p SandboxPolicy) EffectiveDenylist(home string) []string {
	// Non-removable floor first.
	out := make([]string, 0, len(defaultPseudoFSPaths)+len(defaultSecretHomePaths)+len(p.DenylistAdd))
	out = append(out, defaultPseudoFSPaths...)

	// Removable set: default credentials + user additions.
	var removable []string
	for _, rel := range defaultSecretHomePaths {
		removable = appendUnique(removable, filepath.Join(home, rel))
	}
	for _, add := range p.DenylistAdd {
		if abs := resolveHomePath(add, home); abs != "" {
			removable = appendUnique(removable, abs)
		}
	}

	remove := make(map[string]struct{}, len(p.DenylistRemove))
	for _, r := range p.DenylistRemove {
		if abs := resolveHomePath(r, home); abs != "" {
			remove[abs] = struct{}{}
		}
	}
	for _, entry := range removable {
		if _, drop := remove[entry]; !drop {
			out = append(out, entry)
		}
	}
	return out
}

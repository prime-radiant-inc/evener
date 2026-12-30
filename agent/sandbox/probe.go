package sandbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// HostFacts are the backend-relevant capabilities of the host, gathered once at
// session start. They are plain data so the resolver stays a pure function of
// (policy, facts, cwd): the real prober fills them by probing the kernel/binaries;
// unit tests inject a sandboxtest.FakeProber and never touch the host. The three
// fields that matter to the fail-closed floor are OS, BwrapCapable, and (macOS)
// SandboxExecPath.
type HostFacts struct {
	// OS is runtime.GOOS: "linux", "darwin", "windows", …. Sandboxing is only
	// expressible on linux (bwrap) and darwin (Seatbelt); every other OS refuses
	// any sandboxed mode.
	OS string

	// Home is the user's home directory (absolute), the anchor the resolver joins
	// the credential denylist against (~/.ssh, ~/.aws, …). It is a host/session
	// fact rather than a capability, but the resolver needs it and threading it
	// through HostFacts keeps Resolve a pure function of its inputs (no env reads).
	Home string

	// BwrapPath is the resolved bubblewrap binary path, or "" if not found.
	BwrapPath string

	// BwrapCapable reports that bwrap is present AND can actually create the
	// namespaces it needs (unprivileged user namespaces work). bwrap serves the
	// full mode matrix and net=off, so this being true is what lets every mode run.
	//
	// RealProber sets this from a real userns-execution probe (M3): it runs a
	// trivial fully namespaced sandbox and reports true only if it exits 0, so a
	// host with apparmor_restrict_unprivileged_userns=1 (which `--version` fine but
	// cannot namespace) reports false and the floor refuses. Tests set it directly
	// via sandboxtest.FakeProber.
	BwrapCapable bool

	// OverlaySupported reports that bwrap can mount a read-real/write-private
	// overlay (bwrap ≥ 0.5, kernel overlay support). Only affects cache strategy:
	// when false, cache roots degrade to session-private redirect (never
	// persistent-writable).
	OverlaySupported bool

	// SandboxExecPath is the resolved /usr/bin/sandbox-exec path on darwin
	// (Seatbelt), or "" if unavailable. Seatbelt is deny-capable and serves the
	// full mode matrix (cache always session-private — no overlay on macOS).
	SandboxExecPath string

	// DeveloperToolRoots are the macOS developer-toolchain directories a spawned
	// process must be able to READ to run the developer tools macOS ships as
	// xcrun shims. /usr/bin/git is the load-bearing case: it is a shim that execs
	// the real git out of the ACTIVE developer directory (`xcode-select -p`) or
	// the standalone Command Line Tools, neither of which lives under the system
	// read roots — so without these, restricted mode could not run git at all.
	//
	// Read-only, and only consulted by restricted mode (the other modes' spawned
	// layer already reads everything but the denylist). Empty on non-darwin hosts
	// and on a Mac with no toolchain installed; a missing path is simply absent,
	// never a session-start failure.
	DeveloperToolRoots []string

	// DeveloperToolBinDir is the bin directory of the ACTIVE developer directory
	// (`xcode-select -p` + /usr/bin), where the real git, clang and friends that
	// the /usr/bin shims exec actually live. Empty when no toolchain is active or
	// the directory does not exist.
	//
	// It is named so the env floor can put it on PATH and let a sandboxed `git`
	// BE the real git. The /usr/bin shim otherwise memoizes its tool lookup in a
	// cache file under the per-user temp directory confstr(_CS_DARWIN_USER_TEMP_DIR)
	// reports — which honours no env var, sits in a shared multi-tenant tree no
	// mode makes writable, and so fails on every call, making the shim re-run
	// `xcodebuild -find git` each time: two denial lines on stderr and seconds of
	// latency per invocation.
	//
	// Derived from the same `xcode-select -p` probe as DeveloperToolRoots, and so
	// equally untrusted ($DEVELOPER_DIR steers it): the resolver passes it through
	// RootGuard and requires it to be readable under the mode's own grants before
	// naming it. It adds no grant — the directory is already inside the read-only
	// toolchain grant.
	DeveloperToolBinDir string

	// GitGlobalConfigPaths are the user's GLOBAL git config FILES that exist on
	// this host. git-config(1) FILES names two of them —
	// $XDG_CONFIG_HOME/git/config (with $HOME/.config standing in for an unset or
	// empty XDG_CONFIG_HOME) and ~/.gitconfig — and reads BOTH when both exist.
	// They live under $HOME, which restricted mode grants no read of, so without
	// this every git invocation in a restricted session died with
	// "fatal: unable to access '<home>/.gitconfig': Operation not permitted" on
	// any host whose developer has a global config at all.
	//
	// READ-ONLY and FILE-EXACT (ruled 2026-08-07): each entry is an existing
	// non-directory FILE, never a directory and never the home directory itself,
	// so the grant cannot widen into a home read. File-exactness is enforced HERE,
	// at the probe: RootGuard, which every candidate also passes through, refuses
	// shared trees but admits directories by design (the toolchain and hook/MCP
	// grants are directories), so it is the non-directory test below — not the
	// guard — that keeps this grant to files. It changes no write surface — git
	// config and hook writes stay denied — and loses to the credential denylist,
	// so a credential.helper line becomes readable while ~/.git-credentials stays
	// masked. A path that does not exist contributes nothing and never fails
	// session start. A non-empty $GIT_CONFIG_GLOBAL replaces both FILES; a
	// set-but-empty or unreadable value names no config git reads (git ignores
	// it and the developer's settings are silently absent), so nothing is
	// granted for it. An override naming the null device contributes nothing:
	// every sandbox already provides /dev/null, and on Linux a read root there
	// would be bound before --dev and shadowed, which admission rejects.
	GitGlobalConfigPaths []string

	// GitSystemConfigPaths are the SYSTEM-WIDE git config FILES git reads on
	// this host. The built-in location lives under /etc, which restricted mode
	// already grants as a system read root, so this names only an override:
	// $GIT_CONFIG_SYSTEM when it is a non-empty absolute path to an existing
	// non-directory FILE and $GIT_CONFIG_NOSYSTEM does not disable the system
	// config. That override sits anywhere the environment says, typically under
	// $HOME, which restricted mode otherwise grants no read of; an unreadable
	// $GIT_CONFIG_SYSTEM is fatal to git rather than ignored (verified on git
	// 2.43), so without the grant the environment variable could make every git
	// command in a restricted session fail. Like GitGlobalConfigPaths it is
	// READ-ONLY, FILE-EXACT, changes no write surface, and loses to the
	// credential denylist. The null device contributes nothing for the same
	// reason as GitGlobalConfigPaths.
	GitSystemConfigPaths []string

	// GitCeilingDirs are the absolute directories named by the host's
	// GIT_CEILING_DIRECTORIES. Git stops its repository search before entering
	// one; the resolver applies the same boundary so a session launched in a
	// subdirectory of a repository can be scoped to that subdirectory as its own
	// non-Git workspace (#3724). Relative entries are ignored, as git ignores
	// them.
	GitCeilingDirs []string

	// EvenerContentRoots are the installed plugin files in Evener's plugin store
	// and the user's skills directory at their configured locations.
	// Missing directories are listed anyway, so one created mid-session is
	// covered from its next use.
	EvenerContentRoots []string

	// EvenerManagedContentRoots are the installed-plugin content roots inside
	// EvenerContentRoots (the cache and bundled directories), distinct from the
	// user's own skills directory. EvenerManagedContentClean reports whether the
	// plugin store's last complete audit found no Git metadata there; only then
	// may a backend skip its per-spawn walk for those roots.
	EvenerManagedContentRoots []string
	EvenerManagedContentClean bool

	// EvenerConfigRoot is Evener's config root ($XDG_CONFIG_HOME/evener, else
	// ~/.config/evener). Resolve masks it wherever it lives, since that is where
	// hub configuration and credentials are kept.
	EvenerConfigRoot string

	// EvenerSecretPaths are the paths holding Evener's own credentials, as their
	// owners publish them (userdirs.StateCredentialPaths and
	// ProviderCredentialPaths) for every root this process resolves: its state
	// root, the hub's (EVENER_HUB_STATE_ROOT), the MCP OAuth stores and the
	// provider files. Resolve masks each one wherever it lives.
	EvenerSecretPaths []userdirs.CredentialPath
	// EvenerRunDir is the run directory daemons register in, with their
	// tokens, when one is configured. It is apart from EvenerSecretPaths because
	// it is the operator's own choice of directory: Resolve masks it unless it
	// also holds things a session may read.
	EvenerRunDir string

	// EvenerStateRoots are the state roots this process resolves: its own
	// ($XDG_STATE_HOME/evener, else ~/.local/state/evener) and the one the hub
	// passed as EVENER_HUB_STATE_ROOT. They hold evener's own state, so
	// Resolve refuses a writable root that contains one.
	EvenerStateRoots []string

	// SessionStateDir is the session's own state dir, which --state-dir or
	// EVENER_STATE_DIR can place anywhere. The caller that knows it sets it;
	// Resolve refuses a writable root that contains it.
	SessionStateDir string

	// TempBases are the canonical temp bases that hold Evener's per-user
	// directories (SessionScratchTreeBases). Resolve write-protects the
	// per-user directory of each base that lies inside a writable root, since
	// it holds every session's scratch and temp.
	TempBases []string

	// GoPath, GoModCache and GoCache are the go command's settings as configured
	// on this host, in the environment or with `go env -w` (see goEnvValue),
	// resolved once at session start. Empty means unset: Go's own default
	// applies, and goPathEntries holds GOPATH's. They grant nothing: they place
	// the overlaid Go cache roots and the ambient GOPATH the env floor keeps
	// behind the session scratch.
	GoPath     string
	GoModCache string
	GoCache    string

	// GoRoot is the GOROOT of the go command a spawned process runs, the
	// directory its compile, link and vet tools live in: a go invocation execs
	// them out of it. A toolchain kept outside the system read roots (under the
	// developer's home directory, where version managers install it) could not
	// run `go test` in restricted mode at all.
	//
	// READ-ONLY, and only consulted by restricted mode (the other modes' spawned
	// layer already reads everything but the denylist). Empty when no go is on
	// PATH or the toolchain's layout is not on disk; a session never fails to
	// start over it.
	GoRoot string

	// XDGCacheHome is $XDG_CACHE_HOME, which moves ~/.cache and with it Go's
	// default GOCACHE; empty when unset.
	XDGCacheHome string

	// NpmConfigCache and CargoHome are $npm_config_cache and $CARGO_HOME, which
	// move npm's and cargo's cache directories; empty when unset. Cargo keeps no
	// file for CARGO_HOME. npm also reads a `cache=` setting from its .npmrc
	// files; NpmrcCaches holds every absolute value this host's user and global
	// files set. The project file is read at resolution and per spawn, where the
	// session's package directory and the spawn environment are known, so an
	// overlay serves a cache moved only there (#4542).
	NpmConfigCache string
	CargoHome      string
	NpmrcCaches    []string

	// OverlayLowerOK reports whether bwrap can mount an unprivileged overlay
	// with a given directory as its lower on this host. Whether overlay is
	// supported at all is host-wide (OverlaySupported), but whether one mounts
	// depends on each lower directory's filesystem: a lower on an overlayfs
	// root, or a network mount, is refused with EINVAL, which would abort the
	// whole sandbox at every spawn (#4220). The probe runs a trivial namespaced
	// overlay mount per root, once per session. nil means "every root can be
	// overlaid": the host has no overlay support, or nothing supplied a probe
	// (tests, a hand-built HostFacts).
	OverlayLowerOK func(root string) bool

	// LoginHome is the login user's home directory from the user database
	// (`getpwuid`/`/etc/passwd`), which is what npm and cargo fall back to for
	// "~" when their environment carries no HOME (a clean EnvPolicyNone child).
	// Empty when it cannot be resolved. It can differ from Home, which is this
	// process's own HOME and which a deployment may override.
	LoginHome string

	// GoEnvFile is the go env file the probe read GoPath from ("" when none).
	// The env floor reads it again at each spawn whose go reads the same file,
	// since go reads it at every run.
	GoEnvFile string

	// KernelVersion is the best-effort `uname -r` string, informational only
	// (surfaced in the startup enforcement line, not used for decisions).
	KernelVersion string

	// BwrapRecheck is non-nil when the bwrap user-namespace check stayed
	// inconclusive after its retry. The resolver then selects bwrap with the
	// policy unconfirmed (ResolvedPolicy.Unconfirmed), and every spawn reruns
	// the check through it (Wrapper.Confirm) until one answers. A definitive
	// "no" at probe time never sets it: that host refuses at resolve time.
	BwrapRecheck *BackendRecheck
}

// BwrapAvailable reports that bwrap can serve as this host's backend: its
// user-namespace check passed, or it has not answered yet and no recheck has
// answered no. A recheck that answered no leaves the host without a backend,
// exactly as a probe that answered no.
func (h HostFacts) BwrapAvailable() bool {
	return h.BwrapCapable || h.BwrapRecheck != nil && h.BwrapRecheck.answered() != CheckFailed
}

// AddSessionCredentialDirs records the credential directories a session's
// configuration names: its MCP OAuth store root, masked beside any the
// environment carries, and the run directory its daemon registered in, which
// replaces the environment's. Empty means the session names none.
func (h *HostFacts) AddSessionCredentialDirs(mcpOAuthStoreRoot, runDir string) {
	if root := mcpauth.CleanStoreRoot(mcpOAuthStoreRoot); root != "" {
		// Clipped: facts are copied by value and share their backing array.
		h.EvenerSecretPaths = append(slices.Clip(h.EvenerSecretPaths), userdirs.CredentialPath{Path: root, Precreate: true})
	}
	if runDir != "" {
		if abs, err := filepath.Abs(runDir); err == nil {
			h.EvenerRunDir = abs
		}
	}
}

// CheckOutcome is what one host capability check established.
type CheckOutcome uint8

const (
	// CheckInconclusive means the check reached no answer: it timed out or the
	// host could not start it under load. Running it again may answer.
	CheckInconclusive CheckOutcome = iota
	// CheckPassed means the capability works.
	CheckPassed
	// CheckFailed means the host answered that the capability does not work.
	CheckFailed
)

// checkOutcome classifies a check subprocess's result. Only an exhausted time
// bound, a resource shortage at start or a sandbox that could not be checked this
// time is inconclusive; any other error is the host's answer, so a broken install
// still refuses rather than asking for retries that cannot help.
func checkOutcome(ctx context.Context, err error) CheckOutcome {
	refusal, refused := errors.AsType[*RefusalError](err)
	switch {
	case refused && refusal.Kind == RefusalUnconfirmed:
		return CheckInconclusive
	case err == nil:
		return CheckPassed
	case ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.ENOMEM):
		return CheckInconclusive
	default:
		return CheckFailed
	}
}

// BackendRecheck reruns a backend capability check that had not answered when
// the host was probed. Copies of HostFacts, and every policy resolved from
// them, share one recheck, so the first run that answers settles it for all of
// them, and an answer is kept for the life of the recheck.
type BackendRecheck struct {
	check func() CheckOutcome

	mu      sync.Mutex
	outcome CheckOutcome
	// running is non-nil while a run is in progress and is closed when it ends.
	running chan struct{}
}

// NewBackendRecheck returns a recheck that runs check until it answers.
func NewBackendRecheck(check func() CheckOutcome) *BackendRecheck {
	return &BackendRecheck{check: check}
}

// Outcome returns the answer once the check has given one. Otherwise it joins
// the run in progress, or starts one, and returns what that run established.
// Concurrent callers share one run. A caller whose ctx ends first stops
// waiting and gets CheckInconclusive; the run still finishes and records its
// answer for the next caller.
func (r *BackendRecheck) Outcome(ctx context.Context) CheckOutcome {
	r.mu.Lock()
	if r.outcome != CheckInconclusive {
		defer r.mu.Unlock()
		return r.outcome
	}
	running := r.running
	if running == nil {
		running = make(chan struct{})
		r.running = running
		go r.run(running)
	}
	r.mu.Unlock()
	select {
	case <-running:
		return r.answered()
	case <-ctx.Done():
		return CheckInconclusive
	}
}

func (r *BackendRecheck) run(done chan struct{}) {
	outcome := r.check()
	r.mu.Lock()
	r.outcome = outcome
	r.running = nil
	r.mu.Unlock()
	close(done)
}

// answered returns the outcome so far without running the check.
func (r *BackendRecheck) answered() CheckOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outcome
}

// SeatbeltAvailable reports whether the macOS Seatbelt backend is usable: it
// requires darwin AND a resolved sandbox-exec binary. Presence of sandbox-exec
// on a non-darwin OS never counts.
func (h HostFacts) SeatbeltAvailable() bool {
	return h.OS == "darwin" && h.SandboxExecPath != ""
}

// Prober produces HostFacts. Injecting it keeps the resolver's tests hermetic:
// sandboxtest.FakeProber returns canned facts, RealProber probes the live host.
type Prober interface {
	Probe() HostFacts
}

// RealProber probes the live host. Production sets CommandPATH to the PATH its
// spawned commands get. The private system field is an explicit
// command/filesystem boundary for deterministic package tests: a test injects a
// stub there, so the policy resolver and its tests never need a process-wide
// seam or a real bwrap installation.
type RealProber struct {
	system probeSystem

	// CommandPATH, when non-empty, is the PATH the caller's spawned commands
	// resolve their tools on. It differs from this process's own PATH when a
	// daemon started outside the login shell (launchd, systemd, a GUI app)
	// inherits one without the developer tool directories and replaces PATH
	// with the login shell's. The Go toolchain probe resolves go there, because
	// that is the go a spawned command runs. A caller whose spawned commands
	// inherit this process's PATH leaves it empty, which means exactly that.
	CommandPATH string
}

// probeSystem is the narrow host boundary needed for capability discovery. It
// intentionally owns every external read and command invocation, so the policy
// resolver and its deterministic tests never need a process-wide seam or a real
// bwrap installation.
type probeSystem interface {
	goos() string
	getenv(string) string
	environ() []string
	userHomeDir() (string, error)
	loginHomeDir() (string, error)
	lookPath(string) (string, error)
	nonDirectoryFile(string) bool
	userConfigDir() (string, error)
	readFile(string) ([]byte, error)
	run(context.Context, string, ...string) error
	combinedOutput(context.Context, string, ...string) ([]byte, error)
	output(context.Context, string, ...string) ([]byte, error)
}

type hostProbeSystem struct{}

func (hostProbeSystem) goos() string { return runtime.GOOS }

func (hostProbeSystem) getenv(name string) string { return os.Getenv(name) }

func (hostProbeSystem) environ() []string { return os.Environ() }

func (hostProbeSystem) userHomeDir() (string, error) { return userdirs.HomeDir() }

func (hostProbeSystem) loginHomeDir() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

func (hostProbeSystem) lookPath(name string) (string, error) { return exec.LookPath(name) }

func (hostProbeSystem) nonDirectoryFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func (hostProbeSystem) userConfigDir() (string, error) { return os.UserConfigDir() }

// goEnvFileLimit bounds the go env file the probe reads. `go env -w` writes a
// few lines; anything near this size is not one.
const goEnvFileLimit = 64 << 10

// readFile reads a small regular file. GOENV can name anything, and the probe
// runs before any sandbox exists, so a FIFO (which would block session start),
// a device such as /dev/zero (which never ends) or an oversized file is refused.
func (hostProbeSystem) readFile(path string) ([]byte, error) {
	f, err := openGoEnvFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readGoEnvFile(f, path)
}

// openGoEnvFile opens a go env file without blocking (a FIFO's open waits for
// a writer); readGoEnvFile then judges the descriptor itself, so a file
// swapped in after a path check cannot slip by.
func openGoEnvFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|openNonblock, 0)
}

// readGoEnvFile reads an opened go env file: a regular file of at most
// goEnvFileLimit bytes.
func readGoEnvFile(f *os.File, path string) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > goEnvFileLimit {
		return nil, fmt.Errorf("%s is not a regular file of at most %d bytes", path, goEnvFileLimit)
	}
	data, err := io.ReadAll(io.LimitReader(f, goEnvFileLimit+1))
	if err == nil && len(data) > goEnvFileLimit {
		err = fmt.Errorf("%s is larger than %d bytes", path, goEnvFileLimit)
	}
	return data, err
}

// run runs a bubblewrap probe through the handshake every sandboxed command goes
// through (Admit), so a host where evener cannot check a sandbox fails the probe.
func (hostProbeSystem) run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	argv, err := (&Wrapper{}).holdForAdmission(cmd, cmd.Args)
	if err != nil {
		return err
	}
	cmd.Args = argv
	if err := cmd.Start(); err != nil {
		_ = Admit(ctx, cmd)
		return err
	}
	admitErr := Admit(ctx, cmd)
	return cmp.Or(admitErr, cmd.Wait())
}

func (hostProbeSystem) combinedOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func (hostProbeSystem) output(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// probeCommandTimeout bounds each capability-probe subprocess.
var probeCommandTimeout = 3 * time.Second

// Probe gathers host capabilities. The bwrap capability and overlay probes are
// intentionally conservative here (presence + version); M3 hardens BwrapCapable
// into a real unprivileged-userns execution probe and adds true overlay
// detection. The Seatbelt/OS facts are exact.
func (p RealProber) Probe() HostFacts {
	system := p.system
	if system == nil {
		system = hostProbeSystem{}
	}
	system = commandPathSystem{probeSystem: system, commandPath: p.CommandPATH}
	return probeHost(system)
}

// commandPathSystem resolves go on the PATH spawned commands get. Only go is
// resolved this way: it is the one tool the probe must find exactly where a
// spawned command finds it. An empty command PATH is this process's own; a set
// one is the only one consulted, because a go it does not hold is not one a
// spawned command can run.
type commandPathSystem struct {
	probeSystem
	commandPath string
}

func (s commandPathSystem) lookPath(name string) (string, error) {
	if name != "go" || s.commandPath == "" {
		return s.probeSystem.lookPath(name)
	}
	for _, dir := range filepath.SplitList(s.commandPath) {
		// A relative entry would be resolved against this process's working
		// directory, which is not where a spawned command looks.
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path, nil
		}
	}
	return "", errors.New("go is not on the PATH spawned commands get")
}

func probeHost(system probeSystem) HostFacts {
	facts := HostFacts{
		OS:            system.goos(),
		KernelVersion: probeKernelVersion(system),
	}
	if home, err := system.userHomeDir(); err == nil {
		facts.Home = home
	}
	if login, err := system.loginHomeDir(); err == nil {
		facts.LoginHome = login
	}
	facts.GitGlobalConfigPaths = probeGitGlobalConfigPaths(system)
	facts.GitSystemConfigPaths = probeGitSystemConfigPaths(system)
	facts.GitCeilingDirs = parseGitCeilingDirs(system.getenv("GIT_CEILING_DIRECTORIES"))
	facts.EvenerConfigRoot = probeEvenerConfigRoot(system)
	facts.EvenerStateRoots = probeEvenerStateRoots(system)
	facts.TempBases = SessionScratchTreeBases()
	facts.EvenerSecretPaths = probeEvenerSecretPaths(system, facts.EvenerStateRoots, facts.EvenerConfigRoot)
	facts.AddSessionCredentialDirs(system.getenv(envvars.EVENERMCPOAuthStoreRoot.Name), system.getenv(envvars.EVENERRunDir.Name))
	facts.EvenerContentRoots = evenerContentRoots(facts.EvenerConfigRoot, system.getenv(envvars.EVENERNoUserSkills.Name) == "1")
	storeRoot := userdirs.PluginStore(facts.EvenerConfigRoot)
	facts.EvenerManagedContentRoots = userdirs.PluginContentDirs(storeRoot)
	facts.EvenerManagedContentClean = managedContentCleanAt(system, storeRoot)
	facts.GoPath = goEnvValue(system, envvars.GoPath.Name)
	facts.GoEnvFile = goEnvFile(system)
	facts.GoModCache = goEnvValue(system, envvars.GoModCache.Name)
	facts.GoCache = goEnvValue(system, envvars.GoCache.Name)
	facts.GoRoot = probeGoRoot(system)
	facts.XDGCacheHome = system.getenv(envvars.XDGCacheHome.Name)
	facts.NpmConfigCache = envValueFold(system.environ(), npmConfigCacheEnv)
	facts.CargoHome = system.getenv(envvars.CargoHome.Name)
	facts.NpmrcCaches = probeNpmrcCaches(system, facts.Home)

	if path, err := system.lookPath("bwrap"); err == nil {
		facts.BwrapPath = path
		outcome := bwrapUsernsCheck(system, path)
		if outcome == CheckInconclusive {
			outcome = bwrapUsernsCheck(system, path)
		}
		facts.BwrapCapable = outcome == CheckPassed
		if outcome == CheckInconclusive {
			facts.BwrapRecheck = NewBackendRecheck(func() CheckOutcome { return bwrapUsernsCheck(system, path) })
		}
		facts.OverlaySupported = bwrapSupportsOverlay(system, path)
		if facts.OverlaySupported {
			facts.OverlayLowerOK = memoizedOverlayLower(system, path)
		}
	}

	if facts.OS == "darwin" {
		const seatbelt = "/usr/bin/sandbox-exec"
		if system.nonDirectoryFile(seatbelt) {
			facts.SandboxExecPath = seatbelt
		}
		facts.DeveloperToolRoots = probeDeveloperToolRoots(system)
		facts.DeveloperToolBinDir = probeDeveloperToolBinDir(system)
	}

	return facts
}

// environLookup returns the last value assigned to name in environ and
// whether any assignment matched. fold selects the equality mode: npm reads
// its environment configuration through lowercased keys, so its names match
// case-insensitively (NPM_CONFIG_CACHE and npm_config_cache name the same
// setting), while the environment's own names match exactly. A later entry
// wins in either mode, as both npm's map and the process environment assign.
func environLookup(environ []string, name string, fold bool) (string, bool) {
	value, set := "", false
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if k == name || fold && strings.EqualFold(k, name) {
			value, set = v, true
		}
	}
	return value, set
}

// envValueFold returns the value of key in environ, matched case-insensitively
// for npm's lowercased configuration keys; an unset key reads as empty.
func envValueFold(environ []string, key string) string {
	value, _ := environLookup(environ, key, true)
	return value
}

// gitConfigGlobalEnv, gitConfigSystemEnv and gitConfigNoSystemEnv are git's own
// environment controls over which configuration files git reads, and
// gitConfigCountEnv counts the settings the environment itself carries
// (git-config(1), ENVIRONMENT). They are not Evener variables, so they live
// here rather than in envvars.
const (
	gitConfigGlobalEnv   = "GIT_CONFIG_GLOBAL"
	gitConfigSystemEnv   = "GIT_CONFIG_SYSTEM"
	gitConfigNoSystemEnv = "GIT_CONFIG_NOSYSTEM"
	gitConfigCountEnv    = "GIT_CONFIG_COUNT"
)

// probeNpmrcCaches returns the absolute `cache=` values npm resolves from the
// .npmrc files whose locations do not depend on a project: the user config
// ($npm_config_userconfig, else ~/.npmrc) and the global config
// ($npm_config_globalconfig, else $npm_config_prefix/etc/npmrc). npm reads a
// `cache=` setting in either, so a
// host that moves its cache only there would otherwise leave it outside every
// overlay root, read-only (#4542).
//
// npm's default global config lives beside its Node installation, which the
// probe cannot locate without running npm, so it is consulted only when the
// environment names it. An absent file contributes nothing; a relative
// filename cannot be located as npm will (it resolves against npm's own
// working directory), so it contributes nothing here and the spawn floor
// treats it as unknown. The cache value is judged absolute later.
func probeNpmrcCaches(system probeSystem, home string) []string {
	environ := system.environ()
	user := envValueFold(environ, npmConfigUserConfigEnv)
	if user == "" && home != "" {
		user = filepath.Join(home, ".npmrc")
	}
	global := envValueFold(environ, npmConfigGlobalConfigEnv)
	if global == "" {
		if prefix := envValueFold(environ, npmConfigPrefixEnv); prefix != "" {
			global = filepath.Join(prefix, "etc", "npmrc")
		}
	}
	var roots []string
	for _, path := range []string{user, global} {
		roots = append(roots, readNpmrcCacheRoots(system, path, home)...)
	}
	return roots
}

// readNpmrcCacheRoots reads the absolute `cache=` values in the .npmrc at
// path. The probe's bounded, non-blocking read refuses a FIFO, a device or an
// oversized file, so a hostile file costs only its setting (#4542).
func readNpmrcCacheRoots(system probeSystem, path, home string) []string {
	lookup := npmrcEnvLookup(system.environ())
	resolved, readable, _ := npmConfigFilePath(path, lookup, home)
	if !readable {
		return nil
	}
	data, err := system.readFile(resolved)
	if err != nil {
		return nil
	}
	roots, _ := parseNpmrcCacheRoots(data, lookup, home)
	return roots
}

// readProjectNpmrcCacheRoots reads the worktree's .npmrc. It is untrusted
// repository content, so a final-component symlink is refused (O_NOFOLLOW) and
// a cache it names is served only where it is already a directory: resolution
// must never create a host directory on repository say-so.
func readProjectNpmrcCacheRoots(path string, lookup func(string) string, home string) []string {
	var roots []string
	values, _ := readProjectNpmrc(path, lookup, home)
	for _, root := range values {
		if fi, err := os.Stat(root); err == nil && fi.IsDir() {
			roots = append(roots, root)
		}
	}
	return roots
}

// readProjectNpmrcCacheValue returns the last cache value from the project
// file, whether or not that directory exists. A file a mask replaces is
// unknown, not absent: bubblewrap shows the spawn an empty file there, so npm
// falls through to defaults the floor may not serve.
func readProjectNpmrcCacheValue(path string, lookup func(string) string, home string, policy ResolvedPolicy) (string, bool) {
	if fileMaskedAlongPath(policy, path) {
		return "", false
	}
	values, ok := readProjectNpmrc(path, lookup, home)
	if !ok {
		return "", false
	}
	if len(values) == 0 {
		return "", true
	}
	return values[len(values)-1], true
}

// readProjectNpmrc parses the cache values of the project .npmrc at path. An
// absent file is (nil, true): npm falls through to its user/global config. A
// file that exists but cannot be read safely — a final-component symlink, a
// device, an unreadable or oversized file — or whose path cannot be located as
// npm will is (nil, false): npm may still read a cache from it, so the caller
// must not treat it as absent.
func readProjectNpmrc(path string, lookup func(string) string, home string) ([]string, bool) {
	readable, absent := projectNpmrcFileState(path)
	if !readable {
		return nil, absent
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openNonblock|openNoFollow, 0)
	if err != nil {
		return nil, os.IsNotExist(err)
	}
	defer func() { _ = f.Close() }()
	data, err := readGoEnvFile(f, path)
	if err != nil {
		return nil, false
	}
	return parseNpmrcCacheRoots(data, lookup, home)
}

// npmrcHostLookup expands a project .npmrc value from host facts, for
// resolution, which reads no process environment.
func npmrcHostLookup(host HostFacts) func(string) string {
	return func(name string) string {
		switch name {
		case envvars.Home.Name:
			return host.Home
		case envvars.XDGCacheHome.Name:
			return host.XDGCacheHome
		}
		return ""
	}
}

// readNpmrcCacheRootsEnv reads a user or global .npmrc for a spawn, expanding
// ${NAME} from the spawn's own environment and ~ from home. Unlike a project
// file it is host configuration, so symlinks are followed and the bounded
// non-blocking reader still refuses a FIFO, device, or oversized file. ok is
// false when the effective cache cannot be resolved safely: a refusal, a
// nonempty relative filename (npm resolves it against its own working
// directory), an unresolvable ~, or a file the spawn cannot see (a mask, or
// bwrap's private /tmp and /dev). npm may still read a cache from the file, so
// it is unknown, not absent.
func readNpmrcCacheRootsEnv(path string, lookup func(string) string, home string, policy ResolvedPolicy) ([]string, bool) {
	resolved, readable, absent := npmConfigFilePath(path, lookup, home)
	if !readable {
		return nil, absent
	}
	if npmConfigFileHidden(policy, resolved) {
		return nil, false
	}
	f, err := openGoEnvFile(resolved)
	if err != nil {
		return nil, os.IsNotExist(err)
	}
	defer func() { _ = f.Close() }()
	data, err := readGoEnvFile(f, resolved)
	if err != nil {
		return nil, false
	}
	return parseNpmrcCacheRoots(data, lookup, home)
}

// npmConfigFilePath resolves a configured npm config filename the way npm
// does: ${NAME} from lookup and a leading ~ from home. Empty is absent; a
// nonempty path that remains relative after expansion, or a ~ it cannot
// resolve, is unknown.
func npmConfigFilePath(path string, lookup func(string) string, home string) (resolved string, readable, absent bool) {
	if path == "" {
		return "", false, true
	}
	path = expandNpmrcVars(path, lookup)
	path, ok := expandNpmCacheHome(path, home)
	if !ok || !filepath.IsAbs(path) {
		return "", false, false
	}
	return path, true, false
}

// projectNpmrcFileState classifies the project config path, which the floor
// constructs from the working directory rather than reading from npm's
// configuration. Empty is absent; a nonempty relative name is unknown.
func projectNpmrcFileState(path string) (readable, absent bool) {
	switch {
	case path == "":
		return false, true
	case !filepath.IsAbs(path):
		return false, false
	default:
		return true, false
	}
}

// npmrcEnvLookup expands npm's ${NAME} references from the probe's environment.
func npmrcEnvLookup(environ []string) func(string) string {
	return func(name string) string { return envValueFold(environ, name) }
}

// parseNpmrcCacheRoots returns the absolute values of `cache=` lines in an npm
// config file, with npm's ${NAME} references expanded by lookup and a leading ~
// expanded from home (falling back to lookup's HOME). npm's file format is
// INI-like: blank lines, `#`/`;` comments and `[section]` headers carry no
// setting, and a quoted value is unquoted. Only an absolute value names a
// stable directory; a relative one resolves against npm's own working
// directory, which is not the overlay's. ok is false when the last value is
// relative or a ~ value cannot be resolved to an absolute home: npm may still
// write the cache it names, so the effective cache is unknown.
func parseNpmrcCacheRoots(data []byte, lookup func(string) string, home string) ([]string, bool) {
	var roots []string
	known := true
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "cache") {
			continue
		}
		value = expandNpmrcVars(stripNpmrcComment(value), lookup)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		// npm expands a leading ~ from its own home; a value it would resolve to
		// an absolute cache must be judged there, not dropped as relative. Only
		// the last value in the file is effective, so knownness rides that line.
		tildeHome := home
		if tildeHome == "" {
			tildeHome = lookup(envvars.Home.Name)
		}
		expanded, resolvable := expandNpmCacheHome(value, tildeHome)
		if !resolvable {
			known = false
			continue
		}
		value = expanded
		known = filepath.IsAbs(value)
		if known {
			roots = append(roots, value)
		}
	}
	return roots, known
}

// expandNpmCacheHome expands npm's leading ~ in a cache value from home. ok is
// false when the value is ~-rooted and home is not absolute: npm resolves it
// from a home the floor cannot locate, so the effective cache is unknown.
func expandNpmCacheHome(value, home string) (string, bool) {
	if value != "~" && !strings.HasPrefix(value, "~/") {
		return value, true
	}
	if !filepath.IsAbs(home) {
		return "", false
	}
	if value == "~" {
		return home, true
	}
	return filepath.Join(home, strings.TrimPrefix(value, "~/")), true
}

// stripNpmrcComment removes npm's INI inline comment from value: an unquoted
// '#' or ';' at the start or after whitespace ends the value. A quoted value
// runs to its closing quote, so a '#' inside it is data.
func stripNpmrcComment(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return value
	}
	if quote := value[0]; quote == '"' || quote == '\'' {
		for i := 1; i < len(value); i++ {
			if value[i] == '\\' {
				i++
				continue
			}
			if value[i] == quote {
				return value[:i+1]
			}
		}
		return value
	}
	for i := 0; i < len(value); i++ {
		if (value[i] == '#' || value[i] == ';') && (i == 0 || value[i-1] == ' ' || value[i-1] == '\t') {
			return strings.TrimSpace(value[:i])
		}
	}
	return value
}

// expandNpmrcVars replaces npm's ${NAME} references with lookup(NAME). An
// unknown name expands to nothing, so the value is then relative or empty and
// contributes no root.
func expandNpmrcVars(value string, lookup func(string) string) string {
	if !strings.Contains(value, "${") {
		return value
	}
	var out strings.Builder
	for {
		start := strings.Index(value, "${")
		if start < 0 {
			out.WriteString(value)
			return out.String()
		}
		out.WriteString(value[:start])
		rest := value[start+2:]
		name, after, ok := strings.Cut(rest, "}")
		if !ok {
			out.WriteString(value[start:])
			return out.String()
		}
		out.WriteString(lookup(name))
		value = after
	}
}

// probeGitGlobalConfigPaths returns the user's global git config files that
// exist on this host, in git's own precedence order (git-config(1), FILES):
// $XDG_CONFIG_HOME/git/config first, then ~/.gitconfig. git reads BOTH when both
// exist, so both are probed rather than the first hit.
//
// A $GIT_CONFIG_GLOBAL that is SET replaces both FILES, matching git's own
// precedence. Only an absolute path to an existing non-directory file is
// admitted; an empty value, a relative path, or a path that names nothing git
// can read names no config git reads (git resolves a relative value against the
// process's working directory and ignores an unreadable global file), so
// granting the default files instead would over-grant files git never opens.
//
// $XDG_CONFIG_HOME defaults to the home directory's .config when unset or empty. A NON-ABSOLUTE
// XDG_CONFIG_HOME is ignored entirely: git would resolve it against the process's
// working directory, which is not a stable file to grant, and guessing would emit
// a root for a file git never reads.
//
// A candidate is admitted only when it names an existing non-DIRECTORY file (the
// stat follows symlinks, so a dotfile-managed config that is a link to a real
// file counts and a broken link does not) — a host with no global config
// contributes nothing and still starts a session.
//
// The paths are kept in the LITERAL spelling git uses, not symlink-resolved: the
// backends grant a root under both its literal and its canonical name, and the
// literal one is the name git actually opens.
func probeGitGlobalConfigPaths(system probeSystem) []string {
	if override, set := environValue(system.environ(), gitConfigGlobalEnv); set {
		return gitConfigFileOverride(override, system)
	}
	home, err := system.userHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil
	}
	var candidates []string
	xdg := strings.TrimSpace(system.getenv(envvars.XDGConfigHome.Name))
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	if filepath.IsAbs(xdg) {
		candidates = append(candidates, filepath.Join(xdg, "git", "config"))
	}
	candidates = append(candidates, filepath.Join(home, ".gitconfig"))

	var out []string
	for _, c := range candidates {
		if system.nonDirectoryFile(c) && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// probeGitSystemConfigPaths returns the system git config file git reads when
// $GIT_CONFIG_SYSTEM overrides the built-in /etc/gitconfig location. The
// built-in location already lies under /etc, a restricted-mode system read
// root, so only an override needs a grant. $GIT_CONFIG_NOSYSTEM disables the
// system config entirely; see gitConfigNoSystem for its spellings.
func probeGitSystemConfigPaths(system probeSystem) []string {
	files := gitConfigFileOverride(system.getenv(gitConfigSystemEnv), system)
	if len(files) == 0 || gitConfigNoSystem(system.getenv(gitConfigNoSystemEnv)) {
		return nil
	}
	return files
}

// gitConfigFileOverride returns the one config file an environment override
// names, or nil when the value names nothing git reads as a config file. The
// file admitted is the file granted: the value must be absolute, free of ".."
// components (a ".." after a symlink resolves to a different object than
// filepath.Clean reports, and the cleaned spelling is the grant), and name an
// existing non-directory file. An override naming the null device contributes
// nothing: every sandbox already provides /dev/null, and on Linux a read root
// there would be bound before --dev and shadowed, which admission rejects.
func gitConfigFileOverride(value string, system probeSystem) []string {
	if value == "" {
		return nil
	}
	cleaned := filepath.Clean(value)
	if !filepath.IsAbs(cleaned) || hasParentComponent(value) || cleaned == os.DevNull || !system.nonDirectoryFile(cleaned) {
		return nil
	}
	return []string{cleaned}
}

// hasParentComponent reports whether p has a ".." path component.
func hasParentComponent(p string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(p), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// environValue returns the last value assigned to name and whether it is present
// at all, so an explicitly empty variable is distinguishable from an unset one.
func environValue(environ []string, name string) (string, bool) {
	return environLookup(environ, name, false)
}

// parseGitCeilingDirs parses GIT_CEILING_DIRECTORIES for the workspace search:
// absolute directories only, relative entries ignored as git ignores them. Each
// is resolved so the walk compares it against the same spelling
// ClassifyWorkspace uses.
func parseGitCeilingDirs(value string) []string {
	if value == "" {
		return nil
	}
	var dirs []string
	for dir := range strings.SplitSeq(value, string(os.PathListSeparator)) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		dirs = append(dirs, identifier.ResolveClean(dir))
	}
	return dirs
}

// gitConfigNoSystem reports whether $GIT_CONFIG_NOSYSTEM tells git to skip the
// system config. It follows git's boolean spelling: true/yes/on in any case and
// a base-prefixed integer (0 and the empty value are false). A value git
// rejects as a boolean is treated as true here because git refuses to run and
// never reads the system file, so a grant for it would be dead weight.
func gitConfigNoSystem(v string) bool {
	switch strings.ToLower(v) {
	case "true", "yes", "on":
		return true
	case "false", "no", "off", "":
		return false
	}
	if n, err := strconv.ParseInt(strings.TrimLeft(v, " \t\r\n"), 0, 64); err == nil {
		return n != 0
	}
	return true
}

// evenerContentRoots returns the plugin store's installed plugin files and the
// user skills directory under Evener's config root, or nothing when the root is
// unresolved. The store's metadata, which records marketplace URLs that may
// carry tokens, is left out.
//
// noUserSkills (EVENER_NO_USER_SKILLS=1) leaves the user skills directory out,
// since such a session loads none. Installed plugins stay: their hooks still
// run, and the variable is the eval harness's way to keep the skill catalog
// independent of the operator, not an access boundary (envvars marks it
// Tooling); a readable plugin file adds nothing to the catalog.
func evenerContentRoots(root string, noUserSkills bool) []string {
	if root == "" {
		return nil
	}
	roots := userdirs.PluginContentDirs(userdirs.PluginStore(root))
	if !noUserSkills {
		roots = append(roots, userdirs.UserSkills(root))
	}
	return roots
}

// managedContentStoreFormat is the store-level completion assertion written by
// the plugin store. Its file name and version are part of the sandbox contract
// so a policy can retire the managed walk without importing the store package.
const (
	storeFormatFileName  = "store-format.json"
	storeFormatVersion   = 1
	storeFormatCleanWord = "clean"
)

func managedContentCleanAt(system probeSystem, storeRoot string) bool {
	if storeRoot == "" {
		return false
	}
	data, err := system.readFile(filepath.Join(storeRoot, storeFormatFileName))
	if err != nil {
		return false
	}
	var state struct {
		Version        int    `json:"version"`
		ManagedContent string `json:"managed_content"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return false
	}
	return state.Version == storeFormatVersion && state.ManagedContent == storeFormatCleanWord
}

// goEnvValue returns a go command setting as configured on this host, with the
// go command's own precedence: the environment, then the user's go env file,
// which is what `go env -w` writes. $GOENV names that file, GOENV=off disables
// it, and otherwise it is <user config dir>/go/env; like the go command, a later
// line overrides an earlier one. It returns "" for an unset setting.
//
// The line handling deliberately matches cmd/go/internal/cfg.readEnvFile: a
// line is split at its first "=" with no trimming, quote or "\r" stripping, and
// comment or blank lines never match a name. Normalizing more than go does
// would make the sandbox disagree with the go command it serves.
//
// It reads the file rather than running `go env`: host facts feed Resolve, so a
// `go env` here would run before any sandbox exists, executing whichever go is
// first on PATH, and any toolchain it switches to and downloads, unconfined.
func goEnvValue(system probeSystem, name string) string {
	if value := system.getenv(name); value != "" {
		return value
	}
	return goEnvFileSettings(system)[name]
}

// goEnvFileSettings returns the GOPATH, GOMODCACHE and GOCACHE lines of the go
// env file alone, parsed as goEnvValue describes (nil when there is no file).
func goEnvFileSettings(system probeSystem) map[string]string {
	file := goEnvFile(system)
	if file == "" {
		return nil
	}
	settings, err := readGoEnvFileSettings(system, file)
	if err != nil {
		return nil
	}
	return settings
}

// readGoEnvFileSettings reads the GOPATH, GOMODCACHE and GOCACHE lines of the go
// env file at path, through the probe's bounded, non-blocking read.
func readGoEnvFileSettings(system probeSystem, path string) (map[string]string, error) {
	data, err := system.readFile(path)
	if err != nil {
		return nil, err
	}
	return parseGoEnvSettings(data), nil
}

// parseGoEnvSettings returns the Go cache settings a go env file's contents
// set.
func parseGoEnvSettings(data []byte) map[string]string {
	settings := map[string]string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		key, val, ok := strings.Cut(line, "=")
		if ok && (key == envvars.GoPath.Name || key == envvars.GoModCache.Name || key == envvars.GoCache.Name) {
			settings[key] = val
		}
	}
	return settings
}

// goEnvFile returns the go env file the go command reads: $GOENV, or
// <user config dir>/go/env, or "" when GOENV=off or the directory is unknown.
func goEnvFile(system probeSystem) string {
	file := system.getenv(envvars.GoEnv.Name)
	switch file {
	case "off":
		return ""
	case "":
		dir, err := system.userConfigDir()
		if err != nil || dir == "" {
			return ""
		}
		file = filepath.Join(dir, "go", "env")
	}
	return file
}

// probeGoRoot returns the GOROOT of the go command a spawned process runs: ""
// when no go is on PATH or its toolchain layout is not on disk. Nothing is
// executed: PATH may name a program a project supplies, and the probe runs
// before any sandbox exists. PATH often names a link from another bin directory
// (Homebrew's, ~/.local/bin), so the toolchain is where the link ends. A
// version manager's shim is a program of its own and is not followed.
func probeGoRoot(system probeSystem) string {
	goBin, err := system.lookPath("go")
	if err != nil {
		return ""
	}
	bin, err := filepath.EvalSymlinks(goBin)
	if err != nil || filepath.Base(bin) != "go" || filepath.Base(filepath.Dir(bin)) != "bin" {
		return ""
	}
	// The tools the binary runs live in its toolchain. A wrapper script named
	// go in some other bin directory has none, and granting that directory would
	// expose whatever else is kept beside it.
	root := filepath.Dir(filepath.Dir(bin))
	if !hasToolchainTools(system, root) {
		return ""
	}
	return CanonicalDir(root)
}

// hasToolchainTools reports whether the toolchain at root holds the compiler
// this host can run. macOS runs a toolchain of either architecture (Rosetta),
// so on darwin both tool directories count.
func hasToolchainTools(system probeSystem, root string) bool {
	goos := system.goos()
	archs := []string{runtime.GOARCH}
	if goos == "darwin" {
		archs = []string{"arm64", "amd64"}
	}
	for _, arch := range archs {
		if system.nonDirectoryFile(filepath.Join(root, "pkg", "tool", goos+"_"+arch, "compile")) {
			return true
		}
	}
	return false
}

// goPathEntries returns the GOPATH entries the go command uses on this host: the
// absolute entries of the configured GOPATH (it refuses relative ones), else
// Go's $HOME/go default, or none without an absolute home.
func goPathEntries(host HostFacts) []string {
	var entries []string
	for _, entry := range filepath.SplitList(host.GoPath) {
		if filepath.IsAbs(entry) {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 && filepath.IsAbs(host.Home) {
		entries = []string{filepath.Join(host.Home, "go")}
	}
	return entries
}

// probeEvenerConfigRoot returns Evener's config root as Evener resolves it
// (userdirs.ConfigRoot): an absolute $XDG_CONFIG_HOME/evener, else
// ~/.config/evener, so the mask covers the directory it really uses. "" when
// it cannot be resolved.
func probeEvenerConfigRoot(system probeSystem) string {
	return userdirs.ConfigRoot(system.getenv(envvars.XDGConfigHome.Name), system.userHomeDir)
}

// probeEvenerStateRoots lists the state roots this environment names: Evener's
// own as Evener resolves it (userdirs.StateRoot), then the hub's when it passed
// one.
func probeEvenerStateRoots(system probeSystem) []string {
	stateRoot, _ := userdirs.StateRoot(system.getenv(envvars.XDGStateHome.Name), system.userHomeDir)
	return appendNonEmpty(appendNonEmpty(nil, stateRoot), system.getenv(envvars.EVENERHubStateRoot.Name))
}

// probeEvenerSecretPaths lists Evener's credential paths under each of
// stateRoots and configRoot, the way Evener resolves them.
func probeEvenerSecretPaths(system probeSystem, stateRoots []string, configRoot string) []userdirs.CredentialPath {
	// An empty variable reads as unset here: either way credentials.toml falls
	// back to the config root, which is masked whole.
	lookup := func(name string) (string, bool) {
		v := system.getenv(name)
		return v, v != ""
	}
	var out []userdirs.CredentialPath
	for _, root := range stateRoots {
		out = append(out, userdirs.StateCredentialPaths(root)...)
	}
	return append(out, userdirs.ProviderCredentialPaths(lookup, configRoot)...)
}

// commandLineToolsRoot is the fixed location the standalone Xcode Command Line
// Tools install to. It is probed in ADDITION to the active developer directory:
// a Mac can have both, `xcode-select -p` names only one, and the shims fall back
// to the other.
const commandLineToolsRoot = "/Library/Developer/CommandLineTools"

// xcodeSelectPath is the absolute path of the tool that reports the active
// developer directory. It is spelled absolutely on purpose — resolving it
// through PATH would let a hijacked PATH entry choose which directory the
// sandbox grants.
const xcodeSelectPath = "/usr/bin/xcode-select"

// probeDeveloperToolRoots returns the developer-toolchain directories present on
// this Mac: the active developer directory plus the standalone Command Line
// Tools root. Each is admitted only if it resolves to an existing DIRECTORY, so
// a host with neither installed (or with xcode-select unconfigured) contributes
// nothing and still starts a session.
func probeDeveloperToolRoots(system probeSystem) []string {
	var out []string
	add := func(p string) {
		if d := CanonicalDir(p); d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	add(enclosingAppBundle(activeDeveloperDir(system)))
	add(commandLineToolsRoot)
	return out
}

// probeDeveloperToolBinDir returns the active developer directory's bin
// directory — where the real tools the /usr/bin shims exec actually live — or ""
// when no toolchain is active or the directory is absent. It deliberately does
// NOT widen to the enclosing app bundle the way the read grant does: this value
// goes on PATH, and only the directory holding the executables belongs there.
func probeDeveloperToolBinDir(system probeSystem) string {
	dev := activeDeveloperDir(system)
	if dev == "" {
		return ""
	}
	return CanonicalDir(filepath.Join(dev, "usr", "bin"))
}

// enclosingAppBundle widens a developer directory inside an application bundle
// to the BUNDLE root, and returns any other path unchanged.
//
// The active developer directory of an Xcode install is
// /Applications/Xcode.app/Contents/Developer, but its tools reach outside that
// subtree into sibling bundle directories: xcodebuild dyld-loads
// Contents/SharedFrameworks/*.framework and xcrun stats Contents/Info.plist.
// Granted the developer directory alone, `git --version` still dies with
// "Library not loaded: @rpath/DVTSystemPrerequisites.framework" and "couldn't
// stat Xcode's Info.plist". The bundle is the unit the toolchain is installed
// and versioned as, and is what the 2026-08-06 ruling names.
func enclosingAppBundle(dir string) string {
	for p := filepath.Clean(dir); p != "/" && p != "." && p != ""; p = filepath.Dir(p) {
		if strings.HasSuffix(p, ".app") {
			return p
		}
	}
	return dir
}

// activeDeveloperDir returns `xcode-select -p`, or "" when the tool is missing,
// fails, or reports nothing (no toolchain selected).
func activeDeveloperDir(system probeSystem) string {
	ctx, cancel := context.WithTimeout(context.Background(), probeCommandTimeout)
	defer cancel()
	out, err := system.output(ctx, xcodeSelectPath, "-p")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(trimTrailingNewline(out)))
}

// bwrapUsernsCheck reports whether the resolved bwrap binary can actually create
// the namespaces our confinement needs on THIS host. Presence + `--version` is
// not enough: a host with apparmor_restrict_unprivileged_userns=1 (Ubuntu 24.04)
// ships a runnable bwrap that cannot create an unprivileged user namespace, so it
// would `--version` fine yet fail every real sandbox. This runs a trivial fully
// namespaced sandbox (`true`), held and checked as every sandboxed command is, and
// passes only if it exits 0 — the exact capability the kernel wrapper relies on. Fail-closed: any answer other than
// a pass is "not capable", and a run that reached no answer is inconclusive,
// which never lets a command run until a later run passes (BwrapRecheck).
func bwrapUsernsCheck(system probeSystem, path string) CheckOutcome {
	ctx, cancel := context.WithTimeout(context.Background(), probeCommandTimeout)
	defer cancel()
	args := bwrapProbeArgs(path)
	return checkOutcome(ctx, system.run(ctx, args[0], args[1:]...))
}

// bwrapProbeArgs is the full argv (binary included) the capability probe runs. It
// mirrors the exact flag set Wrap emits — including the version-gated --new-session
// (hardening base) and --argv0 (bwrap 0.9.0+) — so a host whose bwrap predates
// those flags fails the probe here rather than passing it and then aborting every
// real spawn with "unknown option". --argv0 takes an argument, placed (like Wrap)
// immediately before the "--" that precedes the real command.
//
// --as-pid-1 is the one flag the probe adds that Wrap does not emit. It is the
// probe's alone because the probe's command (`true`) creates no children, so the
// PID-1 reaper bwrap installs for --unshare-pid has nothing to reap. bwrap forks
// that reaper as its own child and reports its status through a pipe without ever
// calling wait for it, so the reaper is abandoned and only init (or a subreaper)
// reaps it. A real spawn keeps the reaper, because a confined session does create
// descendant processes and something in the namespace must reap them.
//
// It cannot raise the minimum bwrap: the probe already requires --argv0, which
// arrived in bwrap 0.9.0, and every bwrap that has --argv0 accepts --as-pid-1
// (both are in 0.9.0's help). A host whose bwrap fails on --as-pid-1 has already
// failed on --argv0.
func bwrapProbeArgs(path string) []string {
	return []string{
		path,
		"--unshare-user", "--unshare-pid", "--die-with-parent", "--new-session", "--as-pid-1",
		"--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev",
		"--argv0", "true",
		"--", "true",
	}
}

// bwrapSupportsOverlay reports whether this bwrap build was compiled with overlay
// support (`--overlay-src`/`--tmp-overlay`). Only affects cache strategy: when
// false, cache roots degrade to the session-private redirect (never persistent-
// writable). bubblewrap 0.9.0 built without overlay omits the option from --help.
func bwrapSupportsOverlay(system probeSystem, path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeCommandTimeout)
	defer cancel()
	out, err := system.combinedOutput(ctx, path, "--help")
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "--overlay-src")
}

// bwrapOverlayLowerWorks reports whether bwrap can mount an unprivileged overlay
// whose lower is root on THIS host, by running a trivial namespaced sandbox with
// the exact flag pair buildBwrapArgv emits and reporting success only if it exits
// 0. The lower's filesystem, not the bwrap build, decides: an unprivileged
// overlay over a lower on an overlayfs root (the reported container case) or a
// network mount fails EINVAL. Fail-closed: any error is "cannot overlay", so the
// root degrades rather than aborting every spawn.
func bwrapOverlayLowerWorks(system probeSystem, path, root string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeCommandTimeout)
	defer cancel()
	args := bwrapOverlayProbeArgs(path, root)
	return system.run(ctx, args[0], args[1:]...) == nil
}

// memoizedOverlayLower returns bwrapOverlayLowerWorks, remembering each root's
// verdict so the probe runs once per root per session. A cache root can be
// retargeted under a session (a symlinked parent moved onto another filesystem),
// so a verdict is keyed by the root's RESOLVED location, not its spelling: a
// retarget is a new key and is probed again.
//
// A root that is not a directory is never remembered: it is not overlaid now,
// and remembering that would keep it unserved for good once its storage appears
// (its caller judges it afresh, servableCacheRoot).
//
// Accepted residual, and inherent to the issue's once-per-session shape: a
// DIFFERENT filesystem mounted over the same path (not through a link) keeps the
// key, so its verdict stands for the session. A user who remounts a cache root's
// storage mid-session gets the next session's judgment.
//
// The probe is asked from more than one spawn site, so the memo is
// mutex-guarded; the lock is released while the subprocess runs, so concurrent
// spawns do not queue behind it (a root probed twice concurrently stores the
// same answer). The closure is shared by every copy of the HostFacts it was
// built into.
func memoizedOverlayLower(system probeSystem, path string) func(root string) bool {
	var mu sync.Mutex
	seen := map[string]bool{}
	return func(root string) bool {
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			return bwrapOverlayLowerWorks(system, path, root)
		}
		key := resolveExistingPrefix(root)
		mu.Lock()
		over, found := seen[key]
		mu.Unlock()
		if found {
			return over
		}
		over = bwrapOverlayLowerWorks(system, path, root)
		mu.Lock()
		seen[key] = over
		mu.Unlock()
		return over
	}
}

// bwrapOverlayProbeArgs is the argv the per-root overlay probe runs: the same
// namespaced base as the capability probe (bwrapProbeArgs — --unshare-user, a
// --ro-bind / / that makes the mount target exist, --proc, --dev, …), plus the
// overlay flag pair buildBwrapArgv emits, placed immediately before the "--".
func bwrapOverlayProbeArgs(path, root string) []string {
	args := bwrapProbeArgs(path)
	return slices.Insert(args, slices.Index(args, "--"), overlayFlags(root, root)...)
}

// probeKernelVersion returns `uname -r` best-effort, or "" if unavailable.
func probeKernelVersion(system probeSystem) string {
	ctx, cancel := context.WithTimeout(context.Background(), probeCommandTimeout)
	defer cancel()
	out, err := system.output(ctx, "uname", "-r")
	if err != nil {
		return ""
	}
	return string(trimTrailingNewline(out))
}

func trimTrailingNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
)

// SessionDirs are the directories a session's commands and file tools share, each
// "" when it has none.
type SessionDirs struct {
	Scratch string // the child's EVENER_SCRATCH_DIR
	Tmp     string // the child's TMPDIR
}

// List returns the directories there are. A blank one is left out, so it never
// becomes an empty grant root.
func (d SessionDirs) List() []string { return appendNonEmpty(appendNonEmpty(nil, d.Scratch), d.Tmp) }

// Wrapper turns a spawned command's argv into a kernel-wrapped argv that
// confines the command — and every descendant it forks — to a ResolvedPolicy's
// boundary. It is built once per sandboxed session from the resolved policy, the
// probed backend binary, and the session's scratch and temp directories, then
// carried on the execution environment and threaded to the MCP-stdio and hook spawn sites
// (which do not flow through execenv). A nil *Wrapper means no kernel confinement
// — exactly today's behavior, so a non-sandboxed spawn is byte-identical to
// before.
//
// It drives the bwrap backend on Linux (Wrap prepends the bubblewrap flags) and
// the Seatbelt backend on macOS (Wrap prepends sandbox-exec + the generated
// SBPL); the backend is chosen by the resolver and recorded on the policy.
type Wrapper struct {
	policy     ResolvedPolicy
	binaryPath string // absolute backend binary, resolved outside cwd (PATH-injection defense)
	dirs       SessionDirs
	refusal    error // when set, every command is refused with it (RefusingWrapper)
}

// RefusingWrapper returns a wrapper that confines nothing and refuses every
// command with err: the wrapper of an environment whose sandbox could not be
// derived, so a hook or server spawned there never runs unconfined.
func RefusingWrapper(err error) *Wrapper { return &Wrapper{refusal: err} }

var wrapSeatbelt = seatbeltWrap

// NewWrapper builds a kernel wrapper for policy using the backend binary at
// binaryPath and the session's scratch and temp directories. It refuses a
// backend that imposes no containment (BackendNone) and a non-absolute binary path: a
// cwd-relative sandbox binary is a PATH-injection vector — a spawned command
// could drop a fake "bwrap"/"sandbox-exec" beside the worktree and neuter the
// sandbox. The caller resolves the binary via HostFacts.BwrapPath /
// HostFacts.SandboxExecPath (both absolute). The Seatbelt Wrap path additionally
// hard-codes /usr/bin/sandbox-exec regardless of binaryPath, so a bogus stored
// path can never redirect the exec. It refuses session directories strictly inside
// a root the policy can write (CheckSessionDir).
func NewWrapper(policy ResolvedPolicy, binaryPath string, dirs SessionDirs) (*Wrapper, error) {
	switch policy.Backend {
	case BackendBwrap, BackendSeatbelt:
	default:
		return nil, fmt.Errorf("sandbox: kernel wrapper requires an enforcing backend (bwrap or seatbelt), got %s", policy.Backend)
	}
	if !filepath.IsAbs(binaryPath) {
		return nil, fmt.Errorf("sandbox: backend binary path %q must be an absolute path (cwd-relative sandbox binaries are a PATH-injection vector)", binaryPath)
	}
	for _, dir := range dirs.List() {
		if err := policy.CheckSessionDir(dir); err != nil {
			return nil, err
		}
	}
	// The session's directories are canonicalized once, here: the backends
	// bind them by this path and the spawn check opens them without following
	// links.
	dirs = SessionDirs{Scratch: canonicalSessionDir(dirs.Scratch), Tmp: canonicalSessionDir(dirs.Tmp)}
	if policy.Backend == BackendBwrap {
		// The session's directories are allocated after Resolve, so a cache root
		// sharing storage with one (scratch kept under ~/.cache) is dropped
		// here, by the same rule Resolve applies to persistent write roots.
		policy.CacheRoots = dropCacheRootsSharingWriteRoots(slices.Clone(policy.CacheRoots), dirs.List())
		policy = prepareCacheRoots(policy)
	}
	w := &Wrapper{policy: policy, binaryPath: binaryPath, dirs: dirs}
	// Checked once now, every protected name included, so a workspace where one
	// already sits behind a link refuses at session start, and its missing git
	// surfaces exist before the first spawn.
	if err := w.checkSpawn(policy.protectedNames()); err != nil {
		return nil, err
	}
	return w, nil
}

// canonicalSessionDir resolves a session directory, or where creating it would
// put it, through its symlinks.
func canonicalSessionDir(dir string) string {
	if dir == "" {
		return ""
	}
	return resolvedPlace(dir)
}

// prepareCacheRoots creates, empty, each overlaid cache root that does not exist
// yet. Such a root has no lower to overlay and a mount target bwrap cannot create
// in the read-only tree, so it would stay read-only while GOCACHE or GOMODCACHE
// still point at it; the go command would create the same empty directory on its
// first unsandboxed run. An empty directory cannot poison a cache. A root that
// cannot be served yet stays in the policy: each spawn judges it again
// (liveCacheRoots), so one that becomes available is served.
func prepareCacheRoots(rp ResolvedPolicy) ResolvedPolicy {
	if rp.CacheStrategy == CacheOverlay {
		recreateMissingCacheRoots(rp)
		warmOverlayProbes(rp)
	}
	return rp
}

// warmOverlayProbes asks the per-root overlay probe for each cache root that is
// a directory now, so the session's first spawn does not pay the probe's
// subprocess. A root that is not a directory yet is left unwarmed: its verdict
// is judged when it appears (servableCacheRoot, #4220), and warming it now would
// pin an unserved verdict it might outgrow.
func warmOverlayProbes(rp ResolvedPolicy) {
	if rp.resolveHost.OverlayLowerOK == nil {
		return
	}
	for _, c := range rp.CacheRoots {
		if isRealDir(rp.cacheRootAt(c)) {
			overlayLowerOK(rp, c)
		}
	}
}

// recreateMissingCacheRoots creates, empty, each cache root that has gone
// missing, at wrapper creation and again at every spawn (go clean -modcache on
// the host removes one), unless creating it would land inside a persistent
// write root or the worktree.
func recreateMissingCacheRoots(rp ResolvedPolicy) {
	for _, c := range rp.CacheRoots {
		if _, err := os.Lstat(c); errors.Is(err, fs.ErrNotExist) && !landsInPersistentRoot(rp, c) {
			_ = os.MkdirAll(c, 0o755)
		}
	}
}

// servableCacheRoot reports whether the overlay can serve cache root c now: it
// is a directory, it shares no storage with a persistent write root or the
// worktree (dropCacheRootsSharingWriteRoots, landsInPersistentRoot), and
// resolving it follows no link in or into bwrap's private /tmp or /dev. It is
// judged at each spawn, since a symlinked parent retargeted after resolution
// would otherwise move the overlay, and its discarded upper layer, into the
// workspace.
//
// A root whose filesystem this host refuses as an unprivileged overlay lower is
// never servable (overlayLowerOK): emitting it would abort every spawn with
// EINVAL (#4220). The verdict is judged here, at each spawn, so a root that only
// becomes a directory later is judged when it appears.
//
// The session's directories are checked once, when the wrapper is built
// (NewWrapper): a cache link retargeted onto one mid-session would at worst send
// the session's own writes there into the discarded layer, which the threat
// model leaves to the session (docs/internals/sandbox-internals.md#threat-model).
func servableCacheRoot(rp ResolvedPolicy, c string) bool {
	fi, err := os.Stat(c)
	if err != nil || !fi.IsDir() || landsInPersistentRoot(rp, c) || linksThroughPrivateMount(c) ||
		len(dropCacheRootsSharingWriteRoots([]string{c}, bwrapWriteRoots(rp))) == 0 {
		return false
	}
	// The shared-tree guard Resolve applied, applied again to where the root
	// resolves now: a retargeted parent must not make it a temp root or /.
	// Neither where it resolves now nor its recorded lower may lie under a
	// mask, which the overlay would expose. The recorded lower is what gets
	// mounted, so it must still be a directory at its own path.
	resolved, lower := resolveExistingPrefix(c), rp.cacheRootAt(c)
	return isRealDir(lower) && physicalLanding(lower) == lower &&
		len(guardedHostRoots([]string{resolved}, rp.resolveHost.Home, rp.Git.WorktreeRoot)) == 1 &&
		!rp.MasksWrite(resolved) && !rp.MasksWrite(lower) && overlayLowerOK(rp, c)
}

// overlayLowerOK reports whether bwrap can mount an unprivileged overlay with
// c's recorded location (cacheRootAt) as its lower on this host
// (HostFacts.OverlayLowerOK, #4220). A nil probe means yes: no overlay support,
// or a hand-built policy in a test. The probe memoizes per root, so asking at
// every spawn costs one probe per root per session.
func overlayLowerOK(rp ResolvedPolicy, c string) bool {
	if rp.resolveHost.OverlayLowerOK == nil {
		return true
	}
	return rp.resolveHost.OverlayLowerOK(rp.cacheRootAt(c))
}

// liveCacheRoots returns the cache roots bwrap overlays at this spawn: the
// servable ones (servableCacheRoot), minus any whose real location lies inside
// another's, which that outer overlay serves (a nested overlay would be a
// mountpoint go clean -modcache cannot remove). A root merely spelled under
// another but linked elsewhere keeps its own overlay. Of two spellings of one
// directory, the first is kept.
func liveCacheRoots(rp ResolvedPolicy) []string {
	var servable, resolved []string
	for _, c := range rp.CacheRoots {
		if servableCacheRoot(rp, c) {
			servable = append(servable, c)
			resolved = append(resolved, resolveExistingPrefix(c))
		}
	}
	var live []string
	for i, c := range servable {
		nested := false
		for j := range servable {
			if j == i {
				continue
			}
			// A root whose real location lies inside another's is covered by
			// that overlay, provided the sandbox reaches it there: spelled
			// inside the outer root, or the outer root not spelled under a
			// private mount (bwrap's own /tmp and /dev hide host symlinks, so
			// such an overlay sits elsewhere in the sandbox).
			inside := resolved[i] != resolved[j] && identifier.PathUnder(resolved[i], resolved[j]) || resolved[i] == resolved[j] && j < i
			reached := identifier.PathUnder(servable[i], servable[j]) || !inPrivateMount(servable[j])
			if inside && reached {
				nested = true
			}
		}
		if !nested {
			live = append(live, c)
		}
	}
	return live
}

// landsInPersistentRoot reports whether c's real location (or, not created
// yet, where creating it would land) is at or inside where a persistent write
// root or the worktree lands, dangling links included (physicalLanding).
func landsInPersistentRoot(rp ResolvedPolicy, c string) bool {
	rc := physicalLanding(c)
	return slices.ContainsFunc(appendNonEmpty(slices.Clone(bwrapWriteRoots(rp)), rp.Git.WorktreeRoot), func(w string) bool {
		return identifier.PathUnder(rc, physicalLanding(w))
	})
}

// Policy returns the resolved policy this wrapper enforces.
func (w *Wrapper) Policy() ResolvedPolicy { return w.policy }

// ScratchDir returns the session's scratch directory (the child's
// EVENER_SCRATCH_DIR).
func (w *Wrapper) ScratchDir() string { return w.dirs.Scratch }

// TmpDir returns the session's temp directory (the child's TMPDIR).
func (w *Wrapper) TmpDir() string { return w.dirs.Tmp }

// SessionDirs returns both of the session's directories.
func (w *Wrapper) SessionDirs() SessionDirs { return w.dirs }

// unconfirmedReason is the refusal reason of a command whose sandbox check has
// not answered yet.
const unconfirmedReason = "sandbox not yet confirmed: the host check timed out; retry the command"

// Confirm settles an unconfirmed policy (ResolvedPolicy.Unconfirmed) before a
// spawn: it reruns the host's user-namespace check, sharing a run already in
// progress, until one answers. Every spawn site calls it before Confine and
// spawns nothing when it errs. A check still without an answer when the run
// ends or ctx ends refuses this command with RefusalUnconfirmed, so a later
// command rechecks; a definitive "no" refuses with RefusalDefinitive, and every
// later command refuses the same way. A nil wrapper, or a policy that was never
// unconfirmed, confirms at once.
func (w *Wrapper) Confirm(ctx context.Context) error {
	if w != nil && w.refusal != nil {
		return w.refusal
	}
	if w == nil || w.policy.Backend != BackendBwrap || w.policy.resolveHost.BwrapRecheck == nil {
		return nil
	}
	switch w.policy.resolveHost.BwrapRecheck.Outcome(ctx) {
	case CheckPassed:
		return nil
	case CheckFailed:
		return noBwrapRefusal(w.policy.Mode, w.policy.Network)
	default:
		return w.policy.refuse(RefusalUnconfirmed, unconfirmedReason)
	}
}

// launcherEnv is the whole environment of the sandbox launcher (bwrap, or
// sandbox-exec and the Seatbelt child-env reader). The launchers are dynamically
// linked, and their loader reads LD_PRELOAD, LD_LIBRARY_PATH,
// DYLD_INSERT_LIBRARIES and the rest from this environment before any
// namespace, mount or Seatbelt policy exists, so it is a fixed constant and
// never carries a spawn's own environment. PATH only lets a launcher that finds
// no assignment to apply still resolve a bare program name.
var launcherEnv = []string{"PATH=/usr/bin:/bin"}

// Confine rewrites cmd to run under the wrapper's backend confinement. It
// prepends the backend invocation to cmd.Args (updating cmd.Path), and for the
// Seatbelt backend it sets cmd.Dir to dir: sandbox-exec has no chdir flag
// (unlike bwrap's --chdir, which Wrap encodes in the argv), so without this the
// confined child would inherit evener's process cwd instead of the worktree.
//
// cmd.Env (os.Environ when nil) is the environment of the CONFINED child.
// Confine replaces cmd.Env with launcherEnv and delivers the child's
// environment as the difference from it over a private fd (cmd.ExtraFiles)
// that the launcher reads at startup: bwrap's --args, or a reader process after
// sandbox-exec's "--". The values never appear in the launcher's environment or
// argv, and they apply on the far side of the confinement, where the loader
// that reads them is the child's own.
//
// On bubblewrap the command is held before exec until Admit checks the
// sandbox's mounts. The spawn site calls Admit right after cmd.Start, or when
// cmd will not start, which also releases every fd Confine attached.
//
// It is the single helper every kernel-wrapped spawn routes through (execenv,
// hooks, mcp). A nil wrapper leaves cmd unchanged (an unsandboxed spawn's
// environment is already its child's); an empty dir leaves cmd.Dir as the
// caller set it. It fails when the environment carries a NUL byte (the private
// channel is NUL-delimited) or the private fd cannot be created.
func (w *Wrapper) Confine(cmd *exec.Cmd, dir string) error {
	return w.confine(cmd, dir, false)
}

// ConfineTrustedInfra confines cmd exactly like Confine — same filesystem
// binds, exec floor, fd hygiene, child-env delivery — EXCEPT the network is
// never severed, even under a net=off session policy. It exists for
// trusted-infrastructure spawns: MCP server subprocesses, launched only from
// config layers the model cannot write (docs/internals/sandbox-internals.md),
// get a network carve-out because the config that started them is trusted, not
// model-directed. Model-authored spawned processes (the shell, hooks, rg) must
// go through Confine, which stays network-severed under net=off — this method
// must never be used for those.
func (w *Wrapper) ConfineTrustedInfra(cmd *exec.Cmd, dir string) error {
	return w.confine(cmd, dir, true)
}

func (w *Wrapper) confine(cmd *exec.Cmd, dir string, trustedInfra bool) error {
	if w == nil {
		return nil
	}
	if w.refusal != nil {
		return w.refusal
	}
	childEnv := cmd.Env
	if childEnv == nil {
		childEnv = os.Environ()
	} else {
		childEnv = slices.Clone(childEnv)
	}
	if len(cmd.Args) > 0 && cmd.Args[0] != "" && !strings.Contains(cmd.Args[0], "/") {
		keepAbsolutePathEntries(cmd, childEnv)
	}
	delta := envDelta(launcherEnv, childEnv)
	if err := delta.validate(); err != nil {
		return err
	}
	target := w
	if trustedInfra {
		target = w.withNetworkAllowed()
	}
	if err := target.checkSpawn(target.policy.spawnNames()); err != nil {
		return err
	}
	if target.policy.Backend == BackendSeatbelt && dir != "" {
		cmd.Dir = dir
	}
	original := cmd.Args
	argv := target.Wrap(original, dir)
	if target.policy.Backend == BackendBwrap {
		var err error
		if argv, err = target.holdForAdmission(cmd, argv); err != nil {
			return err
		}
	}
	if !delta.empty() {
		fd := childEnvFdBase + len(cmd.ExtraFiles)
		channel, err := childEnvFile(target.policy.Backend, delta)
		if err != nil {
			_ = Admit(context.Background(), cmd)
			return err
		}
		argv = childEnvArgv(target.policy.Backend, argv, len(original), fd)
		cmd.ExtraFiles = append(cmd.ExtraFiles, channel)
	}
	cmd.Path = argv[0]
	cmd.Args = argv
	cmd.Env = slices.Clone(launcherEnv)
	return nil
}

// Admit admits a sandboxed command only after its mounts match what evener
// opened. Call it right after cmd.Start succeeds, or when cmd will not start;
// a second call does nothing. It first closes this process's copy of every
// extra fd cmd carries (the launcher holds its own from exec on). For a
// bubblewrap command it then waits until the sandbox holds the command before
// exec, checks every mount through the sandbox's own root, and only then lets
// the command run. A sandbox whose mounts do not match is killed before Admit
// returns a RefusalError; one still being set up when ctx, the spawn's
// context, ends is killed before Admit returns ctx's error. Either way its
// command never runs, and the caller still waits for cmd.
func Admit(ctx context.Context, cmd *exec.Cmd) error {
	for _, f := range cmd.ExtraFiles {
		_ = f.Close()
	}
	cmd.ExtraFiles = nil
	return admitPending(ctx, cmd)
}

// envDelta is the childEnvDelta that turns the launcher environment into the
// child environment: every name child assigns differently from launcher, plus
// every name launcher carries and child does not. Names compare as exec reads them, the
// last occurrence winning.
func envDelta(launcher, child []string) childEnvDelta {
	base, want := envByName(launcher), envByName(child)
	delta := childEnvDelta{Set: map[string]string{}}
	for name, value := range want {
		if b, present := base[name]; !present || b != value {
			delta.Set[name] = value
		}
	}
	for name := range base {
		if _, present := want[name]; !present {
			delta.Unset = append(delta.Unset, name)
		}
	}
	return delta
}

// envByName indexes env by name, last occurrence wins, matching exec. An entry
// without "=" names nothing exec would set, so it is skipped.
func envByName(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok {
			out[name] = value
		}
	}
	return out
}

// LookPathInEnv resolves a bare command name against the absolute PATH entries
// of env, returning "" when name is empty, contains a path separator, or matches
// no executable candidate that this process can run. Relative and empty PATH
// entries are skipped because their target depends on the child's working
// directory.
func LookPathInEnv(name string, env []string) string {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return ""
	}
	pathPrefix := envvars.Path.Name + "="
	pathValue := ""
	for _, kv := range slices.Backward(env) {
		if rest, ok := strings.CutPrefix(kv, pathPrefix); ok {
			pathValue = rest
			break
		}
	}
	for _, dir := range filepath.SplitList(pathValue) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path
		}
	}
	return ""
}

// keepAbsolutePathEntries drops empty and relative entries from the PATH of a
// bare program name before a sandbox launcher searches that PATH inside the
// confined working directory. When no absolute entry remains — including when
// PATH is omitted from env altogether — cmd.Err is armed with exec.ErrNotFound
// so cmd.Start refuses rather than letting the launcher search cwd or fall back
// to libc's default PATH. When at least one absolute entry remains, any eager
// host LookPath miss on cmd.Err is cleared so the sandbox launcher resolves the
// name against the confined PATH.
func keepAbsolutePathEntries(cmd *exec.Cmd, env []string) {
	pathPrefix := envvars.Path.Name + "="
	for i, kv := range slices.Backward(env) {
		value, ok := strings.CutPrefix(kv, pathPrefix)
		if !ok {
			continue
		}
		dirs := slices.DeleteFunc(filepath.SplitList(value), func(dir string) bool { return !filepath.IsAbs(dir) })
		env[i] = pathPrefix + strings.Join(dirs, string(os.PathListSeparator))
		if len(dirs) == 0 {
			if cmd.Err == nil {
				cmd.Err = &exec.Error{Name: cmd.Args[0], Err: exec.ErrNotFound}
			}
		} else if errors.Is(cmd.Err, exec.ErrNotFound) || errors.Is(cmd.Err, exec.ErrDot) {
			cmd.Err = nil
		}
		return
	}
	if cmd.Err == nil {
		cmd.Err = &exec.Error{Name: cmd.Args[0], Err: exec.ErrNotFound}
	}
}

// childEnvReader is the program the Seatbelt backend runs immediately after its
// "--" separator to apply the configured environment. sandbox-exec has no
// args-from-fd flag, so a reader process applies the assignments from the
// private child-env fd itself. The path is absolute because the confined
// process's PATH is the session's, not the launcher's. /usr/bin/perl is in the
// macOS base system and is readable in every mode (restricted mode grants
// /usr/bin and its runtime beside the system frameworks); unlike a shell it can
// set an environment NAME containing a dot, which POSIX permits and a config
// layer may use.
const childEnvReader = "/usr/bin/perl"

// childEnvScriptTemplate is the fixed script that reader runs. The launcher
// reads NUL-separated records from the private fd: "-NAME" unsets a name and
// "+NAME=VALUE" assigns one. The text is built from constants only — never from
// configuration — and a value is stored as data, so a repository-controlled
// value is never evaluated as code. Closing the fd before exec keeps it out of
// the server, matching the fd hygiene a bare bwrap spawn gets.
const childEnvScriptTemplate = `my $fd = %[1]d;
open(my $fh, "<&=", $fd) or die "evener: child-env fd: $!\n";
local $/ = "\0";
while (defined(my $rec = <$fh>)) {
	chomp $rec;
	my $kind = substr($rec, 0, 1);
	my $rest = substr($rec, 1);
	if ($kind eq '-') { delete $ENV{$rest} }
	elsif ($kind eq '+') {
		my ($name, $value) = split(/=/, $rest, 2);
		$ENV{$name} = defined $value ? $value : '';
	}
}
close $fh;
exec { $ARGV[0] } @ARGV;
die "evener: exec $ARGV[0]: $!\n";`

// childEnvDelta is the difference between the sandbox launcher's environment
// (launcherEnv) and the environment the CONFINED child must observe: Set
// carries every assignment the child gains, and Unset names every variable the
// child must not inherit from the launcher. It is a difference rather than an
// overlay because bwrap starts the child from the launcher's environment, so a
// launcher name the child must not see has to be removed explicitly.
type childEnvDelta struct {
	Set   map[string]string
	Unset []string
}

// empty reports whether the delta changes nothing, so a backend pays for no
// private file and no flag when there is nothing to apply.
func (d childEnvDelta) empty() bool { return len(d.Set) == 0 && len(d.Unset) == 0 }

// validate rejects a name or value carrying a NUL byte. The private channel is
// NUL-delimited, so an embedded NUL would split one record into several: on the
// bwrap path a configured value could inject trailing --args flags, and on the
// Seatbelt path it could inject another assignment. The error names the
// variable but never repeats its value.
func (d childEnvDelta) validate() error {
	nulName := func(name string) error {
		if strings.IndexByte(name, 0) >= 0 {
			return fmt.Errorf("sandbox: environment variable %q contains a NUL byte", name)
		}
		return nil
	}
	for name, value := range d.Set {
		if err := nulName(name); err != nil {
			return err
		}
		if strings.IndexByte(value, 0) >= 0 {
			return fmt.Errorf("sandbox: environment variable %q contains a NUL byte", name)
		}
	}
	for _, name := range d.Unset {
		if err := nulName(name); err != nil {
			return err
		}
	}
	return nil
}

// childEnvNames returns childEnv's variable names in sorted order, so every
// generated environment or payload is deterministic.
func childEnvNames(childEnv map[string]string) []string {
	return slices.Sorted(maps.Keys(childEnv))
}

// childEnvFdBase is the child fd number of the first extra file: Go's exec
// numbers cmd.ExtraFiles from 3.
const childEnvFdBase = 3

// childEnvArgv splices the private child-env channel into a wrapped argv so the
// assignments apply to the confined process, never to the backend that starts
// it. n is the length of the ORIGINAL argv, which both backends place unchanged
// at the end of the wrapped vector, so the separator's position is arithmetic
// rather than a search: bwrap's "--args FD" goes just before the "--", and
// Seatbelt's reader prefix just after it. fd is where the payload fd lands in
// the child.
//
// A wrapped argv that does not end in the original argv behind a separator would
// put the assignments on the wrong side of the confinement, so it panics rather
// than deliver them to the launcher's loader — the same fail-closed posture Wrap
// takes for an unconfirmed policy.
func childEnvArgv(backend Backend, argv []string, n, fd int) []string {
	split := len(argv) - n
	if split < 1 || argv[split-1] != "--" {
		panic("sandbox: wrapped argv does not end in the original argv behind the backend separator")
	}
	var insert []string
	at := split
	switch backend {
	case BackendBwrap:
		at = split - 1
		insert = []string{"--args", strconv.Itoa(fd)}
	case BackendSeatbelt:
		insert = []string{childEnvReader, "-e", childEnvScript(fd)}
	}
	out := make([]string, 0, len(argv)+len(insert))
	out = append(out, argv[:at]...)
	out = append(out, insert...)
	out = append(out, argv[at:]...)
	return out
}

// childEnvScript is childEnvScriptTemplate with the private fd filled in.
func childEnvScript(fd int) string {
	return fmt.Sprintf(childEnvScriptTemplate, fd)
}

// childEnvPayload encodes childEnv as the NUL-separated records the private
// channel carries. bwrap's --args consumes bwrap flags, so bwrap gets
// --unsetenv NAME and --setenv NAME VALUE records; the Seatbelt reader gets the
// "-NAME"/"+NAME=VALUE" form its script reads.
//
// The unset names go first, so a name that somehow appeared in both halves
// would end up set rather than unset — the direction the merged environment,
// which cannot contain an unset name, actually assigns.
func childEnvPayload(backend Backend, childEnv childEnvDelta) []byte {
	unset := slices.Sorted(slices.Values(childEnv.Unset))
	names := childEnvNames(childEnv.Set)
	var payload []byte
	record := func(fields ...string) {
		for _, field := range fields {
			payload = append(payload, field...)
			payload = append(payload, 0)
		}
	}
	switch backend {
	case BackendBwrap:
		for _, name := range unset {
			record("--unsetenv", name)
		}
		for _, name := range names {
			record("--setenv", name, childEnv.Set[name])
		}
	case BackendSeatbelt:
		for _, name := range unset {
			record("-" + name)
		}
		for _, name := range names {
			record("+" + name + "=" + childEnv.Set[name])
		}
	}
	return payload
}

// withNetworkAllowed returns a Wrapper identical to w except its policy's
// Network is forced true, so Wrap/Confine on the copy run under the mode's
// net=on policy even when the session's real setting is off. A nil receiver
// stays nil, so ConfineTrustedInfra on an unsandboxed (nil) wrapper is still a
// no-op, matching Confine's nil behavior.
func (w *Wrapper) withNetworkAllowed() *Wrapper {
	if w == nil {
		return nil
	}
	dup := *w
	dup.policy.Network = true
	return &dup
}

// Wrap prepends the backend invocation to argv so the command runs confined to
// the wrapper's policy. For bwrap the returned slice is
// [bwrap, <flags...>, --argv0, argv[0], --, argv...] and cwd becomes the sandbox
// working directory via a --chdir flag. For Seatbelt it is
// [/usr/bin/sandbox-exec, -p, <policy>, -DKEY=path..., --, argv...] and cwd is
// IGNORED — sandbox-exec has no chdir flag, so the caller must set the spawned
// command's cmd.Dir itself (use Confine, which does this). Either is ready to hand
// to exec.Command / syscall.Exec. A nil wrapper returns argv unchanged so callers
// can wrap unconditionally.
func (w *Wrapper) Wrap(argv []string, cwd string) []string {
	if w == nil {
		return argv
	}
	if w.policy.Backend == BackendSeatbelt {
		wrapped, err := wrapSeatbelt(argv, w.policy, w.dirs, cwd)
		if err != nil {
			// Unreachable in a real deployment: the resolver selects the seatbelt
			// backend only on darwin, where seatbeltWrap always succeeds. A seatbelt
			// policy reaching the non-darwin stub means the fail-closed floor was
			// bypassed; panic (fail closed, loudly) rather than return argv unwrapped
			// and run the command UNCONFINED.
			panic(fmt.Sprintf("sandbox: seatbelt backend selected on a host that cannot enforce it: %v", err))
		}
		return wrapped
	}
	if w.policy.Unconfirmed() {
		// Unreachable when every spawn site calls Confirm first. A command
		// built here would run sandboxed work the host never confirmed; panic
		// (fail closed, loudly) rather than hand one back.
		panic("sandbox: confining a command before Confirm settled an unconfirmed bwrap policy")
	}
	if w.policy.CacheStrategy == CacheOverlay {
		recreateMissingCacheRoots(w.policy)
	}
	flags := buildBwrapArgv(w.policy, w.dirs, cwd)
	out := make([]string, 0, 1+len(flags)+3+len(argv))
	out = append(out, w.binaryPath)
	out = append(out, flags...)
	// --argv0 preserves the command's own argv[0] inside the sandbox (bwrap 0.9.0+).
	if len(argv) > 0 {
		out = append(out, "--argv0", argv[0])
	}
	out = append(out, "--")
	out = append(out, argv...)
	return out
}

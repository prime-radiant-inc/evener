package sshconn

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/hubendpoint"
)

// Bounds for waiting on a freshly started hub to report running via
// `evener hub endpoint --json`.
const (
	restartHealthAttempts = 30
	restartHealthInterval = 200 * time.Millisecond
)

// explicitHostAddr is the listen address the host's registration or the manager
// options name, or "" when neither does. It is bootstrap listener intent only,
// never an attach destination.
func explicitHostAddr(o Options, host hostreg.Host) string {
	if a := strings.TrimSpace(host.Addr); a != "" {
		return a
	}
	return strings.TrimSpace(o.HubListenAddr)
}

// isNumericUID reports whether s is a non-empty run of ASCII digits.
func isNumericUID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// installableEvenerBasename reports whether a basename names the binary a host
// hub can be run as. Only `evener` does: `evener-dev` lacks `hub` and
// `launch-check`, and `install.sh` always installs the runtime as `evener`.
func installableEvenerBasename(p string) bool {
	return path.Base(p) == "evener"
}

// firstLine returns the first non-empty line of s, trimmed.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// parsePathOutput parses a single LF-terminated pathname line, rejecting empty,
// multi-line, or NUL-bearing output while preserving spaces and tabs verbatim.
func parsePathOutput(out []byte) (string, error) {
	value, framed := strings.CutSuffix(string(out), "\n")
	if !framed || value == "" || strings.ContainsAny(value, "\n\x00") {
		return "", errors.New("single pathname unavailable")
	}
	return value, nil
}

// parseAbsPathOutput parses a single LF-terminated absolute pathname line.
func parseAbsPathOutput(out []byte) (string, error) {
	value, err := parsePathOutput(out)
	if err != nil || !path.IsAbs(value) {
		return "", errors.New("single absolute pathname unavailable")
	}
	return value, nil
}

// identityFromReport extracts the running hub identity from an endpoint report.
func identityFromReport(report hubendpoint.Report) (hubIdentity, bool) {
	if report.Running == nil {
		return hubIdentity{}, false
	}
	return hubIdentity{
		version:   report.Running.Version,
		gitSHA:    report.Running.BackendGitSHA,
		startedAt: report.Running.StartedAt,
	}, true
}

// probeRunningHub reads the selected endpoint once and returns its running
// identity when available.
func (m *Manager) probeRunningHub(ctx context.Context, host hostreg.Host, facts Preflight) (hubIdentity, bool) {
	report, err := m.resolveHostEndpoint(ctx, host, facts)
	if err != nil {
		return hubIdentity{}, false
	}
	return identityFromReport(report)
}

// snapshotPinGitSHA is the Git SHA a snapshot deploy's verification must see
// the host hub report, or "" when this controller carries no snapshot pin.
func snapshotPinGitSHA() string {
	if buildinfo.BuildChannel() != "snapshot" {
		return ""
	}
	return buildinfo.GitSHA
}

// expectedServedBuild returns the build identity a wait should expect the host
// to serve: the host's own build when no deploy replaced it, or the controller
// build plus snapshot pin when it matches.
func expectedServedBuild(facts Preflight, expected string) (version, gitSHA string) {
	if hostBuildDiffers(facts, expected) {
		return facts.Version, ""
	}
	return expected, snapshotPinGitSHA()
}

// hubBuildSHAMatches reports whether a running hub's backend_git_sha satisfies
// the expected snapshot pin (always true when no pin is set).
func hubBuildSHAMatches(got, expected string) bool {
	return expected == "" || got == expected
}

// resolveSymlinkAlias resolves p only when p itself is a symlink whose real
// target lies in a different physical directory than p's parent directory.
func (m *Manager) resolveSymlinkAlias(ctx context.Context, host hostreg.Host, p string) (string, error) {
	out, err := m.runner.Run(ctx, rawCommandArgv(m.opts, host, resolveSymlinkAliasCommand(p)), nil)
	if err != nil {
		return "", err
	}
	return parseAbsPathOutput(out)
}

// isResolvePathMissing reports whether err came from resolvePathScript's
// distinct missing-file exit status (with no stdout).
func isResolvePathMissing(err error, out []byte) bool {
	exitErr, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err)
	if !ok || exitErr.ExitCode() != resolvePathMissingExitCode {
		return false
	}
	if runErr, ok := errors.AsType[*RunError](err); ok {
		return len(runErr.Stdout) == 0
	}
	return len(out) == 0
}

// resolveRemotePath canonicalizes a remote path, following symlinks, using the
// portable POSIX-sh resolver.
func (m *Manager) resolveRemotePath(ctx context.Context, host hostreg.Host, p string) (string, error) {
	out, err := m.runner.Run(ctx, rawCommandArgv(m.opts, host, resolveDeployCommand(p)), nil)
	if err != nil {
		if isResolvePathMissing(err, out) {
			return "", fmt.Errorf("%w: %w: host %q path %q", ErrRestart, ErrRemotePathMissing, host.Name, p)
		}
		return "", fmt.Errorf("%w: host %q resolve %q: %w: %s", ErrRestart, host.Name, p, err, tail(out))
	}
	resolved, err := parseAbsPathOutput(out)
	if err != nil {
		return "", fmt.Errorf("%w: host %q path %q does not resolve to a real file", ErrRestart, host.Name, p)
	}
	return resolved, nil
}

// detachedStartCommand builds the detached remote hub start command from argv.
// Each word is individually quoted for the remote shell.
func detachedStartCommand(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = shellquote.RemoteWord(a)
	}
	return "nohup " + strings.Join(words, " ") + " </dev/null >/dev/null 2>&1 &"
}

// startExecutableTarget resolves the executable path used to start a stopped
// hub, preserving an explicit absolute evener_path (or discovered target) and
// falling back to PATH lookup only when neither is set.
func (m *Manager) startExecutableTarget(ctx context.Context, host hostreg.Host) (string, error) {
	target := strings.TrimSpace(host.EvenerPath)
	if target == "" {
		target = m.resolvedTarget(host.Name)
	}
	if target == "" {
		p, err := m.evenerOnPath(ctx, host)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrRestart, err)
		}
		if p == "" {
			return "", fmt.Errorf("%w: host %q has no evener on PATH and no configured evener_path to start", ErrRestart, host.Name)
		}
		target = p
	}
	if !path.IsAbs(target) {
		return m.resolveRemotePath(ctx, host, target)
	}
	return target, nil
}

// startStoppedHub is the endpoint-only hub start helper: it verifies via
// `evener hub endpoint --json` that the selected root is stopped, starts the
// configured `evener_path` cleanly, and waits until `resolveHostEndpoint`
// reports the running hub with the expected build.
//
// If a pending restart/start already settled on disk/process (for example after
// a lost SSH reply), it clears pending state and returns that running identity
// without launching a second hub. If an older hub is still running and cannot
// restart in place over AppWire, it refuses with ErrEndpointMigration rather
// than scraping process tables to kill it. startedFresh reports whether this
// call started a stopped hub (or waited for a starting/pending start to finish)
// rather than accepting an already-running hub.
func (m *Manager) startStoppedHub(ctx context.Context, host hostreg.Host, facts Preflight, expectVersion, expectPin string, binding *effectBinding, allowAlreadyRunning bool) (hubIdentity, bool, error) {
	if err := m.checkEffectBinding(binding); err != nil {
		return hubIdentity{}, false, err
	}
	report, err := m.resolveHostEndpoint(ctx, host, facts)
	if err != nil {
		return hubIdentity{}, false, err
	}
	if report.State != "stopped" {
		running, known := identityFromReport(report)
		pending := m.pendingRestart(host.Name)
		if known && pending.completedBy(running, facts) {
			m.clearPendingRestart(host.Name)
			return running, true, nil
		}
		if allowAlreadyRunning && report.State == "running" && known &&
			(expectVersion == "" || running.version == expectVersion) &&
			hubBuildSHAMatches(running.gitSHA, expectPin) {
			return running, false, nil
		}
		if report.State == "starting" {
			// The selected hub is already starting up. Never spawn a duplicate
			// process or terminate reconnect with ErrEndpointMigration; poll
			// until running or return a retryable ErrRestart retaining pending state.
			started, waitErr := m.waitStartedHub(ctx, host, facts, expectVersion, expectPin)
			return started, waitErr == nil, waitErr
		}
		if report.State == "running" {
			return hubIdentity{}, false, fmt.Errorf("%w: %w: host %q hub is already running and does not support in-place restart; upgrade the selected remote installation (for example with install.sh) and restart any running hub on that host",
				ErrEndpointMigration, ErrRestart, host.Name)
		}
		return hubIdentity{}, false, fmt.Errorf("%w: host %q endpoint state is %q, not stopped", ErrRestart, host.Name, report.State)
	}

	if addr := explicitHostAddr(m.opts, host); addr != "" {
		if _, err := hubendpoint.ParseListenAddr(addr); err != nil {
			return hubIdentity{}, false, fmt.Errorf("%w: host %q bootstrap listener: %w", ErrHostAddr, host.Name, err)
		}
	}
	target, err := m.startExecutableTarget(ctx, host)
	if err != nil {
		return hubIdentity{}, false, err
	}
	cmd := detachedStartCommand(hubBootstrapArgv(m.opts, host, target))

	previous := m.pendingRestart(host.Name)
	next := previous
	next.start = true
	next.deployment = false
	next.inPlaceDispatched = false
	next.command = cmd
	if expectVersion != "" {
		next.expectedVersion = expectVersion
	}
	next.expectedGitSHA = expectPin
	if binding != nil {
		next.binding = binding
	}
	if err := m.checkEffectBinding(next.binding); err != nil {
		return hubIdentity{}, false, err
	}
	m.storePendingRestart(host.Name, next)

	out, err := m.runner.Run(ctx, rawCommandArgv(m.opts, host, cmd), nil)
	if ctx.Err() != nil {
		return hubIdentity{}, false, ctx.Err()
	}
	if err != nil {
		return hubIdentity{}, false, fmt.Errorf("%w: host %q start hub: %w: %s", ErrRestart, host.Name, err, tail(out))
	}
	started, waitErr := m.waitStartedHub(ctx, host, facts, expectVersion, expectPin)
	return started, waitErr == nil, waitErr
}

// waitStartedHub polls `evener hub endpoint --json` until the started hub
// reports State == "running" with the expected build identity, or times out.
func (m *Manager) waitStartedHub(ctx context.Context, host hostreg.Host, facts Preflight, expectVersion, expectPin string) (hubIdentity, error) {
	pending := m.pendingRestart(host.Name)
	var lastState, lastVersion, lastSHA string
	for range restartHealthAttempts {
		report, err := m.resolveHostEndpoint(ctx, host, facts)
		if ctx.Err() != nil {
			return hubIdentity{}, ctx.Err()
		}
		if err == nil {
			lastState = report.State
			if running, known := identityFromReport(report); known {
				lastVersion, lastSHA = running.version, running.gitSHA
				versionOK := expectVersion == "" || running.version == expectVersion
				processOK := !pending.active() || pending.start || pending.replaced.startedAt.IsZero() || running.differentProcessFrom(pending.replaced)
				if report.State == "running" && versionOK && processOK && hubBuildSHAMatches(running.gitSHA, expectPin) {
					m.clearPendingRestart(host.Name)
					return running, nil
				}
			}
		}
		if err := m.opts.waitSleep(ctx, restartHealthInterval); err != nil {
			return hubIdentity{}, err
		}
	}
	return hubIdentity{}, fmt.Errorf("%w: host %q started hub not ready (state %q, version %q, want %q, backend_git_sha %q, want %q)",
		ErrRestart, host.Name, lastState, lastVersion, expectVersion, lastSHA, expectPin)
}

// restartHub settles a pending start/restart or starts a stopped hub via the
// endpoint-only helper. A live hub that cannot be restarted in place over
// AppWire is refused with ErrEndpointMigration rather than killed over SSH.
func (m *Manager) restartHub(ctx context.Context, host hostreg.Host, facts Preflight, expectVersion, expectPin string) (hubIdentity, bool, error) {
	return m.startStoppedHub(ctx, host, facts, expectVersion, expectPin, m.pendingRestart(host.Name).binding, false)
}

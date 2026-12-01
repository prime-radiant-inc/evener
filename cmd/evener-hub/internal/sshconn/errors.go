package sshconn

import (
	"errors"
	"fmt"
)

// Named sentinels for the failure classes spec 04's "Error handling" section
// enumerates. Callers match them with errors.Is; each returned error wraps the
// sentinel and adds the host, argv, or stderr tail that identifies the case.
var (
	// ErrHostNotFound marks an Ensure for a name the registry does not hold.
	ErrHostNotFound = errors.New("sshconn: host not found")

	// ErrSSHStart marks a failure to spawn or initialize the ssh bridge, or a
	// preflight command that could not run. It is retried under backoff when
	// the manager supervises a channel.
	ErrSSHStart = errors.New("sshconn: ssh channel start failed")

	// ErrSSHAuth names a non-interactive authentication refusal (BatchMode
	// refused a password prompt, host key not trusted, no key/agent).
	//
	// It is NOT terminal, and in production the manager classifies no failure as
	// ErrSSHAuth. ssh forwards a remote command's stderr onto the same stream as
	// its own diagnostics and forwards the remote command's exit status unchanged
	// — including 255, the status ssh(1) uses for its own failures — so neither
	// signal can prove that a refusal is ssh's own. An authentication-shaped
	// failure is therefore reported as the retryable ErrSSHStart and retried under
	// backoff rather than ending the reconnect loop for a host that may merely be
	// unreachable. The sentinel is retained for spec 04's error taxonomy and for
	// callers that match it; the one case the classifier attributes to ssh itself
	// is a failed Start, which never spawned a remote command and, in practice,
	// carries no diagnostic to match.
	ErrSSHAuth = errors.New("sshconn: ssh authentication failed")

	// ErrProtocolIncompatible marks a host whose appwire protocol is older than
	// the controller's. Terminal for the current attempt; an attach may install
	// this controller's build and restart the host into it.
	ErrProtocolIncompatible = errors.New("sshconn: host protocol incompatible")

	// ErrHostProtocolNewer marks a host whose appwire protocol is newer than this
	// controller's. Terminal: this controller cannot speak the host's protocol,
	// and installing its own older build would downgrade the host, so the
	// operator updates the controller instead.
	ErrHostProtocolNewer = errors.New("sshconn: host protocol is newer than this controller")

	// ErrUnsupportedHost marks a host whose os/arch has no evener build.
	// Terminal; no deploy is attempted.
	ErrUnsupportedHost = errors.New("sshconn: unsupported host")

	// ErrLaunchContract marks a host binary that does not advertise the
	// launch flags the hub requires (today: api-log). In 04a this is surfaced;
	// the version-match deploy that fixes it is 04b.
	ErrLaunchContract = errors.New("sshconn: host launch contract not satisfied")

	// ErrVersionMismatch marks a build the controller INSTALLED that does not carry
	// the identity the controller expects: the installer fallback fetched an
	// artifact whose commit is not this controller's (a moved channel), and the
	// refusal is terminal because re-fetching the same artifact cannot converge.
	//
	// It is not an attach-time version gate. A host that answers the launch-check
	// speaks this controller's protocol, and its build label does not decide whether
	// it may attach (ensureOnce; component 04 §5, "On-disk identity"). This sentinel
	// survives for the deploy paths, where the controller has just written a build
	// and must prove which one it wrote.
	ErrVersionMismatch = errors.New("sshconn: host version does not match the controller")

	// ErrPendingLaunchDrift marks a pending restart whose target executable
	// changed on disk before the restart could settle it. It wraps
	// ErrVersionMismatch's old refusal so callers that matched that sentinel
	// keep working, while the classifier can name the drift separately from the
	// installer's moved-channel refusal.
	ErrPendingLaunchDrift = errors.New("sshconn: pending launch executable drifted")

	// ErrControllerRestartRequired marks a controller whose own on-disk
	// executable no longer matches the build it is running. Deploying those
	// bytes would install a build this controller cannot vouch for, and no
	// retry can make the file match again: the controller must restart onto
	// the file on disk first.
	ErrControllerRestartRequired = errors.New("sshconn: controller binary on disk changed since startup; restart controller before deploying")

	// ErrPreflightDecode marks preflight output (launch-check JSON or the
	// environment probe) that could not be parsed. Treated as an incompatible
	// host: terminal.
	ErrPreflightDecode = errors.New("sshconn: preflight output unparseable")

	// ErrDeploy marks a failed cross-compile, push, or deploy-target
	// resolution. The existing host binary is left untouched: the push writes a
	// temp name and mv's it into place, so an interrupted deploy never leaves a
	// truncated evener.
	ErrDeploy = errors.New("sshconn: deploy failed")

	// ErrRestart marks a failed hub restart. The manager stays disconnected and
	// the next Ensure retries; a hub that fails to start leaves hub.lock free.
	ErrRestart = errors.New("sshconn: hub restart failed")

	// ErrRemotePathMissing marks a remote path that does not resolve to an
	// existing regular file. It is a definite fact about the host's filesystem,
	// distinct from transport, symlink-cycle, or parse failures.
	ErrRemotePathMissing = errors.New("sshconn: remote path does not resolve to a real file")

	// ErrHostAddr marks a host whose configured hub address the controller
	// cannot use: malformed, not a loopback or wildcard bind, or a config_path
	// with no address at all. Probing or killing through such an address could
	// hit the wrong service, so it is refused before any ssh command runs.
	// Terminal: no retry can make a configuration error go away.
	ErrHostAddr = errors.New("sshconn: host hub address unusable")

	// ErrManagerClosed marks an Ensure on a Manager whose Close has already run.
	// Close is terminal for the Manager: the base context is canceled for good,
	// so no channel created after it would ever be supervised.
	ErrManagerClosed = errors.New("sshconn: manager closed")
)

// ExecutableMismatchError reports a running hub whose executable is not the
// manager's configured deploy target: the recovered launch path canonicalizes
// to a different file than evener_path (or the fallback target). RunningPath is
// always absolute — the post-`command -v` path a client may adopt as
// evener_path — and ResolvedRunningPath is its canonical form. The error
// unwraps to errOwnerSelectionMismatch so existing owner-evidence callers keep
// their refusals; hubExecutableMatches also wraps it in ErrRestart at the
// restart boundary.
type ExecutableMismatchError struct {
	Host                   string
	RunningPath            string
	ResolvedRunningPath    string
	ConfiguredPath         string
	ResolvedConfiguredPath string
}

func (e *ExecutableMismatchError) Error() string {
	running := e.RunningPath
	if running == "" {
		running = e.ResolvedRunningPath
	}
	return fmt.Sprintf("%v: host %q hub executable %q (resolves to %q) is not the configured target %q (resolves to %q); refusing to restart it",
		errOwnerSelectionMismatch, e.Host, running, e.ResolvedRunningPath, e.ConfiguredPath, e.ResolvedConfiguredPath)
}

// Unwrap makes every executable mismatch answer errors.Is against the owner
// selection sentinel.
func (e *ExecutableMismatchError) Unwrap() error { return errOwnerSelectionMismatch }

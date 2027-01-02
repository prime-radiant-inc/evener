package hosts

// Canonical host failure classification: one classifier maps every deploy,
// restart, and attach failure onto the wire's closed HostDiagnostic vocabulary,
// separating concise human prose (Summary) from the verbatim error (Detail).
// Persistence and row projection both go through here, so a client reads the
// same code and summary whichever surface carried the failure.

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
)

// diagnosticTruncationSuffix marks a Detail or Summary the operation store's
// byte bound cut. Its length is reserved inside the bound so the marker itself
// can never push a truncated value over hostops.MaxOperationMessageBytes.
const diagnosticTruncationSuffix = "… (truncated)"

// ErrTargetPathMismatch marks a pre-write refusal where the deploy target
// launcher does not resolve to the running hub's executable.
var ErrTargetPathMismatch = errors.New("running hub executable does not match deploy target launcher")

// ErrPlanHandlerAbsent marks a running-state probe refused because the remote
// build predates the deploy pipeline's running handler.
var ErrPlanHandlerAbsent = errors.New("hub: the remote hub predates the deploy pipeline's running handler")

// PlanHandlerAbsentError is how a probe seam reports the handler-absent arm —
// a remote build that predates the deploy pipeline's running handler.
type PlanHandlerAbsentError struct{}

func (PlanHandlerAbsentError) Error() string { return ErrPlanHandlerAbsent.Error() }

// Unwrap makes every handler-absent refusal answer errors.Is against
// ErrPlanHandlerAbsent.
func (PlanHandlerAbsentError) Unwrap() error { return ErrPlanHandlerAbsent }

// ClassifyError maps one deploy, restart, or attach failure onto the wire's
// closed HostDiagnostic vocabulary. Summary is concise human prose and Detail
// is the verbatim error bounded for the operation store.
//
// Typed errors are matched in specificity order: ErrPendingLaunchDrift wraps
// ErrVersionMismatch, so the more specific class must win each overlap.
func ClassifyError(hostName string, err error) appwire.HostDiagnostic {
	raw := ""
	if err != nil {
		raw = err.Error()
	}
	code, summary := classifyHostErrorParts(hostName, raw, err)
	return appwire.HostDiagnostic{
		Code:    code,
		Summary: truncateDiagnosticDetail(summary, hostops.MaxOperationMessageBytes),
		Detail:  truncateDiagnosticDetail(raw, hostops.MaxOperationMessageBytes),
	}
}

// classifyHostErrorParts answers one failure's code and concise summary.
func classifyHostErrorParts(hostName, raw string, err error) (string, string) {
	switch {
	case errors.Is(err, sshconn.ErrPendingLaunchDrift):
		return appwire.HostDiagnosticCodeRestartFailed,
			fmt.Sprintf("host %q's hub executable changed on disk while a restart was pending; restore the requested build and retry", hostName)
	case errors.Is(err, sshconn.ErrControllerRestartRequired):
		return appwire.HostDiagnosticCodeControllerRestartRequired,
			"this controller's executable changed on disk since it started, so it cannot vouch for the build it would deploy; restart the controller and retry"
	case errors.Is(err, sshconn.ErrVersionMismatch):
		return appwire.HostDiagnosticCodeSnapshotChannelMoved,
			fmt.Sprintf("host %q's installer fetched a build from a channel that moved; retrying the same channel cannot resolve it", hostName)
	case isLaunchCheckExecutionFailure(err, raw):
		return appwire.HostDiagnosticCodePreflightFailed,
			fmt.Sprintf("host %q's configured Evener binary could not be executed during preflight; check its file permissions and executable format", hostName)
	case errors.Is(err, ErrTargetPathMismatch):
		return appwire.HostDiagnosticCodeEvenerPathMismatch,
			fmt.Sprintf("host %q is running a hub from a different installation than the target launcher; update evener_path in Host Settings or stop the running hub before deploying", hostName)
	case errors.Is(err, sshconn.ErrEndpointMigration),
		errors.Is(err, ErrPlanHandlerAbsent),
		errors.Is(err, sshconn.ErrLaunchContract):
		return appwire.HostDiagnosticCodeOldRemoteBinary,
			fmt.Sprintf("host %q runs an older hub build that predates managed endpoints or in-place restart; upgrade the selected remote installation (for example with install.sh) and restart any running hub on that host, then retry", hostName)
	case errors.Is(err, sshconn.ErrHostProtocolNewer):
		return appwire.HostDiagnosticCodeProtocolNewer,
			fmt.Sprintf("host %q speaks a newer AppWire protocol than this controller; update the controller before retrying", hostName)
	case errors.Is(err, sshconn.ErrProtocolIncompatible):
		return appwire.HostDiagnosticCodeProtocolIncompatible,
			fmt.Sprintf("host %q speaks an AppWire protocol this controller cannot deploy to with its current configuration", hostName)
	case errors.Is(err, sshconn.ErrUnsupportedHost):
		return appwire.HostDiagnosticCodeUnsupportedHost,
			fmt.Sprintf("host %q runs an OS/architecture for which no Evener build exists", hostName)
	case errors.Is(err, sshconn.ErrExecutableMissing):
		if errors.Is(err, sshconn.ErrDeployDisabled) {
			return appwire.HostDiagnosticCodeExecutableMissing,
				fmt.Sprintf("no usable Evener binary was found on host %q, and deploying is disabled on this controller (--no-deploy)", hostName)
		}
		return appwire.HostDiagnosticCodeExecutableMissing,
			fmt.Sprintf("no usable Evener binary was found on host %q; restore the configured executable or deploy a build before retrying", hostName)
	case errors.Is(err, sshconn.ErrHostAddr), errors.Is(err, sshconn.ErrRunTargetUnservable):
		return appwire.HostDiagnosticCodeInvalidHostConfig,
			fmt.Sprintf("host %q's registration carries an unusable address or evener_path; update the host in Host Settings and retry", hostName)
	case errors.Is(err, sshconn.ErrPreflightDecode):
		return appwire.HostDiagnosticCodePreflightFailed,
			fmt.Sprintf("host %q's preflight or launch-check output could not be decoded", hostName)
	case errors.Is(err, sshconn.ErrControllerDirty):
		return appwire.HostDiagnosticCodeControllerDirty,
			"this controller was built from a dirty source tree and cannot verify the selected deploy source; rebuild from a clean checkout or use this controller's own executable for same-platform hosts"
	case errors.Is(err, sshconn.ErrDeployDisabled):
		return appwire.HostDiagnosticCodeDeployDisabled,
			fmt.Sprintf("deploying is disabled on this controller, so host %q cannot be updated", hostName)
	case errors.Is(err, sshconn.ErrOwnExecutableCannotServe):
		return appwire.HostDiagnosticCodeCrossPlatformNoSource,
			fmt.Sprintf("this controller's binary cannot serve host %q's OS/architecture and no build source is configured", hostName)
	case errors.Is(err, sshconn.ErrDeployArtifactUnusable):
		return appwire.HostDiagnosticCodeDeployFailed,
			fmt.Sprintf("the selected deploy artifact cannot be used for host %q; check -deploy-binary and retry", hostName)
	case errors.Is(err, sshconn.ErrDeployUnstamped):
		return appwire.HostDiagnosticCodeDeployFailed,
			fmt.Sprintf("the build installed on host %q did not match the expected revision", hostName)
	}

	if data, ok := hubcore.TypedWireErrorData(err); ok && data.EvenerErrorInfo == appwire.ErrorStaleEntry {
		return appwire.HostDiagnosticCodeStaleEntry,
			fmt.Sprintf("host %q's configuration changed after this operation was confirmed; start a new operation", hostName)
	}

	// SSH's own diagnostics arrive on the bridge's stderr, so the failure class
	// is named by the stderr text the bridge wrapped; the sentinel alone cannot
	// tell a refused host key from an unreachable host.
	if errors.Is(err, sshconn.ErrSSHAuth) || errors.Is(err, sshconn.ErrSSHStart) {
		switch {
		case strings.Contains(raw, "Host key verification failed"):
			return appwire.HostDiagnosticCodeSSHHostKey,
				fmt.Sprintf("host %q's SSH host key is not trusted; verify the server key and update the controller account's SSH known_hosts", hostName)
		case strings.Contains(raw, "Permission denied ("), strings.Contains(raw, "Too many authentication failures"):
			return appwire.HostDiagnosticCodeSSHAuth,
				fmt.Sprintf("SSH authentication to host %q was refused; edit the host's credentials and retry", hostName)
		case strings.Contains(raw, "No route to host"),
			strings.Contains(raw, "Connection refused"),
			strings.Contains(raw, "Operation timed out"),
			strings.Contains(raw, "Connection timed out"),
			strings.Contains(raw, "Could not resolve hostname"):
			return appwire.HostDiagnosticCodeSSHUnreachable,
				fmt.Sprintf("host %q could not be reached over SSH; check the host's address and network", hostName)
		}
		if errors.Is(err, sshconn.ErrSSHAuth) {
			return appwire.HostDiagnosticCodeSSHAuth,
				fmt.Sprintf("SSH authentication to host %q failed; edit the host's credentials and retry", hostName)
		}
		return appwire.HostDiagnosticCodeUnknown, sshStartStepSummary(hostName, raw)
	}

	switch {
	case errors.Is(err, sshconn.ErrRestart):
		return appwire.HostDiagnosticCodeRestartFailed,
			fmt.Sprintf("restarting the hub on host %q failed or could not be verified", hostName)
	case errors.Is(err, sshconn.ErrDeploy):
		return appwire.HostDiagnosticCodeDeployFailed,
			fmt.Sprintf("deploying the build to host %q failed", hostName)
	}

	return appwire.HostDiagnosticCodeUnknown, unknownDiagnosticSummary(hostName, raw)
}

// isLaunchCheckExecutionFailure reports whether a launch-check failure wrapped
// in ErrEndpointMigration came from a binary the remote shell could not execute
// (POSIX exit 126, permission denied, or exec format error) rather than an
// older executable rejecting an unsupported command.
func isLaunchCheckExecutionFailure(err error, raw string) bool {
	if !errors.Is(err, sshconn.ErrLaunchCheckFailed) {
		return false
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 126 {
		return true
	}
	return strings.Contains(raw, "Permission denied") ||
		strings.Contains(raw, "Exec format error") ||
		strings.Contains(raw, "cannot execute")
}

// sshStartStepSummary produces a concise summary for an unmatched ErrSSHStart
// failure, naming the remote step when sshRunFailure supplied one, while
// keeping the exit status and stderr in Detail.
func sshStartStepSummary(hostName, raw string) string {
	marker := fmt.Sprintf("host %q ", hostName)
	if _, rest, found := strings.Cut(raw, marker); found {
		if step, _, ok := strings.Cut(rest, ":"); ok {
			step = strings.TrimSpace(step)
			if step != "" && len(step) <= 60 && !strings.ContainsAny(step, "\r\n") {
				return fmt.Sprintf("SSH %s failed on host %q", step, hostName)
			}
		}
	}
	return fmt.Sprintf("starting the SSH command on host %q failed", hostName)
}

// unknownDiagnosticSummary is the fallback summary: the first line of the
// error with transport prefixes stripped and bounded concisely, so wrapped
// command output never spills inline while verbatim text survives in Detail.
func unknownDiagnosticSummary(hostName, raw string) string {
	text := strings.TrimSpace(raw)
	if line, _, found := strings.Cut(text, "\n"); found {
		text = strings.TrimSpace(line)
	}
	if line, _, found := strings.Cut(text, "\r"); found {
		text = strings.TrimSpace(line)
	}
	for {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(text, "sshconn:"), "run failed:")
		if trimmed == text {
			break
		}
		text = strings.TrimSpace(trimmed)
	}
	if text == "" {
		return fmt.Sprintf("host %q failed with an unclassified error", hostName)
	}
	return truncateDiagnosticDetail(text, 200)
}

// truncateDiagnosticDetail bounds text to maxBytes. The result is always valid
// UTF-8: an invalid value is converted first, then an oversized value is cut on
// a rune boundary, reserving room for the truncation suffix inside the bound.
func truncateDiagnosticDetail(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\uFFFD")
	}
	if len(text) <= maxBytes {
		return text
	}
	suffix := diagnosticTruncationSuffix
	budget := maxBytes - len(suffix)
	if budget < 0 {
		suffix = ""
		budget = maxBytes
	}
	for budget > 0 && !utf8.RuneStart(text[budget]) {
		budget--
	}
	return text[:budget] + suffix
}

// CloneDiagnostic copies a diagnostic so a projected row or stored result
// cannot alias the value another consumer holds.
func CloneDiagnostic(diag *appwire.HostDiagnostic) *appwire.HostDiagnostic {
	return hostops.CloneDiagnostic(diag)
}

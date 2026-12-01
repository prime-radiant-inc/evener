package sshconn

// The 04b deploy/restart entry points the deploy pipeline's operation workers
// call (deploy pipeline 08b §6). The hub's `deploy` and `restart` handlers own
// admission, the token, dedup and the durable record; once the record exists
// its worker runs these. They are deliberately the same code paths `Ensure`
// drives — the same guards, the same refusals, the same resolved-target
// persistence — with the caller holding the host's per-host gate instead of the
// attach ladder (Manager.TryAcquire is the gate).
//
// Neither entry point acquires the gate: the caller already holds it (the gate
// is the same non-reentrant per-host lock), and re-acquiring it would deadlock.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// effectBinding outlives the worker that authorized an unfinished effect. The
// validator owns copied hub-entry facts, not an attempt context. An explicit
// deployment also retains its journal ID for a later correlated supersession.
// Automatic recovery retains this immutable value, even under a new record.
type effectBinding struct {
	registration hostreg.Host
	validate     func() error
	operationID  string
}

var errEntryBinding = errors.New("sshconn: pending effect entry validation refused")

func newEffectBinding(host hostreg.Host, validate func() error) *effectBinding {
	if validate == nil {
		return nil // Ordinary automatic operations have no explicit entry binding.
	}
	host.Roots = slices.Clone(host.Roots)
	return &effectBinding{registration: host, validate: validate}
}

func (m *Manager) checkEffectBinding(binding *effectBinding) error {
	if binding == nil {
		return nil
	}
	if m.reg == nil || !m.reg.SameRegistration(binding.registration.Name, binding.registration) {
		return fmt.Errorf("%w: %q", ErrHostNotFound, binding.registration.Name)
	}
	if err := binding.validate(); err != nil {
		return fmt.Errorf("%w: %w", errEntryBinding, err)
	}
	return nil
}

// Only a fresh admitted Restart reaches this producer. Validate its new entry
// before renewing, and never carry old work into a different registration.
// A nil validator does not renew an existing binding.
func (m *Manager) renewRestartBinding(host hostreg.Host, validate func() error) (*effectBinding, error) {
	pending := m.pendingRestart(host.Name)
	if pending.binding != nil && !hostreg.SameRegistration(pending.binding.registration, host) {
		return nil, fmt.Errorf("%w: %q", ErrHostNotFound, host.Name)
	}
	binding := newEffectBinding(host, validate)
	if binding == nil {
		return pending.binding, nil
	}
	if err := m.checkEffectBinding(binding); err != nil {
		return nil, err
	}
	if pending.binding != nil {
		binding.operationID = pending.binding.operationID
	}
	m.mu.Lock()
	if pending.active() {
		pending.binding = binding
		m.pendingRestarts[host.Name] = pending
	}
	m.mu.Unlock()
	return binding, nil
}

// DeploymentJournal identifies an explicit deployment's existing progress
// journal. Supersede must durably correlate the prior operation before the
// validated new intent replaces it at the write boundary. Ordinary callers
// pass a nil journal and keep the existing recovery behavior.
type DeploymentJournal struct {
	OperationID string
	Supersede   func(priorOperationID string) error
}

// DeployForOperation runs the 04b deploy path against host under the caller's
// held gate and returns the resolved install target plus the launch-contract
// facts re-read after the install. It performs exactly what ensureOnce's deploy
// step plus its immediate guards perform:
//
//   - `m.deploy` itself: the terminal dirty-controller refusal, source and
//     revision verification, the push's atomic temp-plus-rename install with
//     its byte-count integrity check (or the pinned installer fallback), and
//     the resolved-target return;
//   - the resolved target is recorded as host.EvenerPath and remembered across
//     attempts (setResolvedTarget), so the restart, health verification and
//     later attaches address the binary that was actually installed;
//   - the launch contract is re-read on disk and judged (deployedBuildNotStamped):
//     an artifact that is not this controller's build is the terminal
//     unstamped-build refusal, exactly as in the attach ladder.
//
// The phase is bounded by the deploy limit, and the caller's context (the
// operation worker's controller-lifetime context) cancels it.
func (m *Manager) DeployForOperation(ctx context.Context, host hostreg.Host, facts Preflight, restart bool, beforeMutation func() error, journal *DeploymentJournal) (string, Preflight, error) {
	return m.DeployForOperationWithSpec(ctx, host, facts, restart, beforeMutation, journal, DeployTargetSpec{})
}

// DeployForOperationWithSpec is DeployForOperation narrowed to a confirmed
// operation plan. The zero DeployTargetSpec is exactly DeployForOperation's
// behavior, so existing callers keep the original path.
func (m *Manager) DeployForOperationWithSpec(ctx context.Context, host hostreg.Host, facts Preflight, restart bool, beforeMutation func() error, journal *DeploymentJournal, spec DeployTargetSpec) (string, Preflight, error) {
	registered := host
	if spec.TargetPath != "" {
		if strings.TrimSpace(host.EvenerPath) == "" {
			host.EvenerPath = spec.TargetPath
		}
		m.setResolvedTarget(host.Name, spec.TargetPath)
	}
	intent := m.deploymentIntent(restart, hubIdentity{})
	if spec.ExpectedVersion != "" {
		intent.expectedVersion = spec.ExpectedVersion
	}
	if spec.ExpectedGitSHA != "" {
		intent.expectedGitSHA = spec.ExpectedGitSHA
	} else if spec.AllowChannelTip {
		// A mutable channel tip may sit ahead of this controller's snapshot
		// SHA; clear the controller pin so the accepted channel commit governs.
		intent.expectedGitSHA = ""
	}
	if spec.PredecessorStartedAt != nil {
		intent.replaced.startedAt = *spec.PredecessorStartedAt
	}
	if spec.SkipOwnerProbe {
		intent.selected = nil
		intent.command = ""
	}
	intent.binding = newEffectBinding(registered, beforeMutation)
	if journal != nil && intent.binding != nil {
		intent.binding.operationID = journal.OperationID
		prior := m.pendingRestart(host.Name)
		if prior.active() && prior.binding != nil && prior.binding.operationID != "" && prior.binding.operationID != journal.OperationID && journal.Supersede != nil {
			if !hostreg.SameRegistration(prior.binding.registration, registered) {
				return "", facts, fmt.Errorf("%w: %q", ErrHostNotFound, host.Name)
			}
			if err := m.checkEffectBinding(intent.binding); err != nil {
				return "", facts, err
			}
			if facts.ExecutableMissing {
				return "", facts, endpointMigration(host)
			}
			return m.deployForOperationWithSpec(ctx, host, facts, intent, func() error {
				if err := m.checkEffectBinding(intent.binding); err != nil {
					return err
				}
				return journal.Supersede(prior.binding.operationID)
			}, spec)
		}
	}
	return m.deployForOperationWithSpec(ctx, host, facts, intent, nil, spec)
}

func (m *Manager) deployForOperation(ctx context.Context, host hostreg.Host, facts Preflight, intent pendingRestartState, supersede func() error) (string, Preflight, error) {
	return m.deployForOperationWithSpec(ctx, host, facts, intent, supersede, DeployTargetSpec{})
}

func (m *Manager) deployForOperationWithSpec(ctx context.Context, host hostreg.Host, facts Preflight, intent pendingRestartState, supersede func() error, spec DeployTargetSpec) (string, Preflight, error) {
	deployCtx, cancel := context.WithTimeout(ctx, m.opts.deployLimit())
	defer cancel()
	wrote := false
	if spec.AllowLegacyPredecessor {
		// One-time legacy SSH upgrades do not retain mid-drop recovery state in
		// pendingRestarts; clearing after a started write prevents a dropped
		// legacy install from wedging ordinary Connect or Restart recovery.
		defer func() {
			if wrote {
				m.clearPendingRestart(host.Name)
			}
		}()
	}
	beforeWrite := func(target string) error {
		if !spec.SkipOwnerProbe && intent.restart && intent.replaced.startedAt.IsZero() && intent.command == "" {
			intent.replaced, _ = m.probeRunningHub(deployCtx, host, facts)
		}
		if supersede != nil {
			// The supersession callback already validated the binding and appended
			// the journal note. Publication below cannot fail after that note.
			m.recordDeploymentWithSpec(host.Name, intent, target, spec.SkipOwnerProbe)
			wrote = true
			return nil
		}
		if err := m.deploymentRecorderWithSpec(host.Name, intent, spec.SkipOwnerProbe)(target); err != nil {
			return err
		}
		wrote = true
		return nil
	}
	retained := m.pendingRestart(host.Name)
	outcome, err := m.deploySelectedWithOutcome(deployCtx, host, facts, deployOpts{
		realEndpointAuthority: supersede == nil && !spec.SkipOwnerProbe && retained.deployment && retained.selected != nil,
		supersede:             supersede,
		record:                beforeWrite,
		spec:                  spec,
	})
	if err != nil {
		return "", facts, err
	}
	after, err := m.completeDeployLegWithSpec(deployCtx, &host, facts, outcome.target, intent.expectedVersion, intent.restart, &spec, outcome.acceptedTip)
	if err != nil {
		return "", facts, err
	}
	return outcome.target, after, nil
}

// RestartResult preserves the selected build and original predecessor across
// recovery, so a worker reattaching afterward does not restart the replacement
// again or compare it against itself. Zero ReplacedStartedAt is unknown, not
// proof of replacement.
type RestartResult struct {
	TargetVersion     string
	ReplacedStartedAt time.Time
	// StartedAt identifies the verified successor for an owned startup or a
	// replacement whose predecessor start time is unknown. It is not a predecessor.
	StartedAt time.Time
}

// RecoverDeploymentForRestart completes an already-authorized deployment or
// recorded command under a fresh Restart worker's hold. It accepts that request's
// validated entry before attachment could replay the old binding. Attachment
// cannot precede deployment repair either, as its contract guard may refuse it.
// A nil result leaves ordinary standalone Restart on its attach-first,
// non-deployment path.
func (m *Manager) RecoverDeploymentForRestart(ctx context.Context, host hostreg.Host, holder hostops.Holder, beforeMutation func() error) (*RestartResult, error) {
	if !m.hostGateHeldBy(host.Name, holder) {
		return nil, fmt.Errorf("%w: host %q; deployment recovery requires the caller's hold", hostops.ErrGateNotHeld, host.Name)
	}
	if m.reg == nil || !m.reg.SameRegistration(host.Name, host) {
		return nil, fmt.Errorf("%w: %q", ErrHostNotFound, host.Name)
	}
	if pending := m.pendingRestart(host.Name); !pending.active() {
		return nil, nil
	}
	if !m.beginEnsure() {
		return nil, ErrManagerClosed
	}
	defer m.ensureWG.Done()
	recoveryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopClose := context.AfterFunc(m.baseCtx, cancel)
	defer stopClose()
	probeCtx, stopProbe := context.WithTimeout(recoveryCtx, m.opts.attemptLimit())
	resolved := host
	m.applyResolvedTarget(&resolved)
	preflight, err := m.collectPreflight(probeCtx, resolved)
	stopProbe()
	if err != nil {
		return nil, err
	}
	// Preserve host/environment refusals above, but let the authorized deployment
	// repair preflight.launchErr. The restart path re-reads and validates the
	// selected executable and retains the original build pin and predecessor.
	result, err := m.restartForOperation(recoveryCtx, host, preflight.facts, beforeMutation)
	return &result, err
}

// RestartForOperation runs the 04b restart path against host under the caller's
// held gate: the same user-versus-system unit decision and proven-replacement
// wait `ensureOnce`'s restart step runs (restartHub), including the recorded
// restart a failed attempt leaves for the next Ensure. The phase is bounded by
// the deploy limit.
//
// The hub's restart worker owns the post-restart reattach and re-probe
// (deploy pipeline §6's post-operation refresh); this call ends once the
// replacement is proven healthy. It returns the selected target version for
// that refresh, which may differ from the predecessor's version when this
// restart completes a pending deployment. The target is captured before the
// restart, never inferred from the replacement's health response.
// beforeMutation revalidates the worker's bound entry before each execution
// phase, including replacement after an installation repair within this call.
func (m *Manager) RestartForOperation(ctx context.Context, host hostreg.Host, facts Preflight, beforeMutation func() error) (string, error) {
	result, err := m.restartForOperationWithMode(ctx, host, facts, beforeMutation, false)
	return result.TargetVersion, err
}

// RestartLegacyWithResultForOperation restarts a host after an explicitly
// confirmed legacy-ssh-upgrade installation: the proven running predecessor is
// established and revalidated through lock/service, user, executable, and
// config checks while permitted to predate hub_endpoint_schema, and the
// successor must still serve the current endpoint schema.
func (m *Manager) RestartLegacyWithResultForOperation(ctx context.Context, host hostreg.Host, facts Preflight, beforeMutation func() error) (RestartResult, error) {
	return m.restartForOperationWithMode(ctx, host, facts, beforeMutation, true)
}

// CheckInstalledProtocol re-reads the launch contract of the selected remote
// executable, refuses before mutation when it speaks a newer AppWire protocol
// than this controller, and returns the staged executable's build version so
// standalone in-place restarts bind their expected target before exec.
func (m *Manager) CheckInstalledProtocol(ctx context.Context, host hostreg.Host, facts Preflight) (string, error) {
	m.applyResolvedTarget(&host)
	fresh, err := m.reReadLaunchContract(ctx, host, facts)
	if fresh.LaunchCheckKnown && appwire.NewerProtocolVersion(fresh.Protocol) {
		return "", fmt.Errorf("%w: host %q's installed executable speaks %q, newer than this controller's %q; update the controller instead of downgrading the host",
			ErrHostProtocolNewer, host.Name, fresh.Protocol, appwire.ProtocolVersion)
	}
	if err != nil {
		return "", err
	}
	return fresh.Version, nil
}

// ValidateEndpointConfig runs the selected remote executable's read-only
// `hub endpoint --json` check under the deploy phase limit so a malformed
// remote hub.toml refuses before an in-place restart takes a healthy hub
// offline.
func (m *Manager) ValidateEndpointConfig(ctx context.Context, host hostreg.Host, facts Preflight) error {
	checkCtx, cancel := context.WithTimeout(ctx, m.opts.deployLimit())
	defer cancel()
	_, err := m.resolveHostEndpoint(checkCtx, host, facts)
	return err
}

// HostServiceManaged reports whether the selected running hub on host is
// supervised by a systemd unit or launchd job that sshconn's supervisor-aware
// restart path manages. Standalone restarts route service-managed hubs through
// SSH so service unit/plist environment updates (such as EnvironmentFile edits)
// take effect, while ad-hoc hubs keep fast in-place exec.
func (m *Manager) HostServiceManaged(ctx context.Context, host hostreg.Host, facts Preflight) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, m.opts.deployLimit())
	defer cancel()
	report, err := m.resolveHostEndpoint(checkCtx, host, facts)
	if err != nil {
		return false, err
	}
	if report.Running == nil || report.Running.PID <= 0 {
		return true, nil
	}
	pid := strconv.Itoa(report.Running.PID)
	switch facts.OS {
	case "linux":
		out, err := m.ownerRead(checkCtx, host, "cat /proc/"+pid+"/cgroup")
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		}
		return cgroupHasEvenerHubService(out), nil
	case "darwin":
		out, err := m.ownerRead(checkCtx, host, "launchctl list")
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return true, nil
		}
		return launchctlListsEvenerHubPID(out, pid), nil
	default:
		return true, nil
	}
}

func cgroupHasEvenerHubService(out []byte) bool {
	for _, component := range strings.FieldsFunc(string(out), func(r rune) bool { return r == '/' || r == '\n' }) {
		if strings.HasSuffix(component, ".service") && isEvenerHubName(component) {
			return true
		}
	}
	return false
}

func launchctlListsEvenerHubPID(out []byte, pid string) bool {
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == pid && isEvenerHubName(fields[2]) {
			return true
		}
	}
	return false
}

// ResolveRemotePath canonicalizes target on host through the same remote link
// resolver ownership checks use, so symlinked aliases to the same executable
// compare equal while distinct installations stay distinct.
func (m *Manager) ResolveRemotePath(ctx context.Context, host hostreg.Host, target string) (string, error) {
	return m.resolveRemotePath(ctx, host, target)
}

// ResolveCreateTarget canonicalizes the path at which a push deploy would
// create target on host when target does not exist yet (and is not a dangling
// symlink or directory) under an existing parent directory.
func (m *Manager) ResolveCreateTarget(ctx context.Context, host hostreg.Host, target string) (string, error) {
	return m.resolveCreateTarget(ctx, host, target, nil)
}

// ResolveSymlinkAlias resolves target only when target itself is a symlink
// whose canonical file lies in a different physical directory than target's
// parent directory (matching deployInstallerWithSpec's EVENER_SHARE_BINDIR rule).
func (m *Manager) ResolveSymlinkAlias(ctx context.Context, host hostreg.Host, target string) (string, error) {
	return m.resolveSymlinkAlias(ctx, host, target)
}

// MarkInPlaceRestartDispatched records that the hub's own restart RPC was sent.
// The intent stays active (and unverified) so ensureOnce attaches to the
// restarted hub directly instead of running a duplicate SSH restart leg.
func (m *Manager) MarkInPlaceRestartDispatched(name string, holder hostops.Holder) error {
	if !m.hostGateHeldBy(name, holder) {
		return fmt.Errorf("%w: host %q; marking an in-place restart requires the caller's hold", hostops.ErrGateNotHeld, name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pendingRestarts[name]
	if !pending.active() {
		// Standalone restarts run without a prior deployment intent.
		// Fabricating an empty-version intent here would later leave
		// RetainStartupRecoveryForOperation with an unprovable
		// expectedVersion == "" that wedges automatic reconnect.
		return nil
	}
	pending.inPlaceDispatched = true
	m.pendingRestarts[name] = pending
	return nil
}

// ClearPendingRestartForOperation drops the intent only after its own
// verification proved the replacement healthy.
func (m *Manager) ClearPendingRestartForOperation(name string, holder hostops.Holder) error {
	if !m.hostGateHeldBy(name, holder) {
		return fmt.Errorf("%w: host %q; clearing an in-place restart requires the caller's hold", hostops.ErrGateNotHeld, name)
	}
	m.clearPendingRestart(name)
	return nil
}

// RetainStartupRecoveryForOperation converts an unverified in-place restart
// into a start intent, so the supervisor's reconnect loop recovers an ad-hoc
// hub that crashed instead of stranding it. For a standalone in-place restart
// with no prior deployment intent, it records an entry-bound start intent when
// expectedVersion is known, and remains a no-op when expectedVersion is empty
// so reconnect never wedges on an unprovable build label.
func (m *Manager) RetainStartupRecoveryForOperation(host hostreg.Host, holder hostops.Holder, expectedVersion string, beforeMutation func() error) error {
	if !m.hostGateHeldBy(host.Name, holder) {
		return fmt.Errorf("%w: host %q; retaining startup recovery requires the caller's hold", hostops.ErrGateNotHeld, host.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pendingRestarts[host.Name]
	if !pending.active() {
		if expectedVersion == "" {
			return nil
		}
		m.pendingRestarts[host.Name] = pendingRestartState{
			start:           true,
			expectedVersion: expectedVersion,
			binding:         newEffectBinding(host, beforeMutation),
		}
		return nil
	}
	pending.start = true
	pending.deployment = false
	pending.inPlaceDispatched = false
	if pending.expectedVersion == "" && expectedVersion != "" {
		pending.expectedVersion = expectedVersion
	}
	m.pendingRestarts[host.Name] = pending
	return nil
}

func (m *Manager) restartForOperation(ctx context.Context, host hostreg.Host, facts Preflight, beforeMutation func() error) (RestartResult, error) {
	return m.restartForOperationWithMode(ctx, host, facts, beforeMutation, false)
}

func (m *Manager) restartForOperationWithMode(ctx context.Context, host hostreg.Host, facts Preflight, beforeMutation func() error, allowLegacyPredecessor bool) (RestartResult, error) {
	binding, err := m.renewRestartBinding(host, beforeMutation)
	if err != nil {
		return RestartResult{}, err
	}
	restartCtx, cancel := context.WithTimeout(ctx, m.opts.deployLimit())
	defer cancel()
	registration := host
	m.applyResolvedTarget(&host)
	if pending := m.pendingRestart(host.Name); pending.selected != nil {
		if err := checkSelectedRestartRegistration(host, pending.selected.host); err != nil {
			return RestartResult{}, err
		}
	}
	// Refresh is read-only. A refusal may not suppress independent proof of an
	// already-completed effect, but still guards every execution path below.
	facts, err = m.reReadLaunchContract(restartCtx, host, facts)
	if pending := m.pendingRestart(host.Name); err != nil && pending.selected != nil && !pending.deployment {
		if successor, complete, err := m.proveSelectedRestartComplete(restartCtx, host, facts, pending); err != nil {
			return RestartResult{}, err
		} else if complete {
			result := RestartResult{TargetVersion: pending.expectedVersion, ReplacedStartedAt: pending.replaced.startedAt}
			if pending.start || result.ReplacedStartedAt.IsZero() {
				result.StartedAt = successor.report.Running.StartedAt
			}
			m.clearPendingRestart(host.Name)
			if ch := m.currentChannel(host.Name); ch != nil && ch.MatchesRegistration(registration) {
				ch.markLost()
			}
			return result, nil
		}
	}
	// Attachment proves the running hub's protocol, not the executable that
	// will replace it. Cached facts cannot settle a pending installation either.
	if facts.LaunchCheckKnown && appwire.NewerProtocolVersion(facts.Protocol) {
		return RestartResult{}, fmt.Errorf("%w: host %q's installed executable speaks %q, newer than this controller's %q; update the controller instead of downgrading the host",
			ErrHostProtocolNewer, host.Name, facts.Protocol, appwire.ProtocolVersion)
	}
	pending := m.authorizeDeploymentRestart(host.Name)
	if pending.deployment && (err != nil || pending.needsDeployment(facts)) {
		// This explicit Restart authorizes replacement even when the unfinished
		// deployment was deploy-only. Finish its write before replacing its marker.
		// An unusable contract must not block this already-authorized repair;
		// deployForOperation validates both the installed contract and exact build.
		cancel()
		repair := DeployTargetSpec{}
		if pending.skipOwnerProbe {
			// A SkipOwnerProbe deployment never resolved a live owner; its
			// recorded target is the whole binding. Re-resolving the endpoint
			// would require a launch contract the repair exists to replace.
			repair.SkipOwnerProbe = true
		}
		_, facts, err = m.deployForOperationWithSpec(ctx, host, facts, pending, nil, repair)
		m.applyResolvedTarget(&host)
		// Deployment and the ensuing restart retain their separate phase budgets.
		restartCtx, cancel = context.WithTimeout(ctx, m.opts.deployLimit())
		defer cancel()
	}
	if err != nil && (pending.deployment || pending.command == "") {
		return RestartResult{}, err
	}
	pending = m.pendingRestart(host.Name)
	version, pin := expectedServedBuild(facts, m.opts.controllerVersion())
	if pending.active() {
		version, pin = pending.expectedVersion, pending.expectedGitSHA
	}
	result := RestartResult{TargetVersion: version, ReplacedStartedAt: pending.replaced.startedAt}
	if err != nil {
		return result, err
	}
	if pending.selected == nil {
		if err := pending.validateExecutable(host.Name, facts); err != nil {
			return result, err
		}
	}
	var started bool
	if pending.selected != nil {
		started, err = m.recoverSelectedRestartWithStart(restartCtx, host, facts, &pending, true)
	} else {
		if err := m.checkEffectBinding(binding); err != nil {
			return result, err
		}
		var owner selectedOwner
		var resolveErr error
		if allowLegacyPredecessor {
			owner, resolveErr = m.resolveOwnedEndpointLegacy(restartCtx, host, facts)
		} else {
			owner, resolveErr = m.resolveOwnedEndpoint(restartCtx, host, facts)
		}
		if resolveErr != nil {
			return result, fmt.Errorf("%w: %w", ErrRestart, resolveErr)
		}
		running, _ := identityFromReport(owner.report)
		if !pending.active() {
			result.ReplacedStartedAt = running.startedAt
		}
		previous := pending
		pending, err = m.prepareAndStoreRestart(restartCtx, host, facts, owner, version, pin, previous.restartPredecessor(running), binding)
		if err != nil {
			return result, err
		}
		if allowLegacyPredecessor {
			// Clear the transient legacy restart intent on exit so a mid-restart
			// SSH drop does not leave a legacy selected owner in pendingRestarts.
			defer m.clearPendingRestart(host.Name)
		}
		started = pending.start
		if err = m.checkEffectBinding(binding); err != nil {
			m.storePendingRestart(host.Name, previous)
			return result, err
		}
		err = m.restartPreparedSelectedPending(restartCtx, host, facts, &pending, owner.pid != "0", previous)
	}
	if err != nil {
		return result, err
	}
	if started || result.ReplacedStartedAt.IsZero() {
		final, finalErr := m.resolveOwnedEndpoint(restartCtx, host, facts)
		actual, known := identityFromReport(final.report)
		if finalErr != nil || !known || actual.startedAt.IsZero() || !selectedSuccessor(final, *pending.selected, pending.nextEnv, version, pin) {
			pending.start, pending.deployment = true, false
			m.storePendingRestart(host.Name, pending)
			return result, fmt.Errorf("%w: host %q startup identity could not be verified", ErrRestart, host.Name)
		}
		result.StartedAt = actual.startedAt
	}
	// Health has proved the replacement. The predecessor's SSH reader may not
	// have observed EOF yet, so make reattach replace its channel immediately.
	if ch := m.currentChannel(host.Name); ch != nil && ch.MatchesRegistration(registration) {
		ch.markLost()
	}
	return result, nil
}

package hub

// evener/host/plan (deploy pipeline 08b §6, §10): the planning read that mints
// the single-use confirmation token evener/host/deploy consumes. It is a
// mutation — the mint is a durable store write — so it admits exactly like the
// host settings mutations: the edge's AuthGuard admits the connection, and the
// handler registers through hostManageHandler, the same
// controller-local origin guard add/update/remove register through, so a peer
// hub calling over its attach bridge can never plan against this hub's hosts.
//
// This handler builds the plan's shape and its token AND fences them: the
// ungated facts refresh runs first with nothing held, then the per-host gate is
// try-acquired once and held through the durable probe-epoch write, the gated
// running-state probe, the under-gate re-checks, the mint, and the return
// (§5's gate-first order, §6 step 2). The probe epoch is the fencing-shaped
// durable record that authorizes exactly the bounded probe window; the mint
// supersedes it, a refusal deletes it, and boot deletes an epoch-only row
// silently. The last-known publication and the operation store's dedup/consume
// half remain the slices that own them (§6 steps 3-4, §10): where this handler
// needs one it goes through a seam and reports the arm the missing half
// produces, never a stand-in that would answer as if the work had happened.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/hubendpoint"
)

// errPlanHandlerAbsent marks a running-state probe refused because the remote
// build predates the deploy pipeline's probe handler (§6 step 2's
// `handler-absent` arm). It is not a probe failure: nothing about the host is
// wrong, and retrying the same plan cannot change the answer until the host is
// migrated. The seam classifies it, so the handler never has to guess from
// prose.
var errPlanHandlerAbsent = errors.New("hub: the remote hub predates the deploy pipeline's running handler")

// PlanHandlerAbsentError is how a probe seam outside this package reports the
// §6 `handler-absent` arm — a remote build that predates the deploy pipeline's
// running handler. A seam wraps it (or returns it directly) to answer
// errors.Is against errPlanHandlerAbsent, which the handler classifies on.
type PlanHandlerAbsentError struct{}

func (PlanHandlerAbsentError) Error() string { return errPlanHandlerAbsent.Error() }

// Unwrap makes every handler-absent refusal answer errors.Is against
// errPlanHandlerAbsent.
func (PlanHandlerAbsentError) Unwrap() error { return errPlanHandlerAbsent }

// planNoTokenTerminal is §10's reason table: the arms a retry cannot clear on
// its own are terminal; the five retryable arms (unattached, refresh-failed,
// probe-failed, handler-absent, remnant-open) name conditions the next plan can
// find changed. The table is also §10's closed reason set: a reason outside it
// is a programming error in this package, refused rather than rendered with a
// wrong flag.
var planNoTokenTerminal = map[string]bool{
	appwire.HostPlanReasonUnattached:                false,
	appwire.HostPlanReasonRefreshFailed:             false,
	appwire.HostPlanReasonProbeFailed:               false,
	appwire.HostPlanReasonHandlerAbsent:             false,
	appwire.HostPlanReasonEndpointMigration:         false,
	appwire.HostPlanReasonRemnantOpen:               false,
	appwire.HostPlanReasonTargetPathMismatch:        false,
	appwire.HostPlanReasonControllerRestartRequired: false,
	appwire.HostPlanReasonControllerDirty:           true,
	appwire.HostPlanReasonDeployDisabled:            true,
	appwire.HostPlanReasonTargetUnwritable:          true,
	appwire.HostPlanReasonTargetMissingPrereq:       true,
	appwire.HostPlanReasonTargetUnitFindings:        true,
	appwire.HostPlanReasonCrossPlatformNoSource:     true,
}

func planNoToken(reason, message string, attached bool, remnantID string) (appwire.HostPlanResult, error) {
	return planNoTokenWithDiagnostic(reason, message, "", attached, remnantID, nil)
}

// planNoTokenWithDiagnostic builds §10's no-token arm alongside its structured
// classification when reason belongs to the closed diagnostic vocabulary.
func planNoTokenWithDiagnostic(reason, message, detail string, attached bool, remnantID string, heal *appwire.HostHealAction) (appwire.HostPlanResult, error) {
	terminal, known := planNoTokenTerminal[reason]
	if !known {
		return appwire.HostPlanResult{}, fmt.Errorf("hub: %q is not a plan no-token reason", reason)
	}
	switch {
	case reason == appwire.HostPlanReasonRemnantOpen && remnantID == "":
		return appwire.HostPlanResult{}, fmt.Errorf("hub: the %q arm needs the remnant it names", reason)
	case reason != appwire.HostPlanReasonRemnantOpen && remnantID != "":
		return appwire.HostPlanResult{}, fmt.Errorf("hub: the %q arm carries remnant %q, which §10 reserves for %q",
			reason, remnantID, appwire.HostPlanReasonRemnantOpen)
	}
	return appwire.HostPlanResult{HostPlanNoToken: &appwire.HostPlanNoToken{
		Outcome: appwire.HostPlanOutcomeNoToken,
		StaleFacts: appwire.HostPlanStaleFacts{
			Message:  message,
			Attached: attached,
			Reason:   reason,
		},
		Terminal:   terminal,
		RemnantID:  remnantID,
		Diagnostic: hostPlanDiagnostic(reason, message, detail, heal),
	}}, nil
}

// hostPlanDiagnostic maps a no-token reason onto the closed diagnostic
// vocabulary. Reasons outside that set carry no diagnostic unless an explicit
// target-missing-prereq edit-host heal was attached.
func hostPlanDiagnostic(reason, summary, detail string, heal *appwire.HostHealAction) *appwire.HostDiagnostic {
	code := ""
	switch reason {
	case appwire.HostPlanReasonTargetPathMismatch:
		code = appwire.HostDiagnosticCodeEvenerPathMismatch
	case appwire.HostPlanReasonControllerRestartRequired:
		code = appwire.HostDiagnosticCodeControllerRestartRequired
	case appwire.HostPlanReasonEndpointMigration, appwire.HostPlanReasonHandlerAbsent:
		code = appwire.HostDiagnosticCodeOldRemoteBinary
	case appwire.HostPlanReasonDeployDisabled:
		code = appwire.HostDiagnosticCodeDeployDisabled
	case appwire.HostPlanReasonCrossPlatformNoSource:
		code = appwire.HostDiagnosticCodeCrossPlatformNoSource
	case appwire.HostPlanReasonControllerDirty:
		code = appwire.HostDiagnosticCodeControllerDirty
	case appwire.HostPlanReasonTargetMissingPrereq:
		if heal == nil {
			return nil
		}
		code = appwire.HostDiagnosticCodeInvalidHostConfig
	default:
		return nil
	}
	if detail == "" {
		detail = summary
	}
	return &appwire.HostDiagnostic{Code: code, Summary: summary, Detail: detail, Heal: heal}
}

// hostEntryFingerprint is §3's host-own-entry fingerprint for one effective
// entry: a canonical digest over the entry's configured, operator-authored
// fields. The registry's machine-managed identity (generation, incarnation id,
// presence epoch) is deliberately outside it — the token binds that pair
// separately, and the fingerprint must not move when a receipt write or an
// unrelated host's mutation lands (registry spec 08 §6's fingerprint
// semantics).
func hostEntryFingerprint(entry hostreg.Host) string {
	canonical, err := json.Marshal(struct {
		Name       string   `json:"name"`
		SSH        string   `json:"ssh"`
		User       string   `json:"user"`
		EvenerPath string   `json:"evener_path"`
		ConfigPath string   `json:"config_path"`
		Addr       string   `json:"addr"`
		Roots      []string `json:"roots"`
		KeyPath    string   `json:"key_path"`
	}{entry.Name, entry.SSH, entry.User, entry.EvenerPath, entry.ConfigPath, entry.Addr, rootsOrEmpty(entry.Roots), entry.KeyPath})
	if err != nil {
		// A struct of strings cannot fail to marshal; a digest-less entry must
		// never be mistaken for a fingerprinted one, so the empty string is the
		// documented "no fingerprint" answer and callers refuse.
		return ""
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// rootsOrEmpty normalizes a nil root list to an empty one, so "no roots" has one
// canonical spelling.
func rootsOrEmpty(roots []string) []string {
	if roots == nil {
		return []string{}
	}
	return roots
}

// hostTOMLFingerprint is the token's hubTomlFingerprint binding: the selected
// hub.toml's entry fingerprint for name, read at plan time (§3: "the host's
// hub.toml entry fingerprint as on disk at plan time"). A file that carries no
// entry for the name — a hub with no config path, or a name the file does not
// declare yet — fingerprints as absent, which is a value of its own: the entry
// appearing later reads as drift and refuses the token, exactly as a hand edit
// to a bound entry does. It reports false only when the file exists and cannot
// be validated, where nothing about the on-disk entry can be asserted.
func (m *hubHostManager) hostTOMLFingerprint(name string) (string, bool) {
	if strings.TrimSpace(m.cfg.configPath) == "" {
		return hostEntryFingerprintAbsent, true
	}
	raw, err := configReadFile(m.cfg.configPath)
	switch {
	case errors.Is(err, os.ErrNotExist), err == nil && len(raw) == 0:
		// A selected path with no file behind it — a default-config hub, or one
		// whose file has not been written yet — declares no entries, so the name
		// fingerprints as absent.
		return hostEntryFingerprintAbsent, true
	case err != nil:
		return "", false
	}
	cfg, err := decodeConfig(m.cfg.configPath, string(raw))
	if err != nil {
		return "", false
	}
	for _, entry := range hostEntriesWithIdentity(cfg.Hosts, hostRecordSet{}) {
		if entry.Name == name {
			fingerprint := hostEntryFingerprint(entry)
			return fingerprint, fingerprint != ""
		}
	}
	return hostEntryFingerprintAbsent, true
}

// hostEntryFingerprintAbsent is the fingerprint of a name the selected hub.toml
// does not carry: the absence of an effective entry is itself a value the token
// binds.
var hostEntryFingerprintAbsent = func() string {
	sum := sha256.Sum256([]byte(`"absent"`))
	return hex.EncodeToString(sum[:])
}()

// hostPlanFactsFromPreflight maps component 04's preflight facts onto §1's fact
// set. capturedAt is the instant the caller's read returned — the caller must
// pass when these values were read, never the mint's own clock: a token's
// freshness term measures from here, so a later stamp would hand it a lifetime
// the facts never earned (08b §3).
func hostPlanFactsFromPreflight(host hostreg.Host, preflight sshconn.Preflight, capturedAt time.Time) hubcore.HostPlanFacts {
	return hubcore.HostPlanFacts{
		OS:          preflight.OS,
		Arch:        preflight.Arch,
		Home:        preflight.Home,
		Roots:       slices.Clone(host.Roots),
		UID:         preflight.UID,
		Version:     preflight.Version,
		Protocol:    preflight.Protocol,
		LaunchFlags: slices.Clone(preflight.LaunchFlags),
		CapturedAt:  capturedAt,
	}
}

// Plan implements evener/host/plan (§6, §10). The order is the spec's:
//
//  1. resolve the live entry, and refuse a controller whose own build is
//     unverifiable (the terminal `controller-dirty` arm — a dirty controller
//     can neither install its own build nor prove a host's matches it, the same
//     condition the deploy paths refuse on);
//  2. refresh the host's preflight facts with no gate held, on the attached
//     channel: not attached is `unattached`, a failed refresh is
//     `refresh-failed`, and resolve the deploy target the plan names
//     (`target-missing-prereq` when the entry and facts cannot name a run target
//     a hub could serve);
//  3. try-acquire the per-host gate once (§5: gate first, nothing waits) and
//     hold it through everything below — a held gate fails fast with the typed
//     busy error naming its holder;
//  4. immediately re-read the registry entry under the gate (§5's
//     post-acquisition re-read): a mutation that landed in the ungated window
//     is a typed `stale-entry` refusal, never a plan against the superseded
//     entry;
//  5. persist the durable probe epoch first — its own atomic store write,
//     bound to the entry's current (generation, incarnation id) pair — so the
//     probe's remote write half is recoverable under the persisted-before-write
//     rule; a write failure refuses `probe-failed` with nothing launched;
//  6. probe the running state through the gate-aware primitive, presenting the
//     persisted epoch (never a default, never absent): a remote that predates
//     the handler is `handler-absent`, any other failure — timeout included —
//     is `probe-failed`, with the epoch dropped on the way out;
//  7. re-check the entry, the attachment, the facts' freshness, and the
//     terminal-operation sequence under the same gate and mint, superseding any
//     outstanding token and the probe epoch for the name — all in the mint's
//     own locked write.
//
// Never dials: the facts and probe seams read the host's attached channel, or
// report the arm that says they could not.
func (m *hubHostManager) Plan(ctx context.Context, params appwire.HostPlanParams) (appwire.HostPlanResult, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostPlanResult{}, err
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return appwire.HostPlanResult{}, appwire.InvalidParams("evener/host/plan needs a host name")
	}
	m.cfg.mu.Lock()
	entry, ok := m.cfg.hosts.Get(name)
	m.cfg.mu.Unlock()
	if !ok {
		return appwire.HostPlanResult{}, appwire.InvalidParams(fmt.Sprintf("unknown host %q", name))
	}
	// The local attachment answer is resolved first so every arm this handler can
	// emit reports it truthfully — including the controller-dirty refusal, which
	// is about this hub but still tells a client whether its host is attached: a
	// hard-coded false there would push a client into a reconnect it does not
	// need. It reads the channel registry only; nothing here dials.
	_, attached := m.attachedClient(entry)
	if m.deployDisabledNow() {
		return planNoToken(appwire.HostPlanReasonDeployDisabled,
			"this controller was started with -no-deploy, so it cannot install a build on any host; restart it without -no-deploy and plan again", attached, "")
	}
	if m.controllerDirty() {
		return planNoToken(appwire.HostPlanReasonControllerDirty,
			fmt.Sprintf("this controller was built from a dirty tree (version %q), so it cannot install its own build or prove a host's build matches it; rebuild the controller from a clean checkout", buildinfo.Version()), attached, "")
	}

	// §6 step 2's local race scan: the position every terminal transition is
	// compared against is read before the ungated refresh, so an operation that
	// finishes while the plan is being built is seen.
	sequenceBefore := uint64(0)
	if m.opsStore() != nil {
		sequenceBefore = m.opsStore().Sequence()
	}

	// §6 step 1: refresh the facts with no gate held, on the attached channel.
	if !attached {
		if !params.AllowLegacyUpgrade {
			if diagnostic := m.retainedAttachDiagnostic(entry); diagnostic != nil && diagnostic.Code == appwire.HostDiagnosticCodeOldRemoteBinary {
				return planNoTokenWithDiagnostic(appwire.HostPlanReasonEndpointMigration,
					fmt.Sprintf("host %q's last attach failed because its binary predates managed endpoints; plan a legacy SSH upgrade to migrate it", name),
					diagnostic.Detail, false, "", &appwire.HostHealAction{Kind: appwire.HostHealKindUpgradeLegacyBinary})
			}
			return planNoToken(appwire.HostPlanReasonUnattached,
				fmt.Sprintf("host %q is not attached; connect it and plan again", name), false, "")
		}
		// Legacy upgrade gate: a detached pre-endpoint host may be healed only
		// when the caller explicitly opted in. The channel-free SSH preflight
		// runs under the held gate, matching the execution path.
		return m.planLegacySSHUpgrade(ctx, name, entry, sequenceBefore, false)
	}
	if m.cfg.planFacts == nil {
		return planNoToken(appwire.HostPlanReasonRefreshFailed,
			fmt.Sprintf("no preflight-facts refresh is wired for host %q", name), attached, "")
	}
	facts, err := m.cfg.planFacts(ctx, entry)
	if err != nil {
		if errors.Is(err, sshconn.ErrEndpointMigration) {
			if params.AllowLegacyUpgrade {
				return m.planLegacySSHUpgrade(ctx, name, entry, sequenceBefore, true)
			}
			// A dangling or stale configured evener_path symlink can fail
			// preflight with ErrEndpointMigration while the attached hub itself
			// is modern and running from an intact installation. Check for path
			// drift through the live running probe before offering a legacy upgrade.
			if driftRes, drifted, driftErr := m.probeAttachedPathMismatch(ctx, name, entry); driftErr != nil || drifted {
				return driftRes, driftErr
			}
			return planNoTokenWithDiagnostic(appwire.HostPlanReasonEndpointMigration,
				fmt.Sprintf("host %q runs an older binary that predates managed endpoints; plan a legacy SSH upgrade to migrate it", name),
				err.Error(), attached, "", &appwire.HostHealAction{Kind: appwire.HostHealKindUpgradeLegacyBinary})
		}
		return planNoToken(appwire.HostPlanReasonRefreshFailed,
			fmt.Sprintf("refreshing host %q's preflight facts failed: %v", name, err), attached, "")
	}
	if refusal, blocked, driftErr := m.planControllerDriftRefusal(facts.OS, facts.Arch, attached); blocked {
		return refusal, driftErr
	}
	target, err := sshconn.DeployRunTargetFor(entry, facts.Home)
	if err != nil {
		var heal *appwire.HostHealAction
		if errors.Is(err, sshconn.ErrRunTargetUnservable) {
			if driftRes, drifted, driftErr := m.probeAttachedPathMismatch(ctx, name, entry); driftErr != nil || drifted {
				return driftRes, driftErr
			}
			heal = &appwire.HostHealAction{Kind: appwire.HostHealKindEditHost}
		}
		return planNoTokenWithDiagnostic(appwire.HostPlanReasonTargetMissingPrereq,
			fmt.Sprintf("host %q: %v", name, err), err.Error(), attached, "", heal)
	}

	// §6 step 2's gate acquisition, after the ungated refresh. The hold spans
	// the probe window, the re-checks, the mint, and the return.
	release, err := m.acquireHostGate(name, hostops.Holder{Kind: hostops.HolderPlan})
	if err != nil {
		return appwire.HostPlanResult{}, err
	}
	defer release()

	// §5's post-acquisition re-read, immediately after acquisition: a mutation
	// can legally commit in the window between the resolution above and this
	// gate, and a plan must never proceed on the superseded entry.
	if !m.cfg.hosts.SameRegistration(name, entry) {
		return appwire.HostPlanResult{}, appwire.StaleEntry(appwire.StaleEntryBindingGeneration,
			fmt.Sprintf("host %q's registration moved while this plan was being built; plan again", name))
	}
	// The probe pairs with the client the gate resolves, not the one the ungated
	// refresh started from: a reconnect that replaced the channel in that window
	// must not be probed through the retired generation.
	client, attachedNow := m.attachedClient(entry)
	if !attachedNow {
		return planNoToken(appwire.HostPlanReasonUnattached,
			fmt.Sprintf("host %q detached while this plan was being built; connect it and plan again", name), false, "")
	}

	// §6 step 2: the durable probe epoch first. Nothing is probed — and no
	// remote write half can run — until the epoch is recoverable in the store.
	epoch, err := m.persistProbeEpoch(entry)
	switch {
	case err != nil && !hostops.RenameLanded(err):
		// Nothing was written: no epoch, no probe, nothing launched.
		return planNoToken(appwire.HostPlanReasonProbeFailed,
			fmt.Sprintf("host %q: the durable probe epoch could not be persisted, so nothing was probed: %v", name, err), true, "")
	case err != nil:
		// The rename landed and the store adopted the row, so the epoch is
		// durable and memory agrees — only the directory sync behind it failed.
		// This is the same landed-write posture the mint takes for its token
		// (see hostops.RenameLanded): the plan proceeds with the durable epoch,
		// and a later refusal drops it through the ordinary drop path rather
		// than leaving an epoch-only row behind.
		m.logf("host %q: the probe epoch's directory sync failed after its rename landed; the epoch is durable: %v", name, err)
	}
	result, err := m.probeAndMint(ctx, name, planMintInputs{
		entry:          entry,
		client:         client,
		facts:          facts,
		target:         target,
		epoch:          epoch,
		sequenceBefore: sequenceBefore,
		allowLegacy:    params.AllowLegacyUpgrade,
		// The attachment state the gate resolved, never the pre-gate read: the
		// planned response and every under-gate refusal report what holds at the
		// fence. (The early `!attachedNow` return below means this is always a
		// true answer here, but it is now derived from the gate's own observation
		// rather than an older one.)
		attached: attachedNow,
	})
	if err == nil && result.HostPlanPlanned != nil {
		// The mint's own atomic write superseded the epoch; nothing is left to
		// drop.
		return result, nil
	}
	// §6 step 2: a probe epoch never outlives its plan call — an arm that did
	// not mint deletes it. (A mint whose rename landed with a directory-sync
	// failure is still the planned arm and already superseded it.)
	m.dropProbeEpoch(name, epoch)
	return result, err
}

// probeAndMint runs the gated probe, then the under-gate re-checks and the
// mint. The caller holds the per-host gate across all of it.
func (m *hubHostManager) probeAndMint(ctx context.Context, name string, in planMintInputs) (appwire.HostPlanResult, error) {
	if m.cfg.planProbe == nil {
		return planNoTokenWithDiagnostic(appwire.HostPlanReasonHandlerAbsent,
			fmt.Sprintf("host %q's hub does not serve the deploy pipeline's running probe yet, so nothing could be probed; upgrade the host's build before planning", name),
			"", in.attached, "", nil)
	}
	probe, err := m.cfg.planProbe(ctx, in.entry, in.client, appwire.FencingEpoch{BootID: in.epoch.BootID, OpSeq: in.epoch.OpSeq})
	if err != nil {
		if errors.Is(err, errPlanHandlerAbsent) {
			return m.planLegacyOrHandlerAbsent(ctx, name, in,
				fmt.Sprintf("host %q's hub predates the deploy pipeline's running probe: %v", name, err), err.Error())
		}
		return planNoToken(appwire.HostPlanReasonProbeFailed,
			fmt.Sprintf("probing host %q's running state failed: %v", name, err), in.attached, "")
	}
	if mismatchRes, mismatched, mismatchErr := m.checkProbePathMismatch(ctx, name, in.entry, probe, in.attached); mismatchErr != nil || mismatched {
		return mismatchRes, mismatchErr
	}
	in.probe = probe
	canPush := m.willPushTarget(in.facts.OS, in.facts.Arch)
	if target, err := resolvedDeployTarget(in.entry, in.facts.Home, launchPathForDeployTarget(canPush, runningLaunchPath(probe))); err == nil {
		in.target = target
	}
	strategy, refusal, err := m.chooseAttachedStrategy(ctx, in, canPush)
	if err != nil {
		return appwire.HostPlanResult{}, err
	}
	if refusal != nil {
		return *refusal, nil
	}
	in.strategy = strategy
	return m.mintPlannedToken(name, in)
}

func targetPathMismatchResult(name string, entry hostreg.Host, running, adopt string, attached bool) (appwire.HostPlanResult, error) {
	if isAdoptableRunningPath(name, adopt) {
		return planNoTokenWithDiagnostic(appwire.HostPlanReasonTargetPathMismatch,
			fmt.Sprintf("host %q is running a hub from %q, but its configured evener_path is %q; adopt the running path or stop the running hub before deploying to the configured path",
				name, running, entry.EvenerPath),
			"", attached, "",
			&appwire.HostHealAction{Kind: appwire.HostHealKindAdoptRunningPath, TargetPath: adopt})
	}
	var message string
	_, isManagedBacking := sshconn.ManagedBackingLauncher(adopt)
	switch {
	case adopt != "" && isManagedBacking:
		message = fmt.Sprintf("host %q is running a hub directly from managed backing path %q without a matching launcher symlink, while its configured evener_path is %q; restore its bin/evener launcher symlink or edit the host configuration",
			name, running, entry.EvenerPath)
	case adopt != "" && path.Base(path.Clean(adopt)) != "evener":
		message = fmt.Sprintf("host %q is running a hub from %q, but its configured evener_path is %q; remote deploys require an evener-named binary, so edit the host configuration or reinstall the hub as evener",
			name, running, entry.EvenerPath)
	default:
		message = fmt.Sprintf("host %q is running a hub from %q, but its configured evener_path is %q; edit the host configuration to match the running installation",
			name, running, entry.EvenerPath)
	}
	return planNoTokenWithDiagnostic(appwire.HostPlanReasonTargetPathMismatch,
		message, "", attached, "", &appwire.HostHealAction{Kind: appwire.HostHealKindEditHost})
}

// probeAttachedRuntime runs a best-effort gated running probe on an attached
// host before Plan returns an earlier refusal (such as ErrEndpointMigration or
// ErrRunTargetUnservable). Any probe absence, busy gate, or probe failure
// reports ok=false so the caller's primary refusal remains intact.
func (m *hubHostManager) probeAttachedRuntime(ctx context.Context, name string, entry hostreg.Host) (hubcore.HostRuntimeProbe, bool) {
	if strings.TrimSpace(entry.EvenerPath) == "" || m.cfg.planProbe == nil {
		return hubcore.HostRuntimeProbe{}, false
	}
	release, err := m.acquireHostGate(name, hostops.Holder{Kind: hostops.HolderPlan})
	if err != nil {
		return hubcore.HostRuntimeProbe{}, false
	}
	defer release()
	if !m.cfg.hosts.SameRegistration(name, entry) {
		return hubcore.HostRuntimeProbe{}, false
	}
	client, attachedNow := m.attachedClient(entry)
	if !attachedNow {
		return hubcore.HostRuntimeProbe{}, false
	}
	epoch, epochErr := m.persistProbeEpoch(entry)
	if epochErr != nil && !hostops.RenameLanded(epochErr) {
		return hubcore.HostRuntimeProbe{}, false
	}
	defer m.dropProbeEpoch(name, epoch)
	probe, probeErr := m.cfg.planProbe(ctx, entry, client, appwire.FencingEpoch{BootID: epoch.BootID, OpSeq: epoch.OpSeq})
	if probeErr != nil {
		return hubcore.HostRuntimeProbe{}, false
	}
	return probe, true
}

// probeAttachedPathMismatch checks whether an attached host whose preflight or
// configured target failed early is actually running a probe-capable hub from
// another path (for example a dangling symlink or custom-named evener_path).
func (m *hubHostManager) probeAttachedPathMismatch(ctx context.Context, name string, entry hostreg.Host) (appwire.HostPlanResult, bool, error) {
	probe, ok := m.probeAttachedRuntime(ctx, name, entry)
	if !ok {
		return appwire.HostPlanResult{}, false, nil
	}
	return m.checkProbePathMismatch(ctx, name, entry, probe, true)
}

// checkProbePathMismatch compares the running hub's startup-pinned executable
// backing path against entry.EvenerPath and returns a target-path-mismatch
// refusal when they point to different installations. Unpinned probes from
// older peers skip plan-time mismatch decisions and rely on execution-time SSH
// ownership checks so a probe-time symlink lookup cannot misclassify drift.
func (m *hubHostManager) checkProbePathMismatch(ctx context.Context, name string, entry hostreg.Host, probe hubcore.HostRuntimeProbe, attached bool) (appwire.HostPlanResult, bool, error) {
	resolved := strings.TrimSpace(probe.ResolvedLaunchPath)
	if strings.TrimSpace(entry.EvenerPath) == "" || !probe.ResolvedLaunchPathPinned || resolved == "" {
		return appwire.HostPlanResult{}, false, nil
	}
	adopt, mismatch := m.runningPathMismatch(ctx, entry, probe.LaunchPath, resolved)
	if !mismatch {
		return appwire.HostPlanResult{}, false, nil
	}
	running := runningLaunchPath(probe)
	if running == "" || sameCleanPath(running, strings.TrimSpace(entry.EvenerPath)) {
		running = resolved
	}
	res, err := targetPathMismatchResult(name, entry, running, adopt, attached)
	return res, true, err
}

// planLegacyOrHandlerAbsent handles a remote that cannot serve the running
// probe: mint the legacy upgrade when explicitly admitted, or refuse with the
// upgrade-legacy-binary heal.
func (m *hubHostManager) planLegacyOrHandlerAbsent(ctx context.Context, name string, in planMintInputs, summary, detail string) (appwire.HostPlanResult, error) {
	if in.allowLegacy {
		return m.mintLegacyUpgrade(ctx, name, in)
	}
	return planNoTokenWithDiagnostic(appwire.HostPlanReasonHandlerAbsent, summary, detail, in.attached, "",
		&appwire.HostHealAction{Kind: appwire.HostHealKindUpgradeLegacyBinary})
}

func (m *hubHostManager) deployDisabledNow() bool {
	return m.cfg.deployDisabled != nil && m.cfg.deployDisabled()
}

func (m *hubHostManager) pushesOwnExecutableNow() bool {
	return m.cfg.pushesOwnExecutable != nil && m.cfg.pushesOwnExecutable()
}

func (m *hubHostManager) hasExplicitSourceNow() bool {
	return m.cfg.hasExplicitSource != nil && m.cfg.hasExplicitSource()
}

func (m *hubHostManager) controllerRestartPendingNow() bool {
	return m.cfg.controllerRestartPending != nil && m.cfg.controllerRestartPending()
}

func (m *hubHostManager) planControllerDriftRefusal(goos, goarch string, attached bool) (appwire.HostPlanResult, bool, error) {
	if !m.willPushTarget(goos, goarch) || !m.pushesOwnExecutableNow() || !m.controllerRestartPendingNow() {
		return appwire.HostPlanResult{}, false, nil
	}
	res, err := planControllerRestartRequired(attached)
	return res, true, err
}

func (m *hubHostManager) planExplicitSourceRefusal(name, goos, goarch string, attached bool) (*appwire.HostPlanResult, error) {
	if !m.hasExplicitSourceNow() {
		return nil, nil
	}
	refusal, err := planNoToken(appwire.HostPlanReasonCrossPlatformNoSource,
		noCrossPlatformSourceMessage(name, goos, goarch), attached, "")
	if err != nil {
		return nil, err
	}
	return &refusal, nil
}

func planControllerRestartRequired(attached bool) (appwire.HostPlanResult, error) {
	return planNoTokenWithDiagnostic(appwire.HostPlanReasonControllerRestartRequired,
		"this controller's executable changed on disk since it started, so it cannot vouch for the build it would deploy; restart the controller and plan again",
		"", attached, "", &appwire.HostHealAction{Kind: appwire.HostHealKindRestartController})
}

func (m *hubHostManager) retainedAttachDiagnostic(entry hostreg.Host) *appwire.HostDiagnostic {
	if m.cfg.state == nil {
		return nil
	}
	return m.cfg.state.lastDiagnostic(entry.Name, entry.Generation)
}

func sameCleanPath(a, b string) bool {
	return path.Clean(a) == path.Clean(b)
}

// backingMatchesStartup reports whether canonical names the same executable as
// startupResolved, including the same-prefix standalone-to-managed conversion
// install.sh performs when it replaces <prefix>/bin/evener with a symlink to
// <prefix>/share/evener/bin/evener.
func backingMatchesStartup(canonical, startupResolved string) bool {
	if sameCleanPath(canonical, startupResolved) {
		return true
	}
	launcher, ok := sshconn.ManagedBackingLauncher(canonical)
	return ok && sameCleanPath(launcher, startupResolved)
}

func (m *hubHostManager) resolveRemotePathWithTimeout(ctx context.Context, entry hostreg.Host, p string) (string, error) {
	resolveCtx, cancel := context.WithTimeout(ctx, hostProbeTimeoutFor(m.cfg.probeTimeout))
	defer cancel()
	return m.cfg.resolveRemotePath(resolveCtx, entry, p)
}

func (m *hubHostManager) resolveCreateTargetWithTimeout(ctx context.Context, entry hostreg.Host, p string) (string, error) {
	resolveCtx, cancel := context.WithTimeout(ctx, hostProbeTimeoutFor(m.cfg.probeTimeout))
	defer cancel()
	return m.cfg.resolveCreateTarget(resolveCtx, entry, p)
}

// runningPathMismatch compares the configured evener_path with the running
// hub's canonical executable. It returns the hub's own recorded launch path
// for adoption only when it is distinct from evener_path and still resolves to
// the running backing executable; otherwise adopt is empty so the caller
// offers edit-host. Transport or parse errors from path canonicalization prove
// nothing about the filesystem and skip the comparison; ErrRemotePathMissing
// proves the configured path does not exist while a real hub binary is running.
func (m *hubHostManager) runningPathMismatch(ctx context.Context, entry hostreg.Host, launch, resolved string) (adopt string, mismatch bool) {
	configured := strings.TrimSpace(entry.EvenerPath)
	launch = strings.TrimSpace(launch)
	resolved = strings.TrimSpace(resolved)
	if configured == "" || resolved == "" {
		return "", false
	}
	canonical := configured
	missing := false
	if m.cfg.resolveRemotePath != nil {
		got, err := m.resolveRemotePathWithTimeout(ctx, entry, entry.EvenerPath)
		if err == nil && strings.TrimSpace(got) != "" {
			canonical = strings.TrimSpace(got)
		} else if err != nil {
			if !errors.Is(err, sshconn.ErrRemotePathMissing) {
				return "", false
			}
			missing = true
		}
	}
	if !missing && backingMatchesStartup(canonical, resolved) {
		return "", false
	}
	if missing {
		// If the configured standalone file was removed while its parent
		// directory remains (not a dangling symlink) and names the running
		// hub's startup backing path, the hub still belongs to evener_path so a
		// push deploy can recreate it.
		if m.cfg.resolveCreateTarget != nil {
			if created, err := m.resolveCreateTargetWithTimeout(ctx, entry, entry.EvenerPath); err == nil && sameCleanPath(strings.TrimSpace(created), resolved) {
				return "", false
			}
		} else if sameCleanPath(resolved, configured) {
			return "", false
		}
	}
	if !path.IsAbs(launch) || sameCleanPath(launch, configured) {
		return "", true
	}
	if m.cfg.resolveRemotePath != nil {
		gotLaunch, err := m.resolveRemotePathWithTimeout(ctx, entry, launch)
		if err != nil || !backingMatchesStartup(strings.TrimSpace(gotLaunch), resolved) {
			return "", true
		}
	}
	return launch, true
}

func (m *hubHostManager) willPushTarget(goos, goarch string) bool {
	if m.cfg.willPush == nil {
		return true
	}
	return m.cfg.willPush(sshconn.Preflight{OS: goos, Arch: goarch})
}

// launchPathForDeployTarget returns the serving hub's launch path when it is
// valid to bind as the deploy target for this deploy mode. Pushes can target
// any installable path; remote-installer skips a managed share/evener/bin
// target so install.sh does not derive a nested share/evener/share/evener
// directory, while still binding custom-prefix launch paths on PATH.
func launchPathForDeployTarget(canPush bool, launchPath string) string {
	lp := strings.TrimSpace(launchPath)
	if lp == "" {
		return ""
	}
	if !canPush {
		if _, isManagedBacking := sshconn.ManagedBackingLauncher(lp); isManagedBacking {
			return ""
		}
	}
	return lp
}

// runningLaunchPath is the remote hub's observed invocation path, preferring
// the symlink-preserving one the probe reports.
func runningLaunchPath(probe hubcore.HostRuntimeProbe) string {
	if probe.LaunchPath != "" {
		return probe.LaunchPath
	}
	return probe.ResolvedLaunchPath
}

// resolvedDeployTarget binds the install target path consistently across Plan
// and Deploy revalidation. An explicit evener_path wins; otherwise an absolute
// installable launch path reported by the running hub (basename "evener") is
// bound so pushes replace the serving binary instead of installing beside it
// at ~/.local/bin/evener.
func resolvedDeployTarget(entry hostreg.Host, home, runningLaunchPath string) (string, error) {
	if strings.TrimSpace(entry.EvenerPath) != "" {
		return sshconn.DeployRunTargetFor(entry, home)
	}
	if lp := strings.TrimSpace(runningLaunchPath); lp != "" && path.IsAbs(lp) {
		if target, err := sshconn.DeployRunTargetFor(hostreg.Host{Name: entry.Name, EvenerPath: lp}, home); err == nil {
			return target, nil
		}
	}
	return sshconn.DeployRunTargetFor(entry, home)
}

// inPlaceTargetMatches reports whether an in-place operation (or pre-write
// owner-probe skip) acts on the same executable that targetPath selects. It
// requires positive evidence that the hub's recorded launcher (which
// evener/hub/restart will execute) still resolves to targetPath now, and when
// the probe carries a startup backing path, that it agrees with the same
// backing path (preserving atomic replacements at the same backing path while
// catching a launch symlink repointed to another installation). When the probe
// carries a pinned startup backing path and targetPath now resolves to a
// different installation, it returns a wrapped *sshconn.ExecutableMismatchError
// so callers refuse before writing or running an SSH restart through the
// redirected symlink. When allowCreateTarget is true, a missing standalone file
// whose creatable target and recorded launcher both match the pinned startup
// backing path is also accepted so deploy can recreate the deleted binary.
func (m *hubHostManager) inPlaceTargetMatches(ctx context.Context, entry hostreg.Host, targetPath string, probe hubcore.HostRuntimeProbe, allowCreateTarget bool) (bool, error) {
	launch := strings.TrimSpace(probe.LaunchPath)
	resolved := strings.TrimSpace(probe.ResolvedLaunchPath)
	if launch == "" {
		return false, nil
	}
	want := strings.TrimSpace(targetPath)
	if want == "" {
		want = strings.TrimSpace(entry.EvenerPath)
	}
	if want == "" {
		return false, nil
	}
	if m.cfg.resolveRemotePath == nil {
		return sameCleanPath(want, launch) && (resolved == "" || sameCleanPath(resolved, want)), nil
	}
	resolveCtx, cancel := context.WithTimeout(ctx, hostProbeTimeoutFor(m.cfg.probeTimeout))
	defer cancel()
	wantCanonical, err := m.cfg.resolveRemotePath(resolveCtx, entry, want)
	wantCanonical = strings.TrimSpace(wantCanonical)
	if err != nil {
		if allowCreateTarget && errors.Is(err, sshconn.ErrRemotePathMissing) && m.cfg.resolveCreateTarget != nil {
			if probe.ResolvedLaunchPathPinned && resolved != "" {
				return m.creatableTargetMatches(resolveCtx, entry, want, launch, resolved), nil
			}
			if !probe.ResolvedLaunchPathPinned && sameCleanPath(want, launch) {
				created, createErr := m.cfg.resolveCreateTarget(resolveCtx, entry, want)
				created = strings.TrimSpace(created)
				if createErr != nil || created == "" {
					return false, nil
				}
				return resolved == "" || sameCleanPath(created, resolved), nil
			}
		}
		return false, nil
	}
	if wantCanonical == "" {
		return false, nil
	}
	launchCanonical := wantCanonical
	if !sameCleanPath(launch, want) {
		launchCanonical, err = m.cfg.resolveRemotePath(resolveCtx, entry, launch)
		launchCanonical = strings.TrimSpace(launchCanonical)
		if err != nil || launchCanonical == "" {
			if probe.ResolvedLaunchPathPinned && resolved != "" && !backingMatchesStartup(wantCanonical, resolved) {
				return false, fmt.Errorf("%w: %w", sshconn.ErrRestart, &sshconn.ExecutableMismatchError{
					Host:                   entry.Name,
					ResolvedRunningPath:    resolved,
					ConfiguredPath:         want,
					ResolvedConfiguredPath: wantCanonical,
				})
			}
			return false, nil
		}
	}
	if probe.ResolvedLaunchPathPinned && resolved != "" && !backingMatchesStartup(wantCanonical, resolved) {
		runningPath := ""
		if backingMatchesStartup(launchCanonical, resolved) && !sameCleanPath(launch, want) {
			runningPath = launch
		}
		return false, fmt.Errorf("%w: %w", sshconn.ErrRestart, &sshconn.ExecutableMismatchError{
			Host:                   entry.Name,
			RunningPath:            runningPath,
			ResolvedRunningPath:    resolved,
			ConfiguredPath:         want,
			ResolvedConfiguredPath: wantCanonical,
		})
	}
	if !sameCleanPath(wantCanonical, launchCanonical) {
		return false, nil
	}
	if resolved != "" && !backingMatchesStartup(wantCanonical, resolved) {
		return false, nil
	}
	return true, nil
}

func (m *hubHostManager) creatableTargetMatches(ctx context.Context, entry hostreg.Host, want, launch, resolved string) bool {
	wantCreate, err := m.cfg.resolveCreateTarget(ctx, entry, want)
	wantCreate = strings.TrimSpace(wantCreate)
	if err != nil || wantCreate == "" || !sameCleanPath(wantCreate, resolved) {
		return false
	}
	if sameCleanPath(launch, want) {
		return true
	}
	launchCreate, err := m.cfg.resolveCreateTarget(ctx, entry, launch)
	return err == nil && sameCleanPath(strings.TrimSpace(launchCreate), wantCreate)
}

// planMintInputs is everything the fenced final block needs: the resolution,
// the probe epoch, and the probe the plan was built from, plus the state the
// re-checks compare against.
type planMintInputs struct {
	entry          hostreg.Host
	client         *appwire.Client
	facts          hubcore.HostPlanFacts
	target         string
	epoch          hostops.ProbeEpoch
	probe          hubcore.HostRuntimeProbe
	sequenceBefore uint64
	attached       bool
	// allowLegacy records the caller's explicit legacy-upgrade consent, so a
	// handler-absent remote may mint the channel-free upgrade token.
	allowLegacy bool
	// legacyDetached marks a legacy plan for a host with no attached channel:
	// the mint's attached re-check is replaced by the channel-free preflight
	// this plan already ran.
	legacyDetached bool
	strategy       *planStrategy
}

// planStrategy is the plan-time choice the token persists: the strategy, the
// channel it follows, the revision the confirmation dialog displays, and the
// restart decision the worker inherits.
type planStrategy struct {
	strategy       string
	channel        string
	targetRevision string
	restartFollows bool
}

// publishedChannel reports whether channel names a published build channel.
func publishedChannel(channel string) bool {
	return channel == "release" || channel == "snapshot"
}

// channelAllowsTipMove reports whether channel publishes mutable tips that may
// advance between Plan and post-install verification.
func channelAllowsTipMove(channel string) bool {
	return channel == "snapshot"
}

func noCrossPlatformSourceMessage(name, goos, goarch string) string {
	return fmt.Sprintf("this controller cannot build for host %q's %s/%s and has no published channel to install from", name, goos, goarch)
}

// shortCommit is the display form of an installation revision: the first seven
// characters, the length builds and plans already use.
func shortCommit(revision string) string {
	if len(revision) <= 7 {
		return revision
	}
	return revision[:7]
}

func pushPlanStrategy(probe hubcore.HostRuntimeProbe) *planStrategy {
	return &planStrategy{
		strategy:       appwire.HostDeployStrategyPush,
		targetRevision: buildinfo.Version(),
		restartFollows: planRestartFollows(probe, buildinfo.Version()),
	}
}

// chooseAttachedStrategy picks the deploy path for an attached, probed host.
// A controller build that serves the host's platform is always the push path;
// otherwise a published channel installs through the remote installer and
// restarts in place via evener/hub/restart (with SSH fallback).
func (m *hubHostManager) chooseAttachedStrategy(ctx context.Context, in planMintInputs, canPush bool) (*planStrategy, *appwire.HostPlanResult, error) {
	if canPush {
		return pushPlanStrategy(in.probe), nil, nil
	}
	if refusal, err := m.planExplicitSourceRefusal(in.entry.Name, in.facts.OS, in.facts.Arch, true); err != nil || refusal != nil {
		return nil, refusal, err
	}
	channel := buildinfo.BuildChannel()
	revision, refusal := m.resolvePublishedChannelRevision(ctx, in.entry.Name, channel, in.facts.OS, in.facts.Arch, true)
	if refusal != nil {
		return nil, refusal, nil
	}
	restartFollows := true
	if !channelAllowsTipMove(channel) {
		// Immutable channel artifacts (release tags) cannot move between Plan
		// and install, so a host already running that exact healthy build needs
		// no restart after confirming unless the remote installer will convert
		// the serving executable into a managed launcher at a new backing path.
		restartFollows = planRestartFollows(in.probe, revision) ||
			m.remoteInstallerChangesBackingPath(ctx, in.entry, in.target, in.probe)
	}
	return &planStrategy{
		strategy:       appwire.HostDeployStrategyRemoteInstaller,
		channel:        channel,
		targetRevision: revision,
		restartFollows: restartFollows,
	}, nil, nil
}

// remoteInstallerChangesBackingPath reports whether install.sh will place the
// installed binary at a different backing path than the hub's pinned startup
// backing path (for example replacing a standalone file or versioned symlink
// with a symlink to <prefix>/share/evener/bin/evener). When true, even a
// same-release install must restart so the running hub's pinned backing path
// stays aligned with the installed symlink.
func (m *hubHostManager) remoteInstallerChangesBackingPath(ctx context.Context, entry hostreg.Host, target string, probe hubcore.HostRuntimeProbe) bool {
	if !probe.ResolvedLaunchPathPinned {
		return false
	}
	resolved := strings.TrimSpace(probe.ResolvedLaunchPath)
	target = strings.TrimSpace(target)
	if resolved == "" || target == "" {
		return false
	}
	if path.Base(path.Clean(resolved)) != "evener" || sameCleanPath(target, resolved) {
		return true
	}
	if launcher, ok := sshconn.ManagedBackingLauncher(resolved); ok && sameCleanPath(launcher, target) {
		return false
	}
	if m.cfg.resolveSymlinkAlias != nil {
		resolveCtx, cancel := context.WithTimeout(ctx, hostProbeTimeoutFor(m.cfg.probeTimeout))
		aliasTarget, err := m.cfg.resolveSymlinkAlias(resolveCtx, entry, target)
		cancel()
		return err != nil || !sameCleanPath(strings.TrimSpace(aliasTarget), resolved)
	}
	return sameCleanPath(path.Dir(target), path.Dir(resolved))
}

// resolvePublishedChannelRevision validates a cross-platform published channel
// and resolves its target revision, returning a no-token refusal when no
// publishable source or tip is available.
func (m *hubHostManager) resolvePublishedChannelRevision(ctx context.Context, name, channel, osName, arch string, attached bool) (string, *appwire.HostPlanResult) {
	noToken := func(reason, message string) (string, *appwire.HostPlanResult) {
		res, _ := planNoToken(reason, message, attached, "")
		return "", &res
	}
	if !publishedChannel(channel) {
		return noToken(appwire.HostPlanReasonCrossPlatformNoSource, noCrossPlatformSourceMessage(name, osName, arch))
	}
	if channelAllowsTipMove(channel) && m.cfg.checkChannelTip == nil {
		return noToken(appwire.HostPlanReasonCrossPlatformNoSource,
			fmt.Sprintf("host %q's %s channel tip cannot be resolved because no channel-tip check is wired", name, channel))
	}
	revision, err := m.installerRevision(ctx, channel)
	if err != nil {
		return noToken(appwire.HostPlanReasonRefreshFailed,
			fmt.Sprintf("resolving host %q's %s channel tip failed: %v", name, channel, err))
	}
	if revision == "" {
		return noToken(appwire.HostPlanReasonCrossPlatformNoSource,
			fmt.Sprintf("host %q's %s channel cannot name the build to install", name, channel))
	}
	return revision, nil
}

// installerRevision names the revision an installer deploy must install: the
// stamped controller version on the release channel, and the current channel
// tip on the snapshot channel.
func (m *hubHostManager) installerRevision(ctx context.Context, channel string) (string, error) {
	if channel == "release" {
		if strings.TrimSpace(buildinfo.ReleaseTag) == "" {
			return "", nil
		}
		return buildinfo.Version(), nil
	}
	if m.cfg.checkChannelTip == nil {
		return "", errors.New("no channel-tip check is wired on this controller")
	}
	tipCtx, cancel := context.WithTimeout(ctx, hostProbeTimeoutFor(m.cfg.probeTimeout))
	defer cancel()
	tip, err := m.cfg.checkChannelTip(tipCtx, channel)
	if err != nil {
		return "", err
	}
	return shortCommit(strings.TrimSpace(tip)), nil
}

// planLegacySSHUpgrade plans the explicit legacy upgrade for a pre-endpoint
// host (detached or attached): the channel-free SSH preflight stands in for the
// facts and probe, and the target comes from the entry's path or running/PATH
// discovery.
func (m *hubHostManager) planLegacySSHUpgrade(ctx context.Context, name string, entry hostreg.Host, sequenceBefore uint64, attached bool) (appwire.HostPlanResult, error) {
	release, err := m.acquireHostGate(name, hostops.Holder{Kind: hostops.HolderPlan})
	if err != nil {
		return appwire.HostPlanResult{}, err
	}
	defer release()
	if !m.cfg.hosts.SameRegistration(name, entry) {
		return appwire.HostPlanResult{}, appwire.StaleEntry(appwire.StaleEntryBindingGeneration,
			fmt.Sprintf("host %q's registration moved while this plan was being built; plan again", name))
	}
	if m.cfg.legacyPreflight == nil {
		return planNoToken(appwire.HostPlanReasonRefreshFailed,
			fmt.Sprintf("no channel-free SSH preflight is wired for host %q", name), attached, "")
	}
	probe := m.probeLegacyTarget(ctx, entry)
	if refusal, refused := checkDetachedLegacyProbe(name, probe, true); refused {
		return planNoToken(refusal.planReason, refusal.message, attached, "")
	}
	return m.mintLegacyUpgrade(ctx, name, planMintInputs{
		entry:          entry,
		facts:          hostPlanFactsFromPreflight(entry, probe.facts, time.Now().UTC()),
		target:         probe.target,
		sequenceBefore: sequenceBefore,
		attached:       attached,
		legacyDetached: true,
		allowLegacy:    true,
	})
}

type legacyTargetProbe struct {
	target       string
	facts        sshconn.Preflight
	preflightErr error
	targetErr    error
}

type detachedLegacyRefusal struct {
	planReason string
	message    string
}

// probeLegacyTarget resolves the host's legacy deploy target before judging
// endpoint-schema eligibility: when evener_path is unset and a default binary
// already speaks the current schema while an older hub runs from another
// prefix, running-process discovery finds that target and re-probes its launch
// contract so eligibility reflects the executable that would be upgraded.
func (m *hubHostManager) probeLegacyTarget(ctx context.Context, entry hostreg.Host) legacyTargetProbe {
	facts, preflightErr := m.cfg.legacyPreflight(ctx, entry)
	if preflightErr != nil && !legacyPreflightUsable(facts, preflightErr) {
		return legacyTargetProbe{facts: facts, preflightErr: preflightErr}
	}
	target, targetErr := m.legacyTargetFor(ctx, entry, facts)
	if targetErr != nil || target == "" {
		return legacyTargetProbe{facts: facts, preflightErr: preflightErr, targetErr: targetErr}
	}
	if strings.TrimSpace(entry.EvenerPath) == "" && target != strings.TrimSpace(facts.EvenerPath) {
		targetEntry := entry
		targetEntry.EvenerPath = target
		facts, preflightErr = m.cfg.legacyPreflight(ctx, targetEntry)
	}
	return legacyTargetProbe{target: target, facts: facts, preflightErr: preflightErr}
}

// checkDetachedLegacyProbe applies the single eligibility policy shared by
// legacy Plan and legacy Deploy revalidation. checkDetachedEligibility gates
// the detached-only missing-executable and already-endpoint-capable refusals.
func checkDetachedLegacyProbe(name string, probe legacyTargetProbe, checkDetachedEligibility bool) (detachedLegacyRefusal, bool) {
	if probe.targetErr != nil {
		return detachedLegacyRefusal{
			planReason: appwire.HostPlanReasonTargetMissingPrereq,
			message:    fmt.Sprintf("host %q's legacy deploy target is unusable: %v", name, probe.targetErr),
		}, true
	}
	if probe.preflightErr != nil && !legacyPreflightUsable(probe.facts, probe.preflightErr) {
		return detachedLegacyRefusal{
			planReason: appwire.HostPlanReasonRefreshFailed,
			message:    fmt.Sprintf("refreshing host %q's legacy preflight facts failed: %v", name, probe.preflightErr),
		}, true
	}
	if probe.facts.HubEndpointSchema > hubendpoint.SchemaVersion {
		return detachedLegacyRefusal{
			planReason: appwire.HostPlanReasonRefreshFailed,
			message:    fmt.Sprintf("host %q's installed executable reports hub endpoint schema %d, newer than this controller's schema %d; update this controller instead of downgrading the host", name, probe.facts.HubEndpointSchema, hubendpoint.SchemaVersion),
		}, true
	}
	if probe.facts.LaunchCheckKnown && appwire.NewerProtocolVersion(probe.facts.Protocol) {
		return detachedLegacyRefusal{
			planReason: appwire.HostPlanReasonRefreshFailed,
			message:    fmt.Sprintf("host %q's installed executable speaks %q, newer than this controller's %q; update this controller instead of downgrading the host", name, probe.facts.Protocol, appwire.ProtocolVersion),
		}, true
	}
	if checkDetachedEligibility && !errors.Is(probe.preflightErr, sshconn.ErrEndpointMigration) {
		if probe.facts.ExecutableMissing {
			return detachedLegacyRefusal{
				planReason: appwire.HostPlanReasonUnattached,
				message:    fmt.Sprintf("host %q has no installed evener binary; connect it to provision it first", name),
			}, true
		}
		if probe.facts.HubEndpointSchema >= hubendpoint.SchemaVersion {
			return detachedLegacyRefusal{
				planReason: appwire.HostPlanReasonUnattached,
				message:    fmt.Sprintf("host %q already supports managed endpoints (schema %d); connect it and run ordinary Deploy", name, probe.facts.HubEndpointSchema),
			}, true
		}
	}
	if probe.target == "" {
		return detachedLegacyRefusal{
			planReason: appwire.HostPlanReasonTargetMissingPrereq,
			message:    fmt.Sprintf("host %q's legacy deploy target is unusable", name),
		}, true
	}
	return detachedLegacyRefusal{}, false
}

// legacyPreflightUsable accepts the pre-endpoint refusal when it still carried
// the OS and architecture facts the deploy source choice needs.
func legacyPreflightUsable(facts sshconn.Preflight, err error) bool {
	return errors.Is(err, sshconn.ErrEndpointMigration) && facts.OS != "" && facts.Arch != ""
}

// legacyTargetFor resolves and validates the pre-endpoint host's target path:
// configured evener_path first (validated against DeployRunTargetFor), then
// running/PATH executable discovery, then the path the channel-free preflight
// resolved, and finally the home installer default.
func (m *hubHostManager) legacyTargetFor(ctx context.Context, entry hostreg.Host, facts sshconn.Preflight) (string, error) {
	if strings.TrimSpace(entry.EvenerPath) != "" {
		return sshconn.DeployRunTargetFor(entry, facts.Home)
	}
	var discovered string
	if m.cfg.discoverLegacyTarget != nil {
		discovered = m.cfg.discoverLegacyTarget(ctx, entry, facts)
	}
	for _, raw := range []string{discovered, facts.EvenerPath} {
		candidate := strings.TrimSpace(raw)
		if candidate == "" || !path.IsAbs(candidate) {
			continue
		}
		if target, err := sshconn.DeployRunTargetFor(hostreg.Host{Name: entry.Name, EvenerPath: candidate}, facts.Home); err == nil {
			return target, nil
		}
	}
	return sshconn.DeployRunTargetFor(entry, facts.Home)
}

// mintLegacyUpgrade chooses the legacy strategy's source and mints its token:
// same-platform upgrades install the controller's build, cross-platform ones
// follow a published channel tip, and a controller that can serve neither
// refuses the terminal no-source arm.
func (m *hubHostManager) mintLegacyUpgrade(ctx context.Context, name string, in planMintInputs) (appwire.HostPlanResult, error) {
	if !in.legacyDetached {
		facts := sshconn.Preflight{Home: in.facts.Home}
		if attached, ok := m.attachedFactsFor(name); ok {
			facts = attached
		}
		target, err := m.legacyTargetFor(ctx, in.entry, facts)
		if err != nil || target == "" {
			return planNoToken(appwire.HostPlanReasonTargetMissingPrereq,
				fmt.Sprintf("host %q's legacy deploy target is unusable: %v", name, err),
				in.attached, "")
		}
		in.target = target
	}
	strategy := &planStrategy{
		strategy:       appwire.HostDeployStrategyLegacySSHUpgrade,
		targetRevision: buildinfo.Version(),
		restartFollows: true,
	}
	if refusal, blocked, driftErr := m.planControllerDriftRefusal(in.facts.OS, in.facts.Arch, in.attached); blocked {
		return refusal, driftErr
	}
	if !m.willPushTarget(in.facts.OS, in.facts.Arch) {
		if refusal, err := m.planExplicitSourceRefusal(name, in.facts.OS, in.facts.Arch, in.attached); err != nil || refusal != nil {
			if err != nil {
				return appwire.HostPlanResult{}, err
			}
			return *refusal, nil
		}
		channel := buildinfo.BuildChannel()
		revision, refusal := m.resolvePublishedChannelRevision(ctx, name, channel, in.facts.OS, in.facts.Arch, in.attached)
		if refusal != nil {
			return *refusal, nil
		}
		strategy.channel = channel
		strategy.targetRevision = revision
	}
	if in.target == "" {
		return planNoToken(appwire.HostPlanReasonTargetMissingPrereq,
			fmt.Sprintf("host %q names no evener_path and its running executable could not be discovered", name),
			in.attached, "")
	}
	in.strategy = strategy
	return m.mintPlannedToken(name, in)
}

// acquireHostGate try-acquires the per-host gate for one holder and answers
// §5's typed busy refusal when it is held. Nothing waits: a held gate is a
// fail-fast refusal, rendered by holder class — an operation-held gate names
// the operation (open/wait-able), and every other holder renders the typed
// transient form with no operation reference. `plan` passes its
// validation-plus-mint holder; a deploy/restart slice passes
// hostops.HolderOperation with its record id.
func (m *hubHostManager) acquireHostGate(name string, holder hostops.Holder) (func(), error) {
	if m.cfg.gate == nil {
		return nil, appwire.InternalError("the per-host gate is not configured, so no plan can be fenced")
	}
	release, err := m.cfg.gate.TryAcquire(name, holder)
	if err != nil {
		return nil, hostBusyWireError(err)
	}
	return release, nil
}

// hostBusyWireError maps the gate's typed busy refusal onto §11's envelope:
// `host-busy-operation` with the operation record id for an operation holder,
// `host-busy-transient` with no operation reference for every other class. An
// operation holder that carries no record id (a caller bug) renders the
// transient form rather than an `operationId` no open/wait reference could
// resolve — the same fallback BusyError.Error() renders in prose.
func hostBusyWireError(err error) error {
	var busy *hostops.BusyError
	if !errors.As(err, &busy) {
		return err
	}
	if busy.Holder.Kind == hostops.HolderOperation && strings.TrimSpace(busy.Holder.OperationID) != "" {
		return appwire.HostBusyOperation(busy.Holder.OperationID, busy.Error())
	}
	return appwire.HostBusyTransient(busy.Error())
}

// persistProbeEpoch writes one durable probe epoch for entry (§6): its own
// atomic store write, bound to the entry's current (generation, incarnation id)
// pair, with the store assigning the per-host op sequence. Plan, deploy and
// restart all persist through here, so no probe path can present an epoch the
// store never held. A hub with no operation store or no boot id cannot persist
// one, so it refuses — the honest answer, because a probe without a durable
// epoch is exactly the unfenced write the spec forbids.
func (m *hubHostManager) persistProbeEpoch(entry hostreg.Host) (hostops.ProbeEpoch, error) {
	if m.opsStore() == nil {
		return hostops.ProbeEpoch{}, errors.New("the host operation store is not configured")
	}
	if strings.TrimSpace(m.cfg.bootID) == "" {
		return hostops.ProbeEpoch{}, errors.New("this hub carries no boot id, so no probe epoch can be bound")
	}
	return m.opsStore().PersistProbeEpoch(hostops.ProbeEpochRequest{
		Host:          entry.Name,
		BootID:        m.cfg.bootID,
		Generation:    entry.Generation,
		IncarnationID: entry.IncarnationID,
	})
}

// dropProbeEpoch deletes one probe epoch on a refusal path. The match is exact,
// so a stale drop can never remove a row another call persisted, and a drop
// after the mint (or the consume) superseded the row is a no-op. A drop that
// cannot write is logged, not returned: the row left behind is inert and the
// next boot's reap deletes it.
func (m *hubHostManager) dropProbeEpoch(name string, epoch hostops.ProbeEpoch) {
	if m.opsStore() == nil || epoch.BootID == "" {
		return
	}
	if err := m.opsStore().DropProbeEpoch(name, epoch.BootID, epoch.OpSeq); err != nil {
		m.logf("host %q: the probe epoch %s/%d could not be dropped after a refused operation: %v",
			name, epoch.BootID, epoch.OpSeq, err)
	}
}

// mintPlannedToken runs §6 step 2's under-gate re-checks and the mint. Its
// caller (Plan) holds §5's per-host gate across this call, so the gate is
// already held: nothing here acquires it again (it is non-reentrant), and the
// gate's hold covers the re-checks, the durable mint write, and the return.
//
// The manager's mutation mutex is taken across the block as the durable-write
// outermost lock — lock order is §5's, gate first, then the mutation mutex,
// then the store mutex the mint's write takes innermost. It closes the one
// interleaving the gate alone cannot: the host-management mutations that move
// this very entry. A removal or update in flight refuses the plan — the name is
// transiently held, which is the conflict the other host mutations report too —
// and one that starts while this block runs waits for it, so the removal's
// revocation can never land between a plan's checks and its mint and leave a
// token for a name whose registration is gone (or, if the removal rolls back,
// one that outlived its plan).
func (m *hubHostManager) mintPlannedToken(name string, in planMintInputs) (appwire.HostPlanResult, error) {
	m.cfg.mu.Lock()
	defer m.cfg.mu.Unlock()

	switch {
	case m.isMutating(name):
		return appwire.HostPlanResult{}, hostMutationConflict(name)
	case !m.cfg.hosts.SameRegistration(name, in.entry):
		return appwire.HostPlanResult{}, appwire.StaleEntry(appwire.StaleEntryBindingGeneration,
			fmt.Sprintf("host %q's registration moved while this plan was being built; plan again", name))
	}
	// §6 step 2's attachment re-check, from the fence rather than from the
	// pre-refresh read: a host that dropped its channel while the refresh and the
	// probe ran must not reach the mint with a stale attached answer. Detached
	// legacy upgrade plans explicitly waive this check after validating their
	// channel-free SSH preflight under the same held gate.
	if !in.legacyDetached {
		if _, attachedNow := m.attachedClient(in.entry); !attachedNow {
			return planNoToken(appwire.HostPlanReasonUnattached,
				fmt.Sprintf("host %q detached while this plan was being built; connect it and plan again", name), false, "")
		}
	}

	fingerprint, ok := m.hostTOMLFingerprint(name)
	if !ok {
		// A file that does not validate is not a facts-refresh failure the next
		// plan can clear: the selected hub.toml is this hub's own configuration,
		// and every retry re-reads the same bytes. It is this hub's problem, not
		// the host's, so it refuses as an internal error naming the file rather
		// than as a retryable no-token arm that would blame the host.
		return appwire.HostPlanResult{}, appwire.InternalError(fmt.Sprintf(
			"host %q's hub.toml entry could not be fingerprinted: the selected hub.toml (%s) does not validate, so nothing about the host's on-disk entry can be bound; fix the file before planning",
			name, m.cfg.configPath))
	}
	if m.opsStore() == nil {
		return appwire.HostPlanResult{}, appwire.InternalError("the host operation store is not configured, so no confirmation token can be minted")
	}

	now := time.Now().UTC()
	strategy := in.strategy
	if strategy == nil {
		strategy = pushPlanStrategy(in.probe)
	}
	// The terminal-operation guard rides the mint's own locked read
	// (MintTokenIfQuiescent): a scan run here could not see a terminal transition
	// landing between it and the mint, while the store's guard cannot miss one.
	token, err := m.opsStore().MintTokenIfQuiescent(hostops.MintRequest{
		Host:               name,
		Generation:         in.entry.Generation,
		IncarnationID:      in.entry.IncarnationID,
		EntryHash:          hostEntryFingerprint(in.entry),
		HubTOMLFingerprint: fingerprint,
		FactsRevision:      in.facts.Revision(),
		FactsCapturedAt:    in.facts.CapturedAt,
		TargetPath:         in.target,
		ControllerRevision: buildinfo.Version(),
		RunningVersion:     in.probe.Version,
		RunningHealthy:     in.probe.RunningHealthy,
		ProcessStartTime:   in.probe.ProcessStartTime,
		Strategy:           strategy.strategy,
		TargetRevision:     strategy.targetRevision,
		RestartFollows:     strategy.restartFollows,
		Channel:            strategy.channel,
	}, in.sequenceBefore)
	var concurrent *hostops.ConcurrentTerminalOpError
	switch {
	case errors.As(err, &concurrent):
		return appwire.HostPlanResult{}, appwire.StaleEntry(appwire.StaleEntryBindingConcurrentTerminalOp,
			fmt.Sprintf("host %q completed operation %q while this plan was being built; plan again", name, concurrent.ID))
	case errors.Is(err, hostops.ErrFactsStale):
		// §3: stale facts at mint read as a refresh failure, and re-planning
		// refreshes them — never an already-expired token.
		return planNoToken(appwire.HostPlanReasonRefreshFailed,
			fmt.Sprintf("host %q's refreshed facts went stale before the token was minted: %v", name, err), in.attached, "")
	case err != nil && !hostops.RenameLanded(err):
		return appwire.HostPlanResult{}, appwire.InternalError(fmt.Sprintf("minting the confirmation token for host %q failed: %v", name, err))
	}
	if err != nil {
		// The rename landed, so the token row is durable (see RenameLanded) and
		// the client must not be told nothing was minted: answer the planned arm
		// with the token the store already holds, and log the sync trouble.
		m.logf("host %q: the mint's directory sync failed after its rename landed; the token is durable: %v", name, err)
	}

	plan := appwire.HostPlan{
		Host:               name,
		Generation:         token.Generation,
		TargetPath:         token.TargetPath,
		ControllerRevision: token.ControllerRevision,
		RestartFollows:     token.RestartFollows,
		FactsRevision:      token.FactsRevision,
		HubTOMLFingerprint: token.HubTOMLFingerprint,
		FactsCapturedAt:    token.FactsCapturedAt.Format(time.RFC3339),
		FactsAgeSec:        planFactsAgeSec(now, token.FactsCapturedAt),
		RunningVersion:     token.RunningVersion,
		RunningHealthy:     token.RunningHealthy,
		Strategy:           token.Strategy,
		TargetRevision:     token.TargetRevision,
		Channel:            token.Channel,
	}
	if token.ProcessStartTime != nil {
		// The same sub-second precision the probe carried: the plan re-renders
		// the value a deploy will compare after the restart, and a truncated
		// string cannot distinguish two incarnations started in one second.
		plan.RunningProcessStartTime = token.ProcessStartTime.Format(time.RFC3339Nano)
	}
	return appwire.HostPlanResult{HostPlanPlanned: &appwire.HostPlanPlanned{
		Outcome: appwire.HostPlanOutcomePlanned,
		Plan:    plan,
		Token:   token.Value,
	}}, nil
}

// planFactsAgeSec is how old the plan's facts were, in whole seconds, never
// negative: a capture stamped ahead of this hub's clock (a host whose clock
// leads, a capture anchored at the durable mark during a rollback) is a fact
// about timing the client does not need a signed number for, and a negative age
// would read as fresher than fresh.
func planFactsAgeSec(now, capturedAt time.Time) int64 {
	age := now.Sub(capturedAt)
	if age < 0 {
		return 0
	}
	return int64(age / time.Second)
}

// planRestartFollows answers the plan's restartFollows field from the inputs the
// plan actually has. §6 states one rule outright — "a probed unverifiable
// revision (`dev` or dirty) always reads as outdated: restart follows. No
// timestamp comparison exempts it" — and the same field must not read "no
// restart" for the two other ways a running host is already known to need one:
//
//   - the host reports itself unhealthy, so the process must be replaced
//     whatever it runs (the health flag is §10's third running-handler
//     condition, computed by the host itself);
//   - the probed revision is verifiable but is not the controller's own, so the
//     host is running someone else's build and only a deploy-plus-restart makes
//     it the build the plan is for.
//
// What a *matching* verifiable revision implies for the push and restart steps
// beyond this — whether an already-current host still needs its process replaced
// — is the deploy decision ladder's to state, and this slice does not guess on
// its behalf: it reports no restart exactly when the host is healthy and already
// runs the controller's revision.
func planRestartFollows(probe hubcore.HostRuntimeProbe, controllerRevision string) bool {
	if !probe.RunningHealthy {
		return true
	}
	if sshconn.UnverifiableVersion(probe.Version) {
		return true
	}
	return probe.Version != controllerRevision
}

// controllerDirty reports whether the running controller's build cannot prove a
// host's build matches it (§6's terminal controller-dirty arm). It is the same
// signal the deploy paths refuse on: a build from a dirty tree carries a version
// any other dirty checkout at that commit would report too.
func (m *hubHostManager) controllerDirty() bool {
	if m.cfg.planControllerDirty != nil {
		return m.cfg.planControllerDirty()
	}
	return strings.TrimSpace(buildinfo.GitDirty) == "true"
}

// registerOpsHandlers installs evener/host/plan on the host surface. It is
// called by registerHostManageHandlers beside the add/list/status/remove/update
// registrations, so the plan rides the same manager, the same live registry and
// the same admission path: the edge's auth admits the connection, the
// registration-time hostManageHandler origin guard refuses a remote-originated
// request, and the handler itself holds nothing.
func (m *hubHostManager) registerOpsHandlers(server *appserver.Server) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostPlan, hostManageHandler(m.Plan))
	// deploy and restart are mutations of the same surface and the same
	// admission: the edge's auth admits the connection, the registration-time
	// origin guard refuses a remote-originated request, and each handler runs
	// its own fixed processing order (app_host_deploy.go).
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostDeploy, hostManageHandler(m.Deploy))
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostRestart, hostManageHandler(m.Restart))
	// operations is the surface's read: no gate, no dial, no registry
	// resolution — the same admission as the rest (controller-local; a remote
	// origin refused) and nothing held while it answers from the store.
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostOperations, hostManageHandler(m.Operations))
}

// Operations implements evener/host/operations (§8, §10): the read-only bounded
// listing of the operation store's records. It is a read in every sense — no gate, no
// dial, no write, no registry resolution — so a removed host's retained history
// stays readable, and a read never attaches anything (the same
// no-lazy-attachment rule `list`/`status` carry). Admission is the host
// surface's: the registration-time origin guard refuses a remote-originated
// request, and the handler keeps the guard for direct callers (tests,
// embedders), exactly as Plan does.
func (m *hubHostManager) Operations(ctx context.Context, params appwire.HostOperationsParams) (appwire.HostOperationsResponse, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostOperationsResponse{}, err
	}
	if m.opsStore() == nil {
		return appwire.HostOperationsResponse{}, appwire.InternalError("the host operation store is not configured, so no operations can be read")
	}
	query, err := operationsQuery(params)
	if err != nil {
		return appwire.HostOperationsResponse{}, err
	}
	page, err := m.opsStore().ReadOperations(query)
	if err != nil {
		return appwire.HostOperationsResponse{}, operationsRefusal(err)
	}
	response, err := operationsResponse(page)
	if err != nil {
		return appwire.HostOperationsResponse{}, appwire.InternalError(err.Error())
	}
	return response, nil
}

// operationsQuery maps §10's params onto the store's read. The store owns the
// filter semantics; this translation only splits the wire's presence rules from
// the store's pointers and refuses a state outside the closed wire set before
// the store ever sees it.
func operationsQuery(params appwire.HostOperationsParams) (hostops.OperationsQuery, error) {
	query := hostops.OperationsQuery{
		Host:              strings.TrimSpace(params.Name),
		ClientOperationID: params.OperationID,
		IncarnationID:     params.IncarnationID,
		ID:                params.ID,
		Limit:             params.Limit,
		Latest:            params.Latest,
	}
	if params.State != "" {
		state, err := validOperationState(params.State)
		if err != nil {
			return hostops.OperationsQuery{}, appwire.InvalidParams(fmt.Sprintf("evener/host/operations: %v", err))
		}
		query.State = state
	}
	if params.Generation != 0 {
		generation := params.Generation
		query.Generation = &generation
	}
	return query, nil
}

// validOperationState checks an operation state against the closed set. The
// store and wire types are aliases, so the work is the check, not a mapping.
func validOperationState(state appwire.OperationState) (appwire.OperationState, error) {
	if !state.Valid() {
		return "", fmt.Errorf("operation state %q is outside the closed set", state)
	}
	return state, nil
}

// operationsRefusal maps the store's read refusals onto §11's envelopes:
// invalid params for a malformed query, anything else is an internal error.
func operationsRefusal(err error) error {
	if errors.Is(err, hostops.ErrInvalidOperationsQuery) {
		return appwire.InvalidParams(err.Error())
	}
	return appwire.InternalError(fmt.Sprintf("reading the operation store failed: %v", err))
}

// operationsResponse renders one store listing as §10's response: the records
// field-for-field, and the top-level pair exactly on host-pinned pages.
func operationsResponse(page hostops.OperationsPage) (appwire.HostOperationsResponse, error) {
	response := appwire.HostOperationsResponse{
		Operations: make([]appwire.OperationRecord, 0, len(page.Records)),
	}
	for _, record := range page.Records {
		wire, err := operationRecordWire(record)
		if err != nil {
			return appwire.HostOperationsResponse{}, err
		}
		response.Operations = append(response.Operations, wire)
	}
	if page.Generation != nil {
		response.Generation = *page.Generation
	}
	response.IncarnationID = page.IncarnationID
	return response, nil
}

// operationRecordWire renders one stored record as §10's OperationRecord. The
// `compacted` marker is set exactly on a read-only replay rebuilt from a dedup
// tombstone.
func operationRecordWire(record hostops.Record) (appwire.OperationRecord, error) {
	state, err := validOperationState(record.State)
	if err != nil {
		return appwire.OperationRecord{}, err
	}
	wire := appwire.OperationRecord{
		ID:                record.ID,
		ClientOperationID: record.ClientOperationID,
		Host:              record.Host,
		Generation:        record.Generation,
		IncarnationID:     record.IncarnationID,
		Kind:              string(record.Kind),
		State:             state,
		CreatedAt:         record.CreatedAt.Format(time.RFC3339),
		UpdatedAt:         record.UpdatedAt.Format(time.RFC3339),
		HostRemoved:       record.HostRemoved,
		Compacted:         record.Compacted,
	}
	for _, entry := range record.Progress {
		wire.Progress = append(wire.Progress, appwire.OperationProgressEntry{
			TS:      entry.TS.Format(time.RFC3339),
			Message: entry.Message,
		})
	}
	if record.Result != nil {
		wire.Result = &appwire.OperationResult{
			OK:         record.Result.OK,
			Message:    record.Result.Message,
			Diagnostic: cloneHostDiagnostic(record.Result.Diagnostic),
		}
	}
	return wire, nil
}

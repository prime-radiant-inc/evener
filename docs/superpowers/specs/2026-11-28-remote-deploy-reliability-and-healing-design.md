# Remote Hub Deploy Reliability, Healing, and Structured Diagnostics

Status: Draft for review (awaiting Jesse's approval before planning and implementation).

## 1. Intent and Why

Remote deploys from a controller hub to managed SSH hosts currently fail in routine multi-host setups and dump nested internal Go and shell error chains directly inline in the UI.

Empirical evidence from the live controller's host-operations journal (`~/.local/state/evener/hostops/operations.json`, 19 retained records + 1 compacted tombstone across four hosts) exposes five recurring failure modes:

1. **Configured `evener_path` vs running hub drift (`m5max`, op 20).** `hub.toml` sets `evener_path = "/Users/jesse/git/prime-radiant/evener/evener"`, while the live hub on `m5max` launched from `/Users/jesse/.local/bin/evener` (symlinked to `~/.local/share/evener/bin/evener`). `evener/host/plan` checks only `DeployRunTargetFor(entry, facts.Home)` and mints a confirmation token anyway. After the operator confirms Deploy, `sshconn.deploySelected` -> `resolveDarwinOwner` -> `hubExecutableMatches` refuses with four nested error prefixes and offers no repair path.
2. **Pre-endpoint binary Catch-22 (`paradise-park`, ops 3, 4, 10 to 14).** An older remote `evener` predating `evener hub endpoint --json` (`hub_endpoint_schema == 0`) exits 1 with `[hub] unexpected arguments: endpoint --json` during `readHostEndpoint`. `readHostEndpoint` classifies that exit 1 as retryable `ErrSSHStart`, causing repeated failing deploy attempts without upgrading the binary.
3. **Controller on-disk binary drift (`flower-garden`, ops 2, 5 to 9).** When the running controller process (`4f282fd`) uses its default own-executable deploy source and its on-disk binary has already been updated (or when two remote binaries exist on different paths), `ownExecutableBuild` stages the on-disk file, pushes it, and post-deploy verification fails with `ErrDeployUnstamped`, pointing at `-deploy-binary` or `-build-source` while hiding the pending controller restart.
4. **Cross-platform deploys without a build source (`m5max`, op 1, `linux/amd64` controller to `darwin/arm64` host).** `evener/host/plan` does not check whether the controller can serve the target platform before minting a token. On a dev controller with no `--build-source`, op 1 failed with `ErrOwnExecutableCannotServe`; on a `snapshot` controller using the SSH `install.sh` fallback, `deployInstaller` (`sshconn/deploy.go:1037-1039`) and `completeDeployLeg` (`sshconn/ensure.go:1012`) enforce exact controller-version equality, so any newer commit published to the mutable `snapshot` release fails terminally with `ErrVersionMismatch` / `ErrDeployUnstamped`.
5. **Raw Go sentinel chains and SSH stderr inline in the UI (`m5max`, `galaxys-edge`, all hosts).** `app_host_deploy.go` records `err.Error()` verbatim in `OperationResult.Message`, `app_host_attach_state.go` stores raw `ev.Err.Error()` in `HostRow.LastAttachErr`, and web (`hosts.tsx` list row and detail sheet) plus native (`HostDetailPage.tsx`) render those strings directly inline.

## 2. Goals, Non-Goals, and Anti-Goals

### Goals

- Make deploys and restarts to online, attached remote hubs reliable across Linux and macOS by using the remote hub's own self-reported launch path and existing in-place `evener/hub/restart` and `evener/update/apply` RPCs, keeping SSH supervision as the fallback for offline, fresh, or older hosts.
- Detect deploy blockers early during `evener/host/plan` (`evener_path` mismatch, controller on-disk drift, cross-platform source limits, `-no-deploy`, pre-endpoint binaries) before the operator confirms.
- Make every common hub-drift state healable directly in the UI: adopt the running hub's path into `hub.toml`, restart the controller hub when its on-disk binary is newer, or run an explicit legacy upgrade for an older remote binary.
- Replace raw shell and Go error dumps in the host list row, web host sheet, deploy/restart dialogs, and native host detail screen with a concise human summary, an inline heal action when applicable, and raw technical output tucked inside a collapsed `Technical details` disclosure.

### Non-Goals

- Replacing SSH as the transport for `evener hub attach --stdio`, binary transfer (`pushBinary`), or cold bootstrap of an offline/uninstalled host.
- Adding new widgets or new widget props to `cmd/evener-hub/frontend/src/widgets/` (compose strictly from existing `InlineNotice`, `Disclosure`, `CodeBlock`, `Button`, `PropertyList`, `Chip`).
- Adding Windows support (Evener ships Linux and Darwin only).
- Changing `hostops` fencing, dedup, retention, custody/quarantine, or per-host gate serialization invariants.
- Automatically mutating `hub.toml` or killing an unverified pre-endpoint remote process during unattended background reconnects without explicit user confirmation.

### Anti-Goals

- Silently rewriting `hub.toml` without operator confirmation.
- Swallowing or discarding raw SSH/command diagnostics (they must remain preserved and inspectable inside the collapsed `Technical details` disclosure and durable `operations.json` record).
- Breaking compatibility with older remote hubs over SSH, older controller hubs viewed by a newer client, or existing persisted `operations.json` files on disk.
- Adding tests that assert on prose phrasing (follow `docs/developing-evener/testing.md`: assert structured codes, heal kinds, and behavioral state transitions).

## 3. Constraints

- **Compatibility policy (`docs/product/README.md#compatibility`):**
  - Controller hub must work with any older remote hub over SSH. Absent optional fields on `evener/host/running` or `CodeMethodNotFound` on `evener/hub/restart` / `evener/update/apply` must fall back cleanly to SSH.
  - Web and phone clients must work with an older controller hub. Absent structured `diagnostic` fields fall back to client-side normalization.
  - Persisted `operations.json` records and tombstones from earlier builds must continue decoding cleanly. All new JSON fields are additive and `omitempty`.
- **Design system (`docs/developing-evener/design-system.md`):** Web UI uses existing barrel-exported widgets only (`InlineNotice`, `Disclosure`, `CodeBlock`, `Button`, `Chip`, `PropertyList`) and CSS tokens only.
- **Origin guards & per-host gate:** Every host mutation (`evener/host/plan`, `deploy`, `restart`, `update`) stays controller-local (`guardControllerLocalHosts`) and preserves the single per-host gate lock order (gate -> mutation lock -> store mutex).
- **Size and PR discipline:** Split implementation into three focused PRs (~1,200 to 1,350 production lines total: PR 1 ~400–450, PR 2 ~500–550, PR 3 ~300–350) so each PR stays reviewable and testable independently.

## 4. Approaches Considered

### Approach 1: Hub-assisted deploy and restart over AppWire, with SSH fallback, one-click healing, and structured diagnostics (Selected by Jesse)

- Use the already-authenticated AppWire connection on online hosts to learn the remote hub's real `launchPath` and restart/self-update capabilities, push binaries directly to that verified path (or invoke `evener/update/apply` for cross-platform published-channel upgrades), and trigger in-place `evener/hub/restart` (`syscall.Exec`, keeping PID, launchd/systemd supervision, environment, and flags).
- Keep SSH process/supervisor restart and `install.sh` as the fallback for offline, fresh, or older remote hubs, while fixing the pre-endpoint binary Catch-22.
- Surface drift and source blockers at `plan` time with structured `HostDiagnostic` + `HostHealAction` so both web and native render concise summaries, inline heal controls, and a collapsed `Technical details` disclosure.
- **Tradeoff:** Larger overall change (~1,200 to 1,350 production lines across three PRs) because it introduces a hub-assisted path beside the SSH fallback. In return, it eliminates the whole class of OS-specific `lsof`/`ps`/`launchctl print`/`/proc/locks` SSH scraping failures on online hosts.

### Approach 2: Harden the existing SSH-only pipeline + add healing and structured diagnostics

- Keep `sshconn`'s SSH process/supervisor scraping (`ownership.go`, `ownership_darwin_remote.go`, `selected_restart.go`) as the primary restart path for all hosts.
- Patch each observed bug individually (`plan` checks, `evener_path` healing, `paradise-park` Catch-22, controller drift check, structured error UI).
- **Tradeoff:** Smaller diff (~500 to 700 production lines across two PRs) with minimal changes to restart mechanics, while leaving every online deploy dependent on 15 to 30 sequential one-shot SSH shell probes that remain fragile to platform output differences and environment edge cases.

**Decision:** Jesse selected **Approach 1**.

## 5. System Design

```mermaid
flowchart TD
    Plan[evener/host/plan] --> CheckCtrl[Check controller build, disk drift, deploy source]
    CheckCtrl -->|controller disk drift| HealCtrl[No-token: controller-restart-required, heal restart-controller]
    CheckCtrl -->|dirty, disabled, or no source| FailPlan[No-token: clear structured diagnostic]
    CheckCtrl -->|ok| CheckRemote[Probe remote via evener/host/running and SSH preflight]
    CheckRemote -->|pre-endpoint or handler-absent| HealLegacy[No-token: old-remote-binary, heal upgrade-legacy-binary]
    CheckRemote -->|evener_path differs from launchPath| HealPath[No-token: target-path-mismatch, heal adopt-running-path]
    CheckRemote -->|matched| Mint[Mint token with strategy, targetPath, targetRevision]
    Mint --> Deploy[evener/host/deploy worker]
    Deploy -->|push| Push[SSH atomic push to resolved launchPath, verify launch-check]
    Push --> RestartRPC[Remote evener/hub/restart over AppWire]
    Deploy -->|remote-self-update| SelfUpdate[Remote evener/update/apply over AppWire]
    Deploy -->|remote-installer or legacy-ssh-upgrade| SSHInstall[SSH install/push to targetPath]
    SSHInstall --> RestartChoice{Attached and supports hub/restart?}
    RestartChoice -->|yes| RestartRPC
    RestartChoice -->|no| RestartSSH[Existing SSH supervisor/process restart or bootstrap]
    SelfUpdate -->|restarting| WaitDrop[Wait for old channel Lost, reattach under gate]
    SelfUpdate -->|unsupported or layout refusal| SSHInstall
    SelfUpdate -->|in-progress or check refusal| FailOp[Record structured deploy-failed diagnostic]
    SelfUpdate -->|restarting false| Verify
    RestartRPC -->|unsupported or pre-drop refusal| RestartSSH
    RestartRPC -->|restarting| WaitDrop
    RestartSSH --> Reattach[Reattach under gate]
    WaitDrop --> Verify[Probe evener/host/running: healthy, verified process, target build]
    Reattach --> Verify
```

The flow above has two cooperating paths:

1. **Plan and heal before mutation:** `evener/host/plan` validates the controller's own deploy capability (including whether the controller's on-disk binary has moved ahead of its running process), checks whether the remote binary supports managed endpoints and running probes, and checks whether a configured `evener_path` agrees with the live remote hub's launch path. Any mismatch returns a structured `HostDiagnostic` with a concrete `HostHealAction` before a token is minted.
2. **Execute via the connected hub first, SSH fallback second:** Once confirmed, same-platform or `--build-source`/`--deploy-binary` deploys push the binary over SSH to the verified target path and invoke `evener/hub/restart` over AppWire. Cross-platform deploys from a `snapshot` or `release` controller without a build source invoke `evener/update/apply` directly on the remote hub (falling back to embedded `install.sh` when the remote cannot self-update). Both wait for the old SSH bridge channel to drop (`ch.Lost()`), reattach under the held gate, and verify the new `ProcessStartTime`, health, and target revision over `evener/host/running`.

### 5.1 Structured Diagnostics and Heal Vocabulary

Add two shared additive wire types in `appwire/types_hosts.go` (regenerated into `appwire-client/typescript`):

```go
// HostHealAction describes one concrete in-place repair a client can invoke.
type HostHealAction struct {
	Kind       string `json:"kind"`                 // "adopt-running-path" | "restart-controller" | "update-controller" | "upgrade-legacy-binary" | "edit-host"
	Label      string `json:"label,omitempty"`      // short button label hint; clients localize/render cleanly
	TargetPath string `json:"targetPath,omitempty"` // populated for "adopt-running-path"
	Channel    string `json:"channel,omitempty"`    // populated for "update-controller"
}

// HostDiagnostic separates concise human-readable failure text from raw technical output.
type HostDiagnostic struct {
	Code    string          `json:"code"`             // closed classification vocabulary below
	Summary string          `json:"summary"`          // single plain sentence, zero Go package prefixes or raw stderr
	Detail  string          `json:"detail,omitempty"` // verbatim raw error/stderr, truncated to fit hostops.MaxOperationMessageBytes before persistence
	Heal    *HostHealAction `json:"heal,omitempty"`
}
```

Closed `HostDiagnostic.Code` constants (declared in `appwire/types_hosts.go`):

- `evener-path-mismatch`: configured `evener_path` resolves to a different binary than the running hub (`Heal: adopt-running-path`).
- `controller-restart-required`: controller's own on-disk binary differs from its running version (`Heal: restart-controller`).
- `controller-dirty`: controller built from a dirty source tree.
- `deploy-disabled`: controller started with `-no-deploy`.
- `cross-platform-no-source`: controller's own binary cannot serve host OS/arch and no build source, deploy binary, or published channel applies.
- `old-remote-binary`: remote binary predates `hub endpoint --json` (`hub_endpoint_schema < hubendpoint.SchemaVersion`), `evener/host/running`, or required launch flags (`Heal: upgrade-legacy-binary`).
- `protocol-newer`: remote host speaks a newer AppWire protocol than this controller (`Heal: update-controller` or `restart-controller` when the controller already has a newer binary on disk).
- `protocol-incompatible`: remote host speaks an older AppWire protocol that cannot be automatically upgraded with the current deploy configuration.
- `unsupported-host`: remote OS/arch has no Evener build.
- `executable-missing`: no Evener binary found on the remote host and no deploy source is configured.
- `invalid-host-config`: host registration carries an invalid `evener_path` basename (`ErrRunTargetUnservable`) or unusable `addr` (`ErrHostAddr`) (`Heal: edit-host`).
- `preflight-failed`: remote preflight or launch-check output could not be decoded (`ErrPreflightDecode`).
- `snapshot-channel-moved`: installer fallback fetched a different commit from a moved channel (`sshconn.ErrVersionMismatch` from `deploy.go:1037-1039`, distinct from pending-launch executable drift).
- `ssh-host-key`: SSH host key verification failed (directs the operator to verify the server key and update the controller account's SSH `known_hosts`; no `edit-host` action because host registration has no server-key trust field).
- `ssh-auth`: SSH authentication failed (`Heal: edit-host`).
- `ssh-unreachable`: SSH could not connect to the host (no route, refused, timeout, DNS) (`Heal: edit-host`).
- `stale-entry`: host configuration or registration changed mid-operation (maps `appwire.ErrorStaleEntry` / `checkOperationFingerprint` drift).
- `restart-failed`: hub restart, pending-launch executable drift (`sshconn.ErrPendingLaunchDrift`), or post-restart verification failed.
- `deploy-failed`: binary build, push, or installation failed.
- `unknown`: fallback for unclassified errors (strips `sshconn:` / `run failed:` prefixes in `Summary`, preserves verbatim error in `Detail`).

Attach `Diagnostic *HostDiagnostic` (`json:"diagnostic,omitempty"`) to:
- `appwire.OperationResult` and `hostops.Result` (persisted in `operations.json` records and compacted dedup tombstones; `Message` stores `diag.Summary` so every consumer reading `Message` gets clean prose, while `Diagnostic.Detail` retains the full raw error).
- `appwire.HostRow` as `LastAttachDiagnostic *HostDiagnostic` (`json:"lastAttachDiagnostic,omitempty"`), with `LastAttachErr` storing `diag.Summary`.
- `appwire.HostPlanNoToken` as `Diagnostic *HostDiagnostic` (`json:"diagnostic,omitempty"`), with `StaleFacts.Message` storing `diag.Summary`.

- **Classifier (`cmd/evener-hub/host_diagnostics.go`):**
One canonical `classifyHostError(hostName string, err error) appwire.HostDiagnostic` inspects typed errors via `errors.Is` / `errors.As`:
- New typed error `sshconn.ExecutableMismatchError{Host, RunningPath, ResolvedRunningPath, ConfiguredPath, ResolvedConfiguredPath}` (introduced in PR 1 in `hubExecutableMatches` and `resolveDarwinOwner`) -> `evener-path-mismatch` with `Heal: {Kind: "adopt-running-path", TargetPath: e.RunningPath}` (emitted only when `path.IsAbs(e.RunningPath)` holds). `RunningPath` must always be an absolute path: populate it from `resolveExecutableName`'s post-`command -v` path (falling back to `ResolvedRunningPath` if still relative) so an ad-hoc bare `evener hub` launch never writes a relative `evener_path = "evener"` into `hub.toml`.
- New sentinel `sshconn.ErrControllerRestartRequired` (introduced in PR 2 alongside its producer in `deploy_flags.go` and wired into `classifyHostError` in PR 2) -> `controller-restart-required` with `Heal: {Kind: "restart-controller"}`.
- `sshconn.ErrEndpointMigration` / `PlanHandlerAbsentError` / `sshconn.ErrLaunchContract` -> `old-remote-binary` with `Heal: {Kind: "upgrade-legacy-binary"}`.
- `sshconn.ErrHostProtocolNewer` -> `protocol-newer`.
- `sshconn.ErrProtocolIncompatible` -> `protocol-incompatible`.
- `sshconn.ErrUnsupportedHost` -> `unsupported-host`.
- `sshconn.ErrExecutableMissing` -> `executable-missing`.
- `sshconn.ErrHostAddr` / `sshconn.ErrRunTargetUnservable` -> `invalid-host-config` with `Heal: {Kind: "edit-host"}`.
- `sshconn.ErrPreflightDecode` -> `preflight-failed`.
- `sshconn.ErrControllerDirty` -> `controller-dirty`.
- `sshconn.ErrDeployDisabled` -> `deploy-disabled`.
- `sshconn.ErrOwnExecutableCannotServe` / `sshconn.ErrDeployArtifactUnusable` -> `cross-platform-no-source`.
- `sshconn.ErrVersionMismatch`: split its two existing producers by adding a wrapped sentinel `sshconn.ErrPendingLaunchDrift` on `pendingRestartState.validateExecutable` (`manager.go:1640-1646`). `ErrPendingLaunchDrift` maps to `restart-failed` (explaining that the on-disk binary changed while a restart was pending); remaining `ErrVersionMismatch` (installer moved-channel refusal at `deploy.go:1037-1039`) maps to `snapshot-channel-moved`.
- `appwire.WireError` with `EvenerErrorInfo == appwire.ErrorStaleEntry` (including `checkOperationFingerprint` at `app_host_deploy.go:1068-1071`) -> `stale-entry`.
- `sshconn.ErrSSHAuth` or `sshconn.ErrSSHStart` whose stderr contains `Host key verification failed` -> `ssh-host-key` (no `edit-host` heal; direct the operator to verify the server key and update the controller account's SSH `known_hosts`); `Permission denied (` / `Too many authentication failures` -> `ssh-auth` (`Heal: edit-host`); `No route to host` / `Connection refused` / `Operation timed out` / `Connection timed out` / `Could not resolve hostname` -> `ssh-unreachable` (`Heal: edit-host`).
- `sshconn.ErrRestart` -> `restart-failed`; `sshconn.ErrDeploy` -> `deploy-failed`.
- Existing `app_host_deploy.go` `failOperation`, `finishEnsureOperation`, and `app_host_attach_state.go` `observe` all route through `classifyHostError`.

**Client-side fallback (`appwire-client/typescript`):**
Export a shared pure helper `normalizeHostDiagnostic(message: string | undefined, diagnostic?: HostDiagnostic | null): NormalizedHostDiagnostic | null` in `@evener/appwire-client`:
- When `diagnostic` is present, return `{ code: diagnostic.code, summary: diagnostic.summary, detail: diagnostic.detail && diagnostic.detail !== diagnostic.summary ? diagnostic.detail : null, heal: diagnostic.heal ?? null }`.
- When `diagnostic` is absent (older controller hub or legacy persisted record) and `message` looks like a raw internal error (contains `sshconn:`, `run failed:`, `exit status `, or stacked `:` prefixes with shell output), derive a clean one-line `summary` and put the verbatim original `message` in `detail`.
- When `diagnostic` is absent and `message` is already a short plain sentence, return `{ code: "unknown", summary: message, detail: null, heal: null }`.

### 5.2 Remote Hub Self-Reporting & Hub-Assisted Deploy/Restart

#### Extending `evener/host/running`
Extend `appwire.HostRunningResponse` with additive `omitempty` fields populated from the hub's existing startup/update state (`app_restart.go` and `app_update.go`):

- `LaunchPath`: `hubLaunchEntrypoint` (symlink-preserving invocation path, e.g. `/Users/jesse/.local/bin/evener`).
- `ResolvedLaunchPath`: canonical `filepath.EvalSymlinks(hubLaunchEntrypoint)` (e.g. `/Users/jesse/.local/share/evener/bin/evener`).
- `RestartSupported`: `hubRestartUsable()`.
- `SelfUpdateSupported`: `hubRestartUsable() && hubInstallTargetMatchesLaunch() && selfupdate.SupportsPlatform(hubUpgradeGOOS, hubUpgradeGOARCH)`.
- `UpgradeChannel`: `buildinfo.UpgradeChannel()` (`"release"` or `"snapshot"`).
- `BuildChannel`: `buildinfo.BuildChannel()` (`"release"`, `"snapshot"`, or `"dev"`).

Extend `hubcore.HostRuntimeProbe` to carry these fields from `probeHostRunning`. Older remote hubs omit them, leaving empty strings / false booleans.

#### Deploy strategies in `evener/host/plan` and `hostops.Token`
Extend `appwire.HostPlan` and `hostops.Token` with additive fields:
- `Strategy` (`"push"`, `"remote-self-update"`, `"remote-installer"`, `"legacy-ssh-upgrade"`).
- `TargetRevision`: for `push` and same-platform `legacy-ssh-upgrade`, the exact controller revision being installed; for channel-based `remote-self-update`, `remote-installer`, and cross-platform `legacy-ssh-upgrade`, the channel tip commit observed at plan time (display reference for the confirmation dialog, while post-install verification checks against either that tip or the channel's live tip so a CI snapshot publish during the human plan-to-confirm window does not falsely fail a healthy upgrade).
- `RestartFollows` (persisted on `hostops.Token` with `omitempty` so `planOperationRun` uses the strategy-aware decision minted by `Plan`; legacy persisted tokens without the field fall back to `planRestartFollows`).
- `RunningLaunchPath`: the remote hub's observed launch path (when known).
- `Channel`: `"release"` or `"snapshot"` when using a published channel (`remote-self-update`, `remote-installer`, or cross-platform `legacy-ssh-upgrade`).

Add four additive `appwire.ErrorInfo` discriminators for remote `evener/hub/restart` and `evener/update/apply` refusals (`appwire/errors.go`, returned by `app_restart.go` and `app_update.go`) so the controller branches on typed wire errors without prose matching:
- `ErrorUpdateInProgress = "update-in-progress"` (`errHubUpdateInProgress`)
- `ErrorInPlaceRestartUnsupported = "in-place-restart-unsupported"` (`errInPlaceRestartUnsupported`, `errHubRestartLaunchPath`)
- `ErrorLocalBuildInstallTarget = "local-build-install-target"` (`errLocalBuildInstallTarget`)
- `ErrorUpdateCheckFailed = "update-check-failed"` (`fresh.CheckError` in `hubUpdateApply`)

Extend `appwire.HostPlanNoToken` reason table (`planNoTokenTerminal` in `app_host_ops.go`):
- Healable (`terminal: false`): `target-path-mismatch`, `controller-restart-required`, `old-remote-binary` (alongside existing `unattached`, `refresh-failed`, `probe-failed`, `handler-absent`, `remnant-open`).
- Terminal (`terminal: true`): `deploy-disabled`, `cross-platform-no-source` (alongside existing `controller-dirty`, `target-unwritable`, `target-missing-prereq`, `target-unit-findings`).

#### Plan-time checks (in order inside `Plan`)
1. **Deploy disabled:** If the controller was started with `-no-deploy`, return `no-token` (`deploy-disabled`, `terminal: true`).
2. **Controller dirty:** Keep `Plan`'s existing unconditional `controller-dirty` refusal (`terminal: true`, `app_host_ops.go:269`) so dirty builds cannot mint deploy tokens whose post-deploy identity is unverifiable.
3. **Controller on-disk drift (when using own-executable default):** Check whether the controller's own on-disk binary at `hubLaunchEntrypoint` differs from its running `buildinfo.Version()` or `hubLaunchBinarySHA256` (reusing `probeLaunchBuild` in `app_update.go` and `launchBinaryDigest` in `app_restart.go`). If drifted and the host requires pushing the controller's own executable (same-platform default source), return `no-token` (`controller-restart-required`, `terminal: false`, `Heal: restart-controller`).
4. **Legacy upgrade gate (`HostPlanParams.AllowLegacyUpgrade`):**
   - When `allowLegacyUpgrade == false` (default):
     - If `!attached`: check the retained `hostAttachState` diagnostic (`m.cfg.state`) before returning `unattached`. If the host's last attach failed with `old-remote-binary` (`ErrEndpointMigration`, e.g. stopped or incompatible pre-endpoint `paradise-park`), return `no-token` (`old-remote-binary`, `terminal: false`, `Heal: upgrade-legacy-binary`) with zero extra SSH dials. Otherwise return `unattached` as today.
     - If attached: refresh SSH preflight and run gated `evener/host/running`. If SSH preflight reports `HubEndpointSchema < hubendpoint.SchemaVersion` (`ErrEndpointMigration`), return `no-token` (`old-remote-binary`, `terminal: false`, `Heal: upgrade-legacy-binary`). If `evener/host/running` returns `CodeMethodNotFound`, return `no-token` (`handler-absent`, `terminal: false`, `Heal: upgrade-legacy-binary`).
   - When `allowLegacyUpgrade == true`: allow detached hosts whose `ErrEndpointMigration` prevented attach (as well as attached `handler-absent` hosts). Run SSH preflight (`manager.Preflight`), explicitly accepting `errors.Is(err, sshconn.ErrEndpointMigration)` when `facts.OS != "" && facts.Arch != ""` (`preflight.go:210-214` returns populated `OS`/`Arch`/`Home`/`UID`/`Version`/`Protocol` facts alongside `ErrEndpointMigration`) and refusing on `ErrHostProtocolNewer`, other transport/host errors, or missing `OS`/`Arch` facts. Run the same deploy-source / cross-platform check as item 6 right here: if no deploy source can serve `facts.OS/facts.Arch` (e.g. a dev controller targeting another platform, or mismatched `--deploy-binary`), return `no-token` (`cross-platform-no-source`, `terminal: true`); if cross-platform on a published channel (`snapshot`/`release`), populate `Channel` and resolve `TargetRevision` from the channel tip (via `selfupdate.Check` on the controller). Resolve the target path by checking `entry.EvenerPath` first, then live supervisor/process executable discovery for a running `evener hub` owned by the SSH user (reusing `parseLaunchdHubs` / `parseSystemdHubs` / `ps` inspection when no `evener_path` is set), then `evenerOnPath`, then `~/.local/bin/evener`. Mint a token with `Strategy = "legacy-ssh-upgrade"`, `TargetRevision`, `Channel` (when cross-platform), `RunningVersion = facts.Version`, `RunningHealthy = false`, `ProcessStartTime = nil`, `FactsRevision = facts.Revision()`, `RestartFollows = true`.
   - **Strategy-scoped 08b admission and worker rule for `legacy-ssh-upgrade`:** Ordinary deploy tokens (`Strategy != "legacy-ssh-upgrade"`) keep 100% of 08b's detached-deploy and running-probe invariants untouched (`startOperation` still refuses detached hosts and `revalidateUnderGate` still runs `probeDeployUnderGate` and `CheckTokenRunningState`, preserving `TestDeployRefusedWhenChannelDetachedEarly` and `TestDeployRefusedWhenProbeFails`). For a token explicitly minted with `Strategy == "legacy-ssh-upgrade"`, all live-channel pre-deploy gates are explicitly waived and replaced with a channel-free SSH preflight captured under the held gate:
     1. `startOperation`'s pre-probe `!attached` refusal (`app_host_deploy.go:220-225`) and `probeDeployUnderGate` (`app_host_deploy.go:243-248`): instead persist a fresh probe epoch for post-upgrade verification and run a channel-free SSH preflight (`manager.Preflight`) under the held gate, accepting `errors.Is(err, sshconn.ErrEndpointMigration)` when `facts.OS != "" && facts.Arch != ""` and storing the resulting `sshconn.Preflight` on `work.legacyFacts`.
     2. `revalidateUnderGate`'s `!attached` refusal (`app_host_deploy.go:504-509`).
     3. `revalidateUnderGate`'s `CheckTokenRunningState` comparison (`app_host_deploy.go:543-549`).
     4. Worker deploy-leg `attachedFactsFor` refusal (`app_host_deploy.go:854-857`, and restart-leg `app_host_deploy.go:951-954`): consume `work.legacyFacts` captured under the gate in step 1 instead of `PreflightIfAttached`.
     `revalidateUnderGate` still verifies `SameRegistration`, `hub.toml` fingerprint, token validity, `FactsAge`, and `TargetPath` (against the legacy target resolver using `work.legacyFacts`). This is a deliberate, strategy-scoped amendment to 08b's detached-deploy rule so pre-endpoint hosts can be healed through the normal confirmation and durable-record pipeline.
5. **Running-executable vs `evener_path` check (standard attached plan):**
   - Determine the remote hub's `(runningLaunchPath, resolvedRunningPath)`:
     - Primary: from `evener/host/running`'s `LaunchPath` / `ResolvedLaunchPath`.
     - Compatibility fallback for older remote hubs (such as `fa494c9` on `m5max`) where `LaunchPath == ""`: run a lightweight read-only `sshconn.ResolveRunningExecutable(ctx, host, facts)` helper (reads `hub endpoint --json` PID + `ps`/`/proc` argv[0], runs `resolveExecutableName` so bare names resolve to an absolute `command -v` path, then canonical `resolveRemotePath`). Only emit `Heal: adopt-running-path` when `path.IsAbs(runningLaunchPath)` holds (falling back to `resolvedRunningPath` if `runningLaunchPath` is relative).
   - If `entry.EvenerPath != ""` and `resolvedRunningPath != ""`:
     - Canonicalize `entry.EvenerPath` on the remote host via `resolveRemotePath`.
     - If canonical `entry.EvenerPath != resolvedRunningPath`: return `no-token` (`target-path-mismatch`, `terminal: false`, `Heal: {Kind: "adopt-running-path", TargetPath: runningLaunchPath}`).
   - Compute `targetPath`:
     - If `entry.EvenerPath != ""`: `entry.EvenerPath`.
     - Else if `runningLaunchPath != ""`: `runningLaunchPath`.
     - Else: `sshconn.DeployRunTargetFor(entry, facts.Home)`.
   - Use this exact same `targetPath` rule in `revalidateUnderGate` during `Deploy` so `Plan` and `Deploy` never disagree on `TargetPath`.
6. **Deploy strategy & cross-platform check:**
   - If controller can push to `facts.OS/facts.Arch` (`--build-source`, matching `--deploy-binary`, or same-platform own executable):
     - `Strategy = "push"`, `TargetRevision = buildinfo.Version()`.
   - Else if controller has an explicit `--deploy-binary` targeting a different platform, OR controller is a `dev` build without `--build-source` (no published channel artifact):
     - Return `no-token` (`cross-platform-no-source`, `terminal: true`).
   - Else (controller is `snapshot` or `release` on a different platform, with no `--build-source`):
     - Channel is the controller's own `buildinfo.BuildChannel()` (`"snapshot"` or `"release"`), displayed explicitly in `DeployDialog` before confirmation (so switching a host across channels, e.g. a `release` controller deploying to a `snapshot` host, is visible to the operator).
     - Query `evener/update/check` over the attached AppWire channel with `{ channel }`.
     - If `evener/update/check` succeeds, has no `CheckError`, and `probe.SelfUpdateSupported` (or `check.InstallTargetMatchesLaunch && check.RestartSupported`):
       - `Strategy = "remote-self-update"`, `Channel = channel`, `TargetRevision = shortCommit(check.LatestCommit)`.
       - `RestartFollows = !probe.RunningHealthy || !selfupdate.CommitIsCurrent(check.LatestCommit, probe.Version)`.
     - Else (older remote hub without `evener/update/check`, or non-standard install layout where `InstallTargetMatchesLaunch == false`):
       - `Strategy = "remote-installer"`, `Channel = channel`.
       - For `release`: `TargetRevision = buildinfo.Version()` (requires stamped `ReleaseTag`, else `cross-platform-no-source`).
       - For `snapshot`: resolve target commit from `check.LatestCommit` if available (or `selfupdate.Check` on controller), so `deployInstaller` verifies against the planned snapshot commit even when the mutable `snapshot` tag moved ahead of the controller's SHA.

#### Execution inside `runOperationWorker`

Add an exported read-only `Channel.Lost() <-chan struct{}` accessor on `sshconn.Channel` (returning its existing private `lost` chan from `cmd/evener-hub/internal/sshconn/channel.go:37`) and three gate-checked helpers on `sshconn.Manager` for in-place restart lifecycle tracking:
- `MarkInPlaceRestartDispatched(name string, holder hostops.Holder) error`: sets `inPlaceDispatched = true` on `pendingRestarts[name]` (preserving the intent until verification succeeds!). While `inPlaceDispatched == true`, `ensureOnce`'s `attachLive()` allows `reattachOperationChannel` to attach directly to the newly exec'd hub without running a duplicate SSH restart leg.
- `ClearPendingRestartForOperation(name string, holder hostops.Holder) error`: deletes `pendingRestarts[name]` ONLY AFTER `refreshOperation` proves `Healthy == true`, `ProcessStartTime != beforeProbe.ProcessStartTime`, and target version match.
- `RetainStartupRecoveryForOperation(name string, holder hostops.Holder) error`: called if `reattachOperationChannel` or `refreshOperation` fails after `ch.Lost()` closed (e.g., new image crashed on startup on an ad-hoc hub). Clears `inPlaceDispatched = false` and sets `pending.start = true, pending.deployment = false` (matching `RestartForOperation` at `operations.go:343-344`) so the supervisor reconnect loop retains crash recovery instead of stranding an ad-hoc hub.

In `planOperationRun` (`app_host_deploy.go:801-816`), populate `opPlan` from the token's strategy-aware fields:
- `plan.strategy = work.token.Strategy` (default `"push"` for legacy tokens)
- `plan.channel = work.token.Channel`
- `plan.targetVersion = work.token.TargetRevision` (falling back to `work.token.ControllerRevision` when empty)
- `plan.restartFollows = work.token.RestartFollows` when `work.token.Strategy != ""` (falling back to `planRestartFollows(...)` for legacy tokens without `Strategy`)

Extend `DeployForOperation` with an explicit `DeployTargetSpec{TargetPath, ExpectedVersion, ExpectedGitSHA, AllowChannelTip, SkipOwnerProbe bool, PredecessorStartedAt *time.Time}` (preserving existing zero-value behavior for all existing callers):
- When `TargetPath != ""` and `host.EvenerPath == ""`: bind `host.EvenerPath = TargetPath` inside the deploy call and persist `setResolvedTarget(host.Name, TargetPath)` so `deployTarget` and `installerDirs` always write to the exact `TargetPath` displayed in the confirmation plan (eliminating inert upgrades when `evener_path` is empty and the live binary sits off non-interactive PATH).
- When `SkipOwnerProbe == true` (used by online hub-assisted `push`, `remote-installer`, and `legacy-ssh-upgrade`):
  - Skip `deploySelected`'s pre-write `resolveOwnedEndpointUsing` block (`deploy.go:1100-1118`) and `checkRetained(owner)` (`deploy.go:1153`).
  - Inside `beforeWrite`: skip the retained-target mismatch guard (`deploy.go:1157-1159`) and skip the entire owner-revalidation/preparation block (`deploy.go:1175-1192`: `revalidateOwnedEndpointUsing`, `checkRetained`, `selectedRestartIntentUsing`, and `prepareSelectedRestartUsing`).
  - When `opts.supersede != nil`: still run `opts.supersede()` (recording the journal supersession note) and store a clean zero `pendingRestartState{}` (replacing any superseded intent cleanly without calling `selectedRestartIntentUsing`).
  - Still run `beforeMutation` (entry/fingerprint validation), `refuseNewerInstalledProtocol`, and `opts.record(target)`. Inside `recordDeployment` (`manager.go:1674-1696`), when `SkipOwnerProbe == true`, explicitly set `intent.selected = nil` and `intent.command = ""` (never inheriting a stale `previous.selected` from an earlier Ensure intent), while keeping `intent.replaced` seeded from `PredecessorStartedAt`, `intent.installTarget = target`, `intent.expectedVersion`, `intent.expectedGitSHA`, and `m.resolvedTargets[name] = target`.
  - Because `pending.selected == nil` holds unconditionally after a `SkipOwnerProbe` push, an SSH fallback to `RestartForOperation` is guaranteed to enter `operations.go:312-335` (`resolveOwnedEndpoint` + `prepareAndStoreRestart` on demand).
- For channel strategies (`AllowChannelTip == true`, used by `remote-installer` and cross-platform `legacy-ssh-upgrade`): `deployInstaller` and `completeDeployLeg` accept an installed version matching either `ExpectedVersion` OR a fresh `selfupdate.Check` channel tip (via `selfupdate.CommitIsCurrent`), and stamp `deploymentIntent.expectedVersion` with the actual verified installed version and `expectedGitSHA = ""` so `deployedBuildNotStamped`, `needsDeployment`, and `completedBy` stay consistent without tripping `ErrDeployUnstamped`.

1. **`push` strategy (online host):**
   - Calls `DeployForOperation` with `DeployTargetSpec{TargetPath: token.TargetPath, ExpectedVersion: plan.targetVersion, ExpectedGitSHA: snapshotPinGitSHA(), SkipOwnerProbe: true, PredecessorStartedAt: plan.beforeProbe.ProcessStartTime}`.
   - If `plan.restartFollows`:
     - **Primary restart (hub-assisted):** Call `evener/hub/restart` over the attached AppWire channel (captured before push).
       - If the RPC returns `{restarting: true}` (or drops with transport EOF/closed after request dispatch): wait for `ch.Lost()` to close (bounded by 15s, so we never reconnect to the old process during its 500ms `hubRestartDelay`). Once `ch.Lost()` closes, call `manager.MarkInPlaceRestartDispatched(entry.Name, holder)` before `reattachOperationChannel`.
       - If the RPC returns typed `ErrorUpdateInProgress` (`tryLockHubUpdate` at `app_restart.go:90-92`) while the channel stays open: fail immediately with structured `restart-failed` (do not fall back to SSH restart and stomp on a concurrent remote update).
       - If the RPC returns `CodeMethodNotFound`, `ErrorInPlaceRestartUnsupported`, any other untyped open-channel refusal, OR if `ch.Lost()` does not close within 15s: leave `pendingRestart` intact (with `inPlaceDispatched == false`) and fall back immediately to `m.cfg.restartHost` (the existing SSH supervisor/process restart path).
     - Reattach under the held gate (`reattachOperationChannel`).
     - Verify via `refreshOperation`: `probe.RunningHealthy == true`, `probe.ProcessStartTime != beforeProbe.ProcessStartTime`, and `probe.Version == plan.targetVersion`. On verified success, call `ClearPendingRestartForOperation(entry.Name, holder)`; on reattach/verification failure after `ch.Lost()`, call `RetainStartupRecoveryForOperation(entry.Name, holder)` so ad-hoc crash recovery stays intact.
2. **`remote-self-update` strategy (cross-platform published channel on online host):**
   - If `plan.restartFollows == false`: verify `probe.RunningHealthy == true` and current channel match, then complete.
   - Check whether the remote already has the current channel tip on disk (`evener/update/check` reports `RestartPending && CommitIsCurrent(check.LatestCommit, check.OnDiskCommit)`): if so, invoke `evener/hub/restart` directly; otherwise invoke `evener/update/apply` with `{ channel: plan.Channel }` (bounded by `hubUpgradeTimeout` from `app_update.go`, 4 minutes).
   - **Refusal and non-restarting branches for `evener/update/apply`:**
     - `{restarting: false}` (the channel already matches the running process): re-verify health and channel currency via `evener/host/running` + fresh `evener/update/check`; complete if current and healthy, else fail with `deploy-failed`.
     - Open-channel typed refusal indicating self-update is unsupported on this remote (`CodeMethodNotFound`, `ErrorInPlaceRestartUnsupported`, `ErrorLocalBuildInstallTarget`): fall back immediately to `remote-installer` + restart.
     - Open-channel typed contention/check refusal (`ErrorUpdateInProgress`, `ErrorUpdateCheckFailed`, or any untyped RPC error while the channel stays open): fail immediately with structured `deploy-failed` diagnostic (do not wait on `ch.Lost()` and do not stomp on an unknown concurrent update on an older hub).
   - On `{restarting: true}` (or transport drop mid-exec): wait for `ch.Lost()` (15s bound), call `MarkInPlaceRestartDispatched` if any prior intent was active, then `reattachOperationChannel`.
   - **Post-update channel verification (handles mutable `snapshot` channel movement):** After reattaching, run `refreshOperation` verifying `Healthy == true` and `probe.ProcessStartTime != beforeProbe.ProcessStartTime`, using a strategy-aware version check that accepts `probe.Version` matching either `plan.targetVersion` OR a fresh post-restart `evener/update/check` `LatestCommit` (via `selfupdate.CommitIsCurrent`), call `ClearPendingRestartForOperation` on success (or `RetainStartupRecoveryForOperation` on verification failure), and record the verified running commit in the terminal success message.
   - If `reattachOperationChannel` fails with `ErrHostProtocolNewer`: record `protocol-newer` diagnostic with `Heal: update-controller` (or `restart-controller` if controller already has an update pending on disk).
3. **`remote-installer` strategy:**
   - Calls `DeployForOperation` with `DeployTargetSpec{TargetPath: token.TargetPath, ExpectedVersion: plan.targetVersion, AllowChannelTip: plan.channel == "snapshot", SkipOwnerProbe: true, PredecessorStartedAt: plan.beforeProbe.ProcessStartTime}` so embedded `install.sh` installs to `token.TargetPath` and `completeDeployLeg` accepts the live snapshot tip without tripping `ErrDeployUnstamped`.
   - Then restarts via hub-assisted `evener/hub/restart` first (wait `ch.Lost()` -> `MarkInPlaceRestartDispatched` -> `reattachOperationChannel` -> `ClearPendingRestartForOperation` after `refreshOperation`, honoring `ErrorUpdateInProgress` no-stomp and falling back to SSH `RestartForOperation` on unsupported refusals), and verifies via `refreshOperation` with the same strategy-aware channel-tip check.
4. **`legacy-ssh-upgrade` strategy (explicit user-confirmed heal for `paradise-park` / `handler-absent`):**
   - Uses `work.legacyFacts` (captured under the gate in `startOperation`) and calls `DeployForOperation` with `DeployTargetSpec{TargetPath: token.TargetPath, ExpectedVersion: plan.targetVersion, AllowChannelTip: plan.channel == "snapshot", SkipOwnerProbe: true}` so it installs atomically over SSH WITHOUT running `evener hub endpoint --json` on the old binary first (still running `checkRunTarget`, `refuseNewerInstalledProtocol`, `setResolvedTarget`, and write-boundary hooks).
   - Re-reads `launch-check --json` on the newly installed binary and confirms `HubEndpointSchema == hubendpoint.SchemaVersion`.
   - Runs `hub endpoint --json` with the NEW binary:
     - If `state == "stopped"`: starts the hub (`bootstrapHub`), captures the verified new process `StartedAt` via extended `RestartResult` into `plan.startedAt`, and attaches under the held gate (`refreshOperation` verifies `probe.ProcessStartTime == plan.startedAt`, `Healthy == true`, and version match).
     - If running (`report.Running != nil`): captures `beforeProbe.ProcessStartTime = &report.Running.StartedAt` before replacement. If attached and remote serves `evener/hub/restart`, calls `evener/hub/restart`, waits for `ch.Lost()`, marks in-place dispatched, reattaches, verifies, and clears pending restart; otherwise attempts verified supervisor/process restart (returning `RestartResult.StartedAt` into `plan.startedAt`), reattaches, and verifies.
     - If a running legacy hub cannot be safely verified/restarted (e.g., owned by another user, ambiguous process, or running from a different binary path than `targetPath`): leave the new binary installed at `targetPath` and end with a truthful `restart-failed` diagnostic naming `targetPath` (stating whether a restart of the service finishes the upgrade or whether the service/launchd unit must be pointed at `targetPath`).
5. **Standalone `evener/host/restart`:**
   - Retains `RecoverDeploymentForRestart` first for any unfinished SSH deployment.
   - When the host is attached, tries `evener/hub/restart` over the attached AppWire channel first (honoring `ErrorUpdateInProgress` no-stomp; on `{restarting: true}` wait `ch.Lost()` -> `MarkInPlaceRestartDispatched` -> `reattachOperationChannel` -> `refreshOperation` -> `ClearPendingRestartForOperation`, or `RetainStartupRecoveryForOperation` on verification failure). Falls back to SSH `RestartForOperation` if the host is detached, `evener/hub/restart` returns `CodeMethodNotFound` / `ErrorInPlaceRestartUnsupported` / untyped open-channel refusal, or the channel fails to drop within 15s.
6. **Stopping unattended `Ensure` loops on unretryable drift (`sshconn/endpoint.go`, `supervise.go`, `deploy_flags.go`):**
   - In `readHostEndpoint`: if `facts.HubEndpointSchema < hubendpoint.SchemaVersion` (when `facts.LaunchCheckKnown` is true) OR if `evener hub endpoint --json` fails with an unsupported-subcommand exit (`unexpected arguments: endpoint`, `unknown command: endpoint`), classify as terminal `ErrEndpointMigration` (stops `ErrSSHStart` looping). Unattended `Ensure` stops and publishes `LastAttachDiagnostic` with `old-remote-binary` (`Heal: upgrade-legacy-binary`).
   - In `sshconn.isTerminal` (`supervise.go:514-539`): classify both `ExecutableMismatchError` and `ErrControllerRestartRequired` as terminal so unattended `Ensure` stops retry loops on `evener_path` drift or controller on-disk drift and immediately publishes `LastAttachDiagnostic` with its heal action. Explicit `Connect` retries fresh after healing.
   - In `ownExecutableBuild` (`deploy_flags.go`): before copying `art.path` from disk, check if the on-disk binary's build commit differs from the running controller's `buildinfo.Version()` (or `hubLaunchBinarySHA256` changed). If so, return terminal `sshconn.ErrControllerRestartRequired` so unattended `Ensure` surfaces `controller-restart-required` (`Heal: restart-controller`) immediately.

### 5.3 UI Presentation and One-Click Healing

#### Web UI (`cmd/evener-hub/frontend/src/panes/settings/sections/hosts.tsx`, `src/stores/hostOps.ts`)
- **Host list row (`ListRow`):** `rowMeta` displays ONLY the clean `summary` from `normalizeHostDiagnostic(...)` (for failed operations or `lastAttachError`). Raw shell/Go error strings never appear in the list row.
- **Shared `HostDiagnosticNotice` helper inside `hosts.tsx`:**
  - Composes existing widgets only:
    - `<InlineNotice tone="danger" live={...} action={healButton}>{diag.summary}</InlineNotice>`
    - When `diag.detail` is non-null: `<Disclosure id={disclosureId} summary="Technical details"><CodeBlock text={diag.detail} /></Disclosure>` (collapsed by default; `CodeBlock` already ships with copy support!).
- **Used in three places in `hosts.tsx`:**
  1. `HostSheet` attach error (`row.lastAttachError` / `row.lastAttachDiagnostic`).
  2. `HostSheet` operation block (failed/interrupted operations use `tone="danger"` with `HostDiagnosticNotice`; in-flight and completed operations keep neutral `InlineNotice`).
  3. `DeployDialog` `no-token` arm and refusal notice.
- **In-place heal actions (all inside `hosts.tsx` / `hostOps.ts`):**
  - `adopt-running-path`: Button label `Use ${targetPath}` (or `Adopt running path`). Calls `hostsStore.update` updating ONLY `evenerPath: targetPath` with the live row's `(generation, incarnationId)` pair, then calls `hostsStore.connect(name)`. Inside `DeployDialog`, automatically calls `hostOpsStore.plan(name)` once connected so the user immediately sees the ready-to-confirm plan.
  - `restart-controller`: Button label `Restart this hub`. Calls `hubUpdateStore.getState().restart()`.
  - `update-controller`: Button label `Update this hub`. Calls `hubUpdateStore.getState().installAndRestart()`.
  - `upgrade-legacy-binary`: Button label `Upgrade older binary`. Inside `DeployDialog` (or opening `DeployDialog` from `HostSheet`), calls `hostOpsStore.plan(name, { allowLegacyUpgrade: true })` to display the confirmation plan and let the user confirm.
  - `edit-host`: Opens `HostEntryDialog` in edit mode for that host.
- **Deploy confirmation dialog (`DeployDialog`):** Adds `Strategy` (`Push from this hub` / `Remote self-update (snapshot)` / `SSH installer` / `Legacy binary upgrade`) and `Target revision` rows to the existing `PropertyList`.

#### Native Phone UI (`mobile-native/src/hub/HostDetailPage.tsx`)
- Replace the raw monospace `Last error` block with `normalizeHostDiagnostic(row.lastAttachError, row.lastAttachDiagnostic)`:
  - Show the concise human `summary` in normal danger footnote/body text (not raw monospace).
  - If `detail` is non-null, render a collapsed `Technical details` disclosure row in the same `Group` that toggles showing the raw monospace detail on tap.
  - Also fetch the host's newest operation record (`evener/host/operations` with `{ name, latest: true, limit: 50 }`) when viewing `HostDetailPage`: add an additive `Latest bool` (`latest,omitempty`) field to `appwire.HostOperationsParams` / `hostops.OperationsQuery` that returns only the single newest record for `name` (since `hostops.ReadOperations` sorts ascending by ID, `limit: 1` without `latest: true` would return the oldest record). When talking to an older controller hub that ignores `latest` and returns ascending records, the native client reads the tail entry (`operations[operations.length - 1]`, bounded by `DefaultTerminalPerHost = 50`). Ignoring older incarnations via `operationShownOnHost` rules, if the newest operation for the current incarnation failed (`state == "failed" | "interrupted"`), display its normalized diagnostic summary, collapsed `Technical details` toggle, and applicable heal action (`adopt-running-path`) right in a `Last deploy` / `Last restart` group — so online drift failures like `m5max` op 20 are visible and healable on the phone too.
  - Whenever an active attach or latest-operation diagnostic carries `heal?.kind === "adopt-running-path"` and `heal.targetPath`, render an action `Row` (`Use running hub path`) that calls `hosts.update` with `evenerPath: heal.targetPath` and reconnects via `hosts.connect(name)`.

## 6. PR Breakdown and Size Budget

| PR | Scope | Estimated Production Lines |
| --- | --- | --- |
| **PR 1** | Structured diagnostics & clean error UI: `HostDiagnostic` / `HostHealAction` + `HostOperationsParams.Latest` in `appwire` + `hostops` + generated TS client, `sshconn.ExecutableMismatchError` and `sshconn.ErrPendingLaunchDrift`, `host_diagnostics.go` classifier (covering all existing sentinels, `stale-entry`, and new typed errors), `normalizeHostDiagnostic` fallback in `@evener/appwire-client`, web `hosts.tsx` / `hostOps.ts` `InlineNotice` + `Disclosure` + `CodeBlock` UI, native `HostDetailPage.tsx` summary + expandable technical details + newest-operation (`latest: true` / tail fallback) failure display. | ~400–450 |
| **PR 2** | Hub-assisted deploy/restart, strategy minting, & reliability fixes: `Channel.Lost()`, `MarkInPlaceRestartDispatched` / `ClearPendingRestartForOperation` / `RetainStartupRecoveryForOperation`, `evener/host/running` self-reported launch/restart/update fields, 4 typed `appwire.ErrorInfo` discriminators on `app_restart.go`/`app_update.go`, `hostops.Token` (`Strategy`, `TargetRevision`, `RestartFollows`, `RunningLaunchPath`, `Channel`) + `DeployTargetSpec` (`TargetPath`, `SkipOwnerProbe` across supersede/retained/`recordDeployment`, `AllowChannelTip`, `PredecessorStartedAt`) minted in `evener/host/plan` alongside worker execution, `evener/hub/restart` + `ch.Lost()` wait + post-verify clear + `ErrorUpdateInProgress` no-stomp + SSH fallback, cross-platform `remote-self-update` (`evener/update/apply` typed refusal ladder + post-install channel-tip verification), controller on-disk drift detection (`ErrControllerRestartRequired` + `isTerminal` + classifier wiring), terminal `ExecutableMismatchError` in `Ensure`, `paradise-park` pre-endpoint Catch-22 fix (`ErrEndpointMigration` classification + legacy preflight acceptance, `legacy-ssh-upgrade` 4-site admission/worker waiver + detached SSH preflight + cross-platform source/channel check + `beforeProbe`/`StartedAt` verification proof + legacy supervisor/process target discovery). | ~500–550 |
| **PR 3** | Plan-time drift/source detection & one-click healing UI: `evener/host/plan` `evener_path` vs running-hub drift check (including Day-1 fallback `ResolveRunningExecutable` for older remote hubs like `fa494c9`), controller on-disk drift & `-no-deploy` / `cross-platform-no-source` early refusals, detached `old-remote-binary` check via retained attach diagnostic, unified `Plan`/`Deploy` target-path resolution, web + native in-place heal actions (`adopt-running-path`, `restart-controller`, `update-controller`, `upgrade-legacy-binary`, `edit-host`), evergreen doc updates (`docs/product/subsystems.md`, `docs/evener-hub-remote-operations.md`). | ~300–350 |

## 7. Verification Strategy

- **Go unit & integration tests (scripted SSH runner + in-process AppWire servers, deterministic, no network):**
  - `host_diagnostics_test.go`: every sentinel/typed error maps to the expected `Code`, non-empty clean `Summary` (no `sshconn:` prefix), preserved verbatim `Detail`, and expected `Heal.Kind` + payload.
  - `hostops` round-trip tests: legacy `operations.json` without `diagnostic` decodes cleanly; new records and compacted tombstones round-trip `Diagnostic` and `Heal`.
  - `app_host_deploy_test.go` / `app_host_ops_test.go`:
    - Online push + `evener/hub/restart` completes without running SSH `lsof`/`ps`/`launchctl` probes, waits for old channel drop before reattaching, supersedes a prior retained deployment intent (both explicit-op and Ensure-originated) cleanly under `SkipOwnerProbe`, preserves ad-hoc startup recovery if verification fails after `ch.Lost()`, honors `ErrorUpdateInProgress` without stomping, and falls back to SSH restart when `evener/hub/restart` returns `CodeMethodNotFound` or `ErrorInPlaceRestartUnsupported`.
    - Cross-platform `snapshot` controller plans and executes `remote-self-update` via `evener/update/apply`, succeeds when `LatestCommit` is newer than controller SHA, and reports `protocol-newer` cleanly if the remote moves to a newer protocol.
    - Controller on-disk binary drift (`RestartPending`) is caught in `Plan` and `ownExecutableBuild` with `controller-restart-required` + `restart-controller` heal.
    - `evener_path` mismatch (both new remote hub reporting `LaunchPath` and older remote hub via `ResolveRunningExecutable`) is caught in `Plan` with `target-path-mismatch` + `adopt-running-path` heal carrying the live launch path.
    - Pre-endpoint binary (`HubEndpointSchema == 0` / `unexpected arguments: endpoint --json`) stops looping in `Ensure`, surfaces `old-remote-binary`, and upgrades cleanly through `Plan(allowLegacyUpgrade: true)` -> `Deploy`.
- **Web tests (`make test-web` + `ds-audit.mjs`):**
  - `hostOps.test.ts` and `hosts.test.tsx`: host row renders only `summary`, host sheet renders `InlineNotice` (`tone="danger"`) + collapsed `Technical details` `Disclosure` expanding to reveal `detail`, client fallback normalizes legacy raw `sshconn:` strings from older hubs, and each heal button invokes the right store action (`hostsStore.update` + `connect` + `plan`, `hubUpdateStore.restart`, `plan({ allowLegacyUpgrade: true })`).
- **Native tests (`make test-native`):**
  - `HostDetailPage.test.tsx`: renders clean `summary` instead of raw mono dump, expands `Technical details` on tap, and executes `adopt-running-path` heal action.
- **Evergreen docs:** Update `docs/product/subsystems.md` (S07, S02, S03, S05) and `docs/evener-hub-remote-operations.md` alongside the code changes.
- **Live fleet qualification boundary:** Automated PR verification stays deterministic (scripted SSH + in-process AppWire + CI). Rebuilding/restarting the live hub on `magic-kingdom` and healing/deploying to `m5max`, `flower-garden`, `paradise-park`, and `galaxys-edge` happens only as an explicit post-merge step when Jesse requests it.

## 8. Decisions Made vs Left to the Builder

### Decided by Jesse
- Overall direction: **Approach 1** (hub-assisted deploy and restart over AppWire with SSH fallback, in-place healing, and structured error UI).
- Core requirements: remote deploys must be robust and reliable across hosts, hub config/state drift must be healable, and raw shell/Go errors must stay out of inline UI.

### Proposed calls (for Jesse to check while reviewing)
- **Three-PR split (~1,200 to 1,350 production lines total: PR 1 ~400–450, PR 2 ~500–550, PR 3 ~300–350)** to keep every PR focused, testable, and fast through CI and RoboRev.
- **`legacy-ssh-upgrade` strategy-scoped exception to 08b's detached-deploy rule:** Ordinary deploy tokens keep 100% of 08b's attached-channel and running-probe checks; only a token explicitly minted via `Plan(allowLegacyUpgrade: true)` waives pre-deploy attachment so pre-endpoint hosts (`paradise-park`) can be healed through the normal confirmation and durable operation pipeline.
- **Terminal unattended `Ensure` classification on drift:** `ExecutableMismatchError`, `ErrEndpointMigration`, and `ErrControllerRestartRequired` all stop unattended retry loops and surface their structured healable diagnostic on `HostRow` immediately; explicit `Connect` retries fresh after healing.
- **`adopt-running-path` writes `evener_path = launchPath` explicitly** (e.g. `/Users/jesse/.local/bin/evener`) so non-interactive macOS SSH `PATH` omissions never break later reconnects.
- **Cross-platform `remote-self-update` follows the controller's build channel (`snapshot` or `release`)** (shown explicitly in `DeployDialog` before confirmation, including any channel switch) and verifies post-install against either the plan-time tip or a fresh post-install channel check so a CI publish during the human confirm window never fails a healthy upgrade.
- **Native `HostDetailPage` reads the newest host operation (`latest: true` with ascending-tail fallback for older hubs)** beside `lastAttachDiagnostic` so online deploy-time drift (such as `m5max` op 20) and its `adopt-running-path` heal surface on the phone too.
- **Keep `Plan`'s unconditional `controller-dirty` refusal** (same as today) so dirty controller builds cannot mint UI deploy tokens.
- **`OperationResult.Message` and `HostRow.LastAttachErr` carry the concise human `Summary`**, while `Diagnostic.Detail` preserves the full verbatim technical error.
- **Live fleet rollout/healing on `magic-kingdom` and your four hosts is held until after merge** unless you want me to run it right after the PRs land.

### Left to the builder
- Exact Go helper names, file organization inside `cmd/evener-hub/` and `sshconn/`, and CSS class names inside `hosts.module.css`.
- Exact timeout constants for waiting on `ch.Lost()` (suggested: 15s) and polling intervals inside `reattachOperationChannel`.
- Exact TypeScript parser regexes in `normalizeHostDiagnostic` for legacy hubs without `Diagnostic`.
- Exact order of rows in `DeployDialog`'s `PropertyList`.

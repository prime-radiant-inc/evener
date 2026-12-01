# Remote hub operations

Run the hub near the repositories and tools it manages, then connect your browser through a protected connection. This guide covers both a browser reaching one remote hub and a hub managing additional execution hosts. Credentials, paths, and processes belong to the execution host—not the browser's machine.

## Choose the topology

```mermaid
flowchart LR
  Browser[Your browser] --> Tunnel[SSH tunnel or protected TLS edge]
  Tunnel --> Hub[Remote hub]
  Hub --> Local[Sessions on hub host]
  Hub --> SSH[SSH connection to managed host]
  SSH --> Remote[Host hub and session daemons]
```

For one remote machine, start with an SSH tunnel to its loopback hub. For several machines, configure managed hosts in the hub. A tunnel forwards a port; it does not copy your repository, provider credentials, or laptop environment.

## Connect to one remote hub

Prerequisites: SSH access, an installed Evener build on the remote host, a repository there, and a provider connection available to the remote user. Use the [installation guide](getting-started.md) rather than assuming a source checkout is an installed runtime.

On the remote host, start the hub on loopback:

```sh
evener hub --addr 127.0.0.1:9180
```

The startup authorization URL contains a bearer credential. Keep the terminal and supervisor logs private. Do not copy that URL into a ticket or chat.

On your laptop, open the tunnel:

```sh
ssh -N -L 9180:127.0.0.1:9180 hubbox.example
```

Replace `hubbox.example` with your SSH host. If local port 9180 is occupied, use a different **local** port, such as `19180:127.0.0.1:9180`. Visit the remote hub's authorization URL through `http://127.0.0.1:9180` (or your chosen local port), preserving its private token path.

Check transport without displaying credentials:

```sh
curl -fsS http://127.0.0.1:9180/api/health
```

Then open New session, select the remote working directory, and [connect a provider](connecting-a-provider.md) on that host. Confirm the host, directory, and model before starting. A healthy HTTP endpoint is not proof of provider access.

Existing sessions on that host appear beside local ones. Their Send, Steer, Queue, Stop and other controls follow what the session's daemon advertises and the controller can forward; a session with no running daemon resumes on Send. See [Remote session actions](product/remote-sessions.md).

## Trust boundary

The hub uses a long-lived capability token stored at `<hub_state_root>/auth-token`. New token files are mode `0600`; an existing file's mode is not automatically repaired. `/auth/<token>`, `/api/health`, `/api/device-pairing`, and PWA icons are public exceptions; other routes require authorization. [Device pairing](device-pairing.md) uses an invitation and requires approval before releasing credentials, rather than requiring the hub token or cookie. The cookie is HTTP-only and SameSite=Lax. This is full hub access, not per-user roles.

Hub serves plain HTTP. Do not expose it directly to an untrusted network. A private VPN also needs access controls and a firewall. If you deliberately bind to `0.0.0.0:9180` or `[::]:9180`, every permitted interface can accept connections; set those controls **before** changing the bind address.

For a TLS reverse proxy, use its `https://` origin in the authorization URL. Hub's cookie uses `Secure=false` to permit direct loopback HTTP; configure the proxy to add `Secure` before offering access over an untrusted network. Protect WebSocket connections as well as ordinary HTTP. Never put the capability in a public proxy access log.

## Configure the service host

Use the same service user for the hub, repositories, provider configuration, and diagnostics. Set XDG paths in its supervisor environment before starting the hub. A GUI login shell and a system service need not have the same environment.

This complete `/etc/evener/hub.toml` example assumes the service user owns private directories beneath `/var/lib/evener`:

```toml
addr = "127.0.0.1:9180"
hub_state_root = "/var/lib/evener/state/evener"
run_dir = "/var/lib/evener/state/evener/run"
state_glob = "/var/lib/evener/state/evener/projects/*"
past_index_db = "/var/lib/evener/state/evener/index.db"
spawn_timeout = "30s"
past_index_rebuild_interval = "60s"
past_results_per_page = 50
api_log = false
```

Start it through your supervisor with `XDG_STATE_HOME=/var/lib/evener/state` and an appropriate private `XDG_CONFIG_HOME`. The paths in TOML are literal; TOML does not expand `$HOME`.

```sh
evener hub --config /etc/evener/hub.toml --evener /usr/local/bin/evener
```

Adjust the executable path to the installed build. `--addr` overrides the configured listener; `--evener` selects the runtime used for local daemons. Use [Configuration](configuration.md) for launch defaults; do not create a second credential hierarchy in `hub.toml`.

`run_dir` contains rendezvous records and logs, including daemon access tokens. Keep it private. `state_glob` must match the actual durable session directories. An invocation-level `EVENER_STATE_DIR` override can put sessions outside the usual project layout; changing only the index glob does not move those sessions.

## Managed execution hosts and deployment

A managed host needs SSH connectivity, the required tools, and repository/configuration paths on that host. Use host-scoped settings for provider connections and launch defaults. Check the selected host before saving a credential or trusting a repository launch file.

### Remote Manager and input support

A Manager manages sessions reachable through its own hub. Start it with
`manager: true` in the AppWire `thread/start` parameters; anyone authorized to
start a session may set that immutable bit. The daemon persists and reports it,
and the hub reads the projection. A Manager on hub B uses B for `job_status`
and other management calls, even when someone views or starts it through hub A.
Hub A does not install a runtime binding on B's Manager.

```mermaid
flowchart LR
  Manager[Manager on A] --> A[Hub A, existing RemoteHubSource]
  A --> Bridge[Authenticated identified SSH bridge]
  Bridge --> B[Hub B]
  B --> Worker[Ordinary worker on B]
```

A local Manager on hub A sends to an ordinary worker on SSH-hosted hub B through
A's existing `RemoteHubSource`. Manager input uses a private envelope on that
authenticated, identified bridge. B qualifies the caller with A's durable hub ID
before saving its attribution, so the actor cannot be mistaken for a session on B.
The real-stack [TestE2E_ManagerAcceptance](../cmd/evener-hub/e2e_manager_acceptance_test.go)
exercises `delegate_send`, the remote worker's `ask_user`, the Manager's answer,
and the saved actors. It also checks a Manager on B using B's own hub for `job_status`.

The existing authenticated connection exchanges the hubs' persisted IDs. This
identifies cooperating hubs; it is **not cryptographic isolation between hostile
token holders**. A hub bearer token is not a hub identity. Tool arguments cannot
supply caller authority or actor metadata.

Session configuration supplies Manager schemas even while transport is down.
Calls may report unavailable, but healthy ordinary session work continues.
Resume, process restart and Clear preserve the Manager bit; fresh roots and forks
do not inherit it. See [Manager sessions](automation.md#manager-sessions).

The shared remote source carries text Send, Queue and Steer, plus skill and command input **only when the target advertises those capabilities**. Human and Manager input use the same remote mutation receipts and target validation. Unsupported input modes stay unavailable; unrelated remote mutations are not advertised. Reads, status and sandbox approval use their existing routes.

Manager worker creation reaches any host the Manager's hub can reach through the
`delegate` branch's optional `hub.host`: the hub's roster is the authority, an
unknown or unreachable host is refused there, and the receiving hub spawns
locally under its own cwd/model validation. An absent host keeps the historical
local default. Discovery of an empty remote host and its model catalog still
does not create a worker there on its own.

The real two-hub localhost SSH
[remote approval test](../cmd/evener-hub/manager_readiness_approval_test.go)
checks a restricted worker's denied write, a Manager's shared watch and approval
without a browser subscriber, the changed file and the saved Manager-attributed
decision and successful tool result. Only the external model responses are
scripted. Live-model behavior and non-localhost deployment remain unqualified.

**Remote Manager `job_watch` uses the same shared hub subscription path as human clients.** It supports targeted status, question, approval and communicate notifications plus accepted terminal completion. Question/answer/completion and saved Manager actor attribution are qualified through real two-hub SSH acceptance without a browser. A Manager attach or clear preserves existing human subscribers. Daemon socket reconnect is separately checked for local and remote routing with the original human subscriber retained; this is not a claim about SSH bridge reconnect. Resync re-reads authoritative state regardless of event selectors, retains the watched execution on the same generation, and ends the old watch on replacement.

Run the actual SSH acceptance explicitly with
`EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1 go test ./cmd/evener-hub -run '^TestE2E_ManagerAcceptance$' -count=1`.
It uses a new test-owned localhost SSH directory and reaps fixture daemons before removal.
`TestE2E_ManagerRemoteSharedInput` exercises real remote-wire routing locally, not SSH.

**Connect preserves a compatible running hub.** The controller verifies its live AppWire handshake and uses that same channel without replacing the binary or restarting the process. A different build label or unavailable cross-platform artifact does not prevent connection. Host details report the remote process's build, or unknown when the handshake omits build metadata.

Connect still provisions a missing installation or upgrades a proven older one. A host whose protocol is newer than the controller's is refused rather than downgraded; update the controller. An explicit Connect can start a stopped compatible installation after proving no hub is listening; mid-run background reconnect cannot. Authentication, transport and malformed-handshake failures remain connection errors and do not authorize deployment. Explicit Deploy keeps its plan, confirmation and requested-build verification.

On a `snapshot` controller, Connect verifies an installer-installed commit against the published `snapshot` channel tip rather than the controller's own commit, so a controller behind the tip still provisions and upgrades hosts. A newer AppWire protocol or endpoint schema is refused, and a commit the channel does not name stays an unverified-commit refusal.

**Startup reconnects the hosts that were attached last run.** The controller
records the registration identity of each remote host that reaches attached
state in `<hub_state_root>/attached-hosts/state.json`, outside `hub.toml`. On
startup it reconnects those hosts in the background: a compatible running hub
reattaches unchanged, a stopped compatible hub is started under the
explicit-Connect rules above, and transient failures retry with bounded
backoff. A configured host that has never connected stays dormant. Removing or
editing a host clears its remembered attachment, and an open teardown remnant
fences it, so those hosts stay disconnected until you connect them again. If the
state file cannot be opened, the hub starts normally, serves the hosts it
knows, leaves the file in place for repair, and pauses startup reconnect until
a start can open it.

Add a host through the hub's host settings, or merge a `[[hosts]]` entry into the controller's `hub.toml`. This complete TOML example names one SSH target and an advisory project root:

```toml
[[hosts]]
name = "buildbox"
ssh = "buildbox.example"
user = "developer"
roots = ["/srv/projects"]
```

Replace these example values with paths and an account on the remote machine. Optional `evener_path`, `config_path`, and `addr` identify a nondefault remote executable, hub config, and listener. `key_path` selects an SSH private-key file; it is a path, never the key contents. The exact fields are defined in [HostConfig](../cmd/evener-hub/config.go).

`hub.toml` holds the hosts and your settings. The hub rewrites it in place when a host is added, edited or removed, and comments and formatting are not preserved. The machine records behind those changes (each host's identity and generation, mutation receipts, removal tombstones, and teardown repair) live in the hub's operation store under its state root, so editing `hub.toml` by hand never touches them. A `hub.toml` written by an earlier build that still carries those record sections is moved into the store at the first start, and the original is kept beside it as `hub.toml.pre-records`.

If the operation store cannot be opened, the hub keeps serving the hosts in `hub.toml` and the rest of its work. The hub retries a failed open a few times as it starts. Host add, edit and remove are refused as unavailable while the store is not open, and are taken again when the hub is started with a store that opens. A store file too damaged for its history to be carried over is left exactly as it is; once the file is repaired or removed, the next start opens the store and the host records move into it. Records the store holds in a shape this build cannot read (written by a newer build) pause host changes the same way until a build that reads them runs.

| Hub startup option | Effect |
| --- | --- |
| `--deploy-binary /absolute/path/to/evener` | Use a prebuilt artifact; target and Evener identity are checked |
| `--build-source /absolute/path/to/checkout` | Cross-compile from an Evener source tree on the controller |
| `--no-deploy` | Disable push and installer deployment paths |

`--no-deploy` wins over the other options; `--deploy-binary` wins over `--build-source`. When installation is required, a cross-platform host cannot run the controller's own executable, so the hub may use a published release/snapshot installer instead. Development, dirty, or unstamped builds cannot always be pinned to a published artifact. These source constraints do not apply to using an already-compatible installation. A host that needs provisioning still needs a suitable artifact and deployment permission.

The [hub deployment reference](evener-hub.md#deploying-to-remote-hosts) retains the exact artifact, dirty-build, atomic replacement, identity, and retry rules. After an interrupted deployment, the connection manager reconciles the pending replacement against its captured requested build and predecessor process. A compatible handshake alone cannot settle that operation, and later disk changes cannot redefine its target. Inspect the operation's status when recovery remains unresolved; response loss does not prove the remote write failed.

Automatic recovery retains the host-entry check that authorized the unfinished
work. If that entry changes, it refuses further writes or restarts while keeping
the pending work. Restore the entry and retry, or issue a fresh Restart to accept
the changed entry after validation. Fresh Restart keeps the originally requested
build and installation target; it does not silently retarget the work. Replaying
the same operation ID or reconnecting cannot authorize the changed entry. A new
confirmed Deploy can replace the unfinished request at its first authorized write.

### Hub-assisted in-place restart and cross-platform channel deploys

Online remote hubs self-report their symlink-preserving `launchPath`, canonical `resolvedLaunchPath`, and `restartSupported` on `evener/host/running`. When `evener_path` is unset and the serving hub reports an absolute installable `launchPath` (basename `evener`), `Plan` and `Deploy` revalidation bind that path so pushes and installer upgrades replace the serving binary instead of installing beside it.

`evener/host/plan` records the chosen `strategy` (`push`, `remote-installer`, or `legacy-ssh-upgrade`), `targetRevision`, and optional `channel` on `HostPlan`, and persists `strategy`, `targetRevision`, `restartFollows`, and `channel` on the confirmation token. Same-platform hosts and controllers whose deploy source can push (`Manager.WillPush`) plan `push`. Cross-platform hosts on a published controller channel (`release` or `snapshot`) plan `remote-installer`, pinning the stamped release version or bounded current snapshot tip (dev, dirty, or tag-less controllers with no cross-compile source refuse terminally with `cross-platform-no-source`). When the caller explicitly sets `allowLegacyUpgrade: true`, a detached host blocked by `ErrEndpointMigration` (pre-endpoint binary), an attached pre-endpoint host (`endpoint-migration`), or an attached host whose hub predates `evener/host/running` (`handler-absent`) may plan `legacy-ssh-upgrade`, resolving an unset `evener_path` from bounded running-process or PATH discovery (preserving installable symlink paths while deduplicating canonical targets), installing over SSH, verifying `hub_endpoint_schema` (refusing newer schemas with `ErrHostProtocolNewer`), and restarting through `RestartLegacyWithResultForOperation` (which resolves pre-endpoint Linux/Darwin launchd and ad-hoc predecessors from the `starting` state while keeping all user, executable, config, root-lock, and successor endpoint-schema checks). `legacy-ssh-upgrade` is a one-time migration path and does not retain unattended mid-drop recovery state: if SSH drops before the binary is replaced, re-plan and retry; if SSH drops after the new binary is written and before the old pre-endpoint process restarts, restart the remote hub process once on the host and click Connect. During execution, `remote-installer` installs via the remote installer script (`AllowChannelTip` accepts a mutable snapshot tip that advanced between `Plan` and install, verifies the installed launch contract, refuses a newer AppWire protocol with `ErrHostProtocolNewer` before restarting, preserves the shared backing directory when an explicit `evener_path` is a cross-prefix symlink alias, and updates the pending intent and post-restart target version to the verified installed commit). The Deploy confirmation dialog displays `Install method` (`Remote installer`) and `Channel` for published-channel plans, `Observed snapshot tip` (noting it may advance before installation) for mutable `snapshot` plans versus exact `Target revision` for `push` and pinned `release` plans, and `Controller revision` when the target revision differs from the controller's own build.

When the selected install target positively matches the serving hub's reported launch path (directly or via canonical remote path resolution for binary pushes; directly matching `launchPath` for `remote-installer`, since `install.sh` replaces `targetPath` itself rather than following a cross-prefix alias) and `restartSupported` is true, online push and `remote-installer` deploys skip redundant pre-write SSH process scraping (`SkipOwnerProbe`) and invoke `evener/hub/restart` over the attached AppWire channel first (bounded by a 15-second RPC deadline and 15-second `Channel.Lost()` wait). After the old channel drops, the controller marks any active pending deployment intent in-place dispatched so reattach attaches directly to the replacement, and clears that intent only after `evener/host/running` proves health, a new `processStartTime`, and the target version; if verification fails after the channel drops, the controller retains an entry-bound startup recovery intent (converting any active deployment intent, or recording a start intent for a standalone restart when the expected version is known; empty versions never fabricate unprovable intents) so an ad-hoc hub is not stranded. Standalone `evener/host/restart` first checks the staged launch-contract protocol (`CheckInstalledProtocol`) of the recorded `launchPath` (binding its staged build version before `exec`) before invoking `evener/hub/restart`, refusing newer staged protocols while keeping the compatible hub attached. Bridge-originated `evener/hub/restart` and `evener/update/apply` requests preserve configured ephemeral listener arguments (such as `127.0.0.1:0`) so the controller rediscovers the successor's bound port through `hub-endpoint.json`, while direct browser clients keep bound-port URL preservation. Typed `update-in-progress` refusals fail without stomping; unsupported refusals, omitted launch paths (older remote hubs), distinct target installations, or drop timeouts fall back to SSH ownership and restart checks; timed-out restart RPCs reconcile the serving process before deciding whether SSH fallback is safe.

### Plan-time drift detection and one-click healing

`evener/host/plan` validates controller and target readiness before minting a confirmation token, returning structured `HostDiagnostic` payloads on `HostPlanNoToken.diagnostic` for the closed diagnostic vocabulary:

- **`deploy-disabled` (terminal):** Refused immediately when the controller was started with `--no-deploy`.
- **`controller-dirty` (terminal):** Refused unconditionally when the controller was built from a dirty source tree.
- **`controller-restart-required` (healable, `restart-controller`):** Refused when the plan would push the controller's own executable and the on-disk binary drifted from the running process's startup digest or `buildinfo.GitSHA` commit. Explicit `--deploy-binary` and `--build-source` pushes are not blocked by controller disk drift.
- **`cross-platform-no-source` (terminal):** Refused when no deploy source can serve the host's OS/architecture, including when an explicitly pinned `--deploy-binary` targets a different platform (the planner does not silently fall back to a published channel).
- **`target-path-mismatch` (healable, `adopt-running-path` or `edit-host`):** Refused when the host's configured `evener_path` resolves to a different executable than the running hub reports on `evener/host/running` (or is missing/dangling while the hub runs elsewhere, including before `endpoint-migration` or custom-basename refusals on an attached probe-capable hub). `Plan` offers one-click `adopt-running-path` only when the running hub's own recorded `launchPath` is distinct from `evener_path`, installable (an `evener`-named path outside `<prefix>/share/evener/bin/evener`), and still resolves to `resolvedLaunchPath`; otherwise it offers `edit-host`. Older hubs whose `evener/host/running` response omits launch paths still surface `evener-path-mismatch` with `adopt-running-path` at Deploy time through SSH ownership verification.
- **`endpoint-migration` / `handler-absent` (healable, `upgrade-legacy-binary`):** Returned when an attached host's preflight reports `ErrEndpointMigration` or its running probe is absent, or when a detached host's retained, non-retired `lastAttachDiagnostic.code` is `old-remote-binary` (evaluated with zero extra SSH dials).
- **Basename `evener` prerequisite:** Remote deploys require the target executable's basename to be `evener` (`checkRunTarget` / `DeployRunTargetFor`), because `install.sh` and managed deployment always install the runtime as `evener`. `adopt-running-path` is offered only when the running hub's absolute launch path satisfies `DeployRunTargetFor` and is not a bare managed backing binary (`<prefix>/share/evener/bin/evener`, which would cause `installerDirs` to nest a second `share/evener/bin`); if a host runs a custom-named binary (for example `/opt/custom/evener-hub`) or directly from a managed backing file, mismatch diagnostics offer `edit-host` instead of an un-deployable one-click adoption, while manual host configuration still permits Connect and standalone Restart against that binary.

### Structured host failure diagnostics

The controller classifies every deploy, restart, and attach failure (both terminal `EventFailed` and retryable post-failure `EventState` attach errors) into a structured `HostDiagnostic` (`code`, concise `summary`, bounded verbatim `detail`, and optional `heal` carrying a `HostHealAction{kind, targetPath}`) persisted on `OperationResult` (including compacted dedup tombstones) and projected on `HostRow.lastAttachDiagnostic`. Both `HostRow.lastAttachError` and `OperationResult.message` retain the bounded verbatim failure text so existing clients that do not read `diagnostic` keep the actionable target, policy, and failure cause while updated clients render `diagnostic.summary` inline, offer the concrete heal control, and fold `diagnostic.detail` behind **Technical details**.

Notable classification and heal rules:

- Executable path mismatches (`sshconn.ExecutableMismatchError`) map to `evener-path-mismatch` with `Heal: adopt-running-path` (`targetPath` set to the running absolute launch path) when the running path satisfies `DeployRunTargetFor` (basename `evener`, excluding bare `<prefix>/share/evener/bin/evener` backing files), and `Heal: edit-host` otherwise.
- Controller on-disk binary drift (`sshconn.ErrControllerRestartRequired`, when the controller's own-executable deploy source changed digest against the startup launch digest or changed commit against `buildinfo.GitSHA`) maps to `controller-restart-required` with `Heal: restart-controller`.
- Pending-launch executable drift (`sshconn.ErrPendingLaunchDrift`) maps to `restart-failed`, separate from installer channel movement (`snapshot-channel-moved`).
- Dirty controller refusals (`sshconn.ErrControllerDirty`) identify the unverified selected deploy source while preserving the documented recovery paths (rebuilding from a clean checkout or using this controller's own executable for same-platform hosts).
- Unusable supplied artifacts (`sshconn.ErrDeployArtifactUnusable`) map to `deploy-failed` and direct the operator to `-deploy-binary`, separate from cross-platform own-executable refusals (`ErrOwnExecutableCannotServe`, `cross-platform-no-source`).
- Pre-endpoint and missing-probe errors (`ErrEndpointMigration`, `PlanHandlerAbsentError`, `ErrLaunchContract`) map to `old-remote-binary` with `Heal: upgrade-legacy-binary`.
- Newer remote protocols (`ErrHostProtocolNewer`) map to `protocol-newer` with `Heal: update-controller`, so the controller verifies the latest build on its default channel before installing or restarting (avoiding blindly execing an older staged binary).
- Present remote binaries that fail to execute during `launch-check` (for example missing execute permissions / exit 126) map to `preflight-failed` while preserving the existing attach refusal, reserving `old-remote-binary` for missing capabilities.
- Invalid host configuration (`ErrHostAddr`, `ErrRunTargetUnservable`), SSH authentication failures (`ssh-auth`), and unreachable SSH hosts (`ssh-unreachable`) carry `Heal: edit-host`. Untrusted SSH host keys (`ssh-host-key`) carry no `edit-host` heal and direct the operator to verify the server key and update the controller account's SSH `known_hosts`.
- Unmatched `ErrSSHStart` command failures produce a concise step-naming summary while retaining the full exit status and stderr in `detail`.

`evener/host/operations` supports `latest: true` to return at most one newest matching record for a host, prioritizing genuinely in-flight (`pending` or `running`) operations over settled and historical `orphan-unverified` records and ranking settled records by the journal's monotonic terminal sequence (so a parent Restart that fails after an attach-first install wins over the higher-ID install record).

Web Settings -> Hosts (`HostSheet`, `DeployDialog`, `RestartDialog`, and remnant-repair dialogs — served to both browser clients and the iPhone app through the hub's hosted web workspace) renders the concise summary inline, offers inline one-click heal buttons for all five `HostHealAction` kinds (`adopt-running-path`, `restart-controller`, `update-controller`, `upgrade-legacy-binary`, and `edit-host`), and folds `detail` behind a collapsed **Technical details** disclosure, including retryable Connect SSH refusals whose failure settled without recording a row attach diagnostic and `handler-absent` deploy plans on older remote hubs. `adopt-running-path` uses the shared `hostEntryWithEvenerPath` helper from `@evener/appwire-client` so every other host field (`address`, `user`, `keyPath`, `configPath`, `addr`, `roots`) is preserved against the live `(generation, incarnationId)` pair, then connects and (inside `DeployDialog`) re-plans. `update-controller` runs `evener/update/check` on the controller's default channel first before invoking `evener/upgrade` and `evener/hub/restart`, surfacing RPC and response `checkError` failures, non-applicable dev-build refusals, launch-path mismatch refusals when an update is available outside the managed installation, already-up-to-date answers, and install/restart failures directly on the host surface, and taking the restart-only shortcut only when the check succeeds and confirms the staged on-disk commit already matches the channel's latest build (while Settings -> Hub -> Updates keeps the explicit Restart action for operators who deliberately staged another build). `upgrade-legacy-binary` opens or re-plans `DeployDialog` with `allowLegacyUpgrade: true` without executing an unconfirmed deploy. The disclosure is keyed by the failure's own content, so a replacement failure starts folded while re-rendering the same failure keeps the reader's expansion.

Web Settings -> Hosts reads the newest persisted operation via `evener/host/operations` with `latest: true` and `limit: 200` (matching the store's single-page maximum, so an older hub that ignores `latest` still returns a host's full 50-terminal retained window plus any live record on one page, which `latestOperationFromPage` ranks active-first and then by `updatedAt` with ID breaking ties), refreshing when opening a host, on connection recovery or replacement, on attachment changes, and after Connect settles while preserving locally tracked in-flight operations.

Client-side `normalizeHostDiagnostic` and `resolveAttachDiagnostic` in `@evener/appwire-client` strip recognized transport wrappers and embedded exit-status/stderr tails from legacy or unannotated raw errors without splitting meaningful colons inside the cause, and keep fresh Connect failures visible over stale row diagnostics.

Unattended `Ensure` stops retry loops immediately and publishes the structured diagnostic on `HostRow` for three unretryable drift classes: `ExecutableMismatchError` (`evener-path-mismatch`), `ErrControllerRestartRequired` (`controller-restart-required`), and `ErrEndpointMigration` (`old-remote-binary`, including an older remote binary exiting with unsupported `endpoint --json` arguments). Explicit `Connect` retries fresh after the operator heals the drift. Each hub also shares one process-start instant across `/api/health`, `hub-endpoint.json`, `evener/hub/restart`, and `evener/host/running`.

## Restart and upgrade safely

Record the actual supervisor job, executable, flags, and config paths when provisioning. Keep environment sources private. Restart that exact service rather than killing every process named `evener`; session daemons can share the same executable name.

Stopping the hub does not stop every session daemon. Existing daemons keep their running build after the executable on disk is replaced. Finish or stop them deliberately if an upgrade requires all sessions to use the new build. The hub lock prevents two hubs sharing one state root; a lock error is not a reason to delete the lock file.

After restart:

1. Check `/api/health` through the same route the browser uses.
2. Compare its version and startup time with the intended deployment.
3. Reconnect to an existing session and confirm its transcript is visible.
4. Start a small, explicitly authorized new task only when provider access needs a live check.

The first three checks do not validate model generation. See [upgrades and migration](evener-hub.md#upgrading-and-migrating-safely) and [storage and backups](security.md#storage-and-backups). A backup of the controller does not automatically back up managed hosts.

## Recover a failed connection

| Failure | Next check |
| --- | --- |
| Tunnel refuses connection | Remote hub listener, SSH forwarding, local port collision |
| Browser unauthorized | Correct hub's private capability and origin |
| Host unavailable | SSH authentication and connectivity before provider debugging |
| Build mismatch | Deployment source, target platform, stamped build, `--no-deploy` policy |
| Model absent only remotely | Credentials and endpoint variables on the selected host |
| Settings saved on wrong machine | Host selector and file paths, not browser storage |
| Session disappeared after restart | Effective `run_dir`, `state_glob`, XDG paths, and daemon health |

Keep logs private. Redirected and supervisor startup logs contain a safe browser address, not a private authorization URL. Interactive terminal startup can print the private link; retrieve it explicitly with `evener hub login-url [--config PATH]` using the same selected host configuration. Treat that link as a password, not diagnostic output. For a report, include sanitized host labels, build identities, timestamps, and the exact failure—not tokens, full environments, or whole rendezvous records. [Troubleshooting](troubleshooting.md) gives read-only diagnostic commands.

## Managed SSH attachment

The controller invokes `evener hub attach --stdio [--config PATH]` on the selected host executable. Attachment resolves the selected config and live endpoint on that host before reading its token. It never uses `[[hosts]].addr` as a connect URL or takes `public_url` as a local target. `addr` remains a server-listener override for authorized fresh bootstrap, and the server retains `--addr`. The attachment command rejects its former `--addr` option.

An explicit Connect (`evener/host/attach`) marks its dial context (`sshconn.WithAcceptNewHostKey`) so the initial `uname -s` preflight probe first queries native `ssh -G -v -E <log>` (preserving OpenSSH's own user- and system-mode relative include resolution for `yes`, `no`, or `accept-new` and recording every config file loaded) and, when the effective value is `ask`, checks a temporary `-F` config including the account's `~/.ssh/config` and `/etc/ssh/ssh_config` ahead of a `Match final all` fallback (`StrictHostKeyChecking accept-new`), adding `-o StrictHostKeyChecking=accept-new` only when the fallback resolves to `accept-new` and every native config file was either read by the fallback or verified readable with no `StrictHostKeyChecking` directive (preserving explicit `ask`, `yes`, and `no` directives, including inside relative system includes, while allowing unrelated drop-ins such as `SendEnv`). OpenSSH then honors `ssh_config` and records a never-seen host's first key in the controller account's `known_hosts`, allowing a brand-new machine to be added without editing that file first. Every later command in the same attempt, Manager/thread-list discovery dials, startup and background reconnects, `AttachUnderGate`, and `Plan`'s preflight keep strict verification, and a changed key still fails closed as `ssh-host-key`.

For an explicit direct attachment, `evener hub attach --stdio --hub-url http://127.0.0.1:PORT [--config PATH]` must agree with the verified selected instance. The bridge requires literal-loopback HTTP, bypasses proxies, refuses redirects and verifies each authenticated socket before sending the token. A listener reachable only on a non-loopback interface remains usable by direct clients, but not by this SSH bridge.

Before automatic deployment or restart, the manager reads `evener launch-check --json` without a protocol filter. `hub_endpoint_schema: 1` is required independently of the reported AppWire protocol. An endpoint-capable binary with an older AppWire protocol can use the existing authorized upgrade path. An installed binary lacking supported endpoint capability requires an operator's manual upgrade/migration, without killing the running hub or rewriting config. A genuinely absent executable can still be installed through the authorized fresh-host path. A failed SSH connection or cancellation is neither absence nor migration.

Managed lifecycle decisions resolve the selected executable, configuration and state root. A `config_path` host entry needs no paired `addr`. Neither `[[hosts]].addr` nor the manager's bootstrap listener option is a probe target. Before automatic or explicit deployment writes the executable, the manager proves predecessor capability and process/service ownership and retains selected launch intent. Retained repair writes only its pinned install target, without remote lock authorization. The newly installed pathname cannot retroactively authorize an unsupported old running image. Stopping a live owner requires a matching live report (boot ID, PID, config and root) and an unchanged launch definition. Missing or mismatched evidence refuses before the stop and preserves pending intent. If the selected process is gone, a validated start does not stop anything or require remote lock evidence; the new hub takes its own lock or exits.

On a Linux host, ownership proof reads the selected state root's existing
`hub.lock` inode through the global `/proc/locks` table
(`selectedLockRemote`): a successful read that returns no owner under ambient
lock churn is retried at most three times within one SSH command, and sustained
unrelated churn can still leave discovery empty. Retries are an availability
mitigation, not a completeness guarantee, and never create, unlink, replace or
acquire the lock. When a known candidate PID is available (for example a
supervisor's MainPID), the candidate is proven independently by reading only
that process's own `/proc/<pid>/fdinfo` for the matching FLOCK WRITE row
(`selectedLockPIDPreferring`); a global probe that failed for any other reason
keeps its refusal rather than being papered over by the candidate.

The owner's environment is extracted with a portable byte-stream reader rather
than shell tooling (`ownerEnvironmentRemote`): `/proc/<pid>/environ` is decoded
as NUL-delimited bytes on the remote host, where only the `HOME`,
`XDG_CONFIG_HOME`, `XDG_STATE_HOME` and `EVENER_HUB_LISTEN_ADDR` keys are
retained. Unrelated values are filtered before stdout crosses SSH, and values
are streamed rather than passed as command arguments, so no private
environment value reaches the controller or a child process's argv.

Restarts revalidate selected intent and wait for a verified successor PID/birth, boot and build with the expected service association. Every readiness poll resolves the endpoint again, so wildcard and port-zero listeners can move without freezing an old bound port into configuration. Attachment then discovers and verifies that new endpoint before sending a credential. A non-loopback-only listener is an attachment limitation, not permission to change the server configuration.

An explicit attach may start a stopped selected owner. Existing service definitions are preserved. Only a fresh ad-hoc start applies `[[hosts]].addr` (ahead of the internal `HubListenAddr` default) as listener intent. With neither override, current remote config/defaults apply. Failed first starts and stopped replacements retain selected intent for root, registration and service revalidation, rather than replaying stored shell text or guessing from another port. This retry state lives only in the manager process, separate from durable operation receipts. Recorder hooks, operation identities and the per-host gate still cover the lifecycle.

### Disposable SSH lifecycle check

The opt-in `TestHostDeployPipelineContainerE2E` runs real SSH add/attach, fresh
installation, confirmed deployment and restart against a fresh Alpine container
per row. It covers a bootstrap listener override, default-path config with a
custom port, explicit config/custom state root, wildcard binding and port zero.
It checks process/socket identity, authenticated AppWire marker readback,
single-use confirmation, operation identities, unchanged config and installation,
and survival of an unrelated default-port hub. An owned holder keeps the retired
ephemeral port occupied, forcing the port-zero successor to use a new port.

```sh
env -u EVENER_SSH_E2E_HOST EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1 EVENER_SSH_E2E_CONTAINER=1 \
  go test ./cmd/evener-hub -run '^TestHostDeployPipelineContainerE2E$' -count=1 -timeout=160m -v
```

This writes only to disposable resources and needs a local Docker daemon and
the test image/toolchain. Ordinary tests skip it. A Docker/tool/platform skip is
missing live evidence, not a successful SSH journey. The container runs ad-hoc
Linux hubs, not systemd or launchd. The separate script harness below uses command
fixtures. Neither check establishes real supervisor behavior or guaranteed retry
availability under concurrent lock churn.

## Worktree launchd deployment

If Hub was submitted to launchd as its own job, `scripts/ops/deploy-hub.sh`
automates the rebuild-and-restart sequence for the current worktree:

```bash
scripts/ops/deploy-hub.sh --label com.example.evener-hub --config /absolute/path/to/hub.toml --timeout 30
```

The script requires the Node/npm toolchain already used by `make build-hub`.
It manages only an existing `gui/UID` launchd job whose executable is this
worktree's `evener`. Without `--label`, exactly one evener-like label must
exist. `--config` is optional and must agree with the service's selection; it
does not change the service. The script rejects its old `--addr` option.

Before building, it associates the job's PID, effective user, argv, working
directory, relevant environment and endpoint config/state root. It invokes
`hub endpoint --json` with that context, not the calling shell's listener or
config overrides. Two labels sharing a binary do not share service identity.
The selected definition and process are revalidated after `make build-hub`
and immediately before `kickstart -k` of that label alone. Build retains the
existing atomic executable replacement, with no rollback claim on failure.

Health availability and restart authority are separate. A healthy associated
report proves that running generation's endpoint capability. With damaged or
unreachable metadata, recovery instead needs the selected process's open
state-root lock file and an executable text mapping matching the inspected
binary's device/inode, plus schema-1 `launch-check --json`. The mapping is
corroboration under the same-user accidental-wrong-instance boundary, not
kernel lock or hostile-user attestation. A newer file at the same pathname
does not prove old-image capability. Unknown association/provenance refuses
before build/restart; a positively unsupported image requires manual migration.
A stopped selected job with a stopped endpoint and capable installed image
can be started, including on a retry after a failed replacement. No retry
receipt or capability cache is persisted by this script.

Success requires fresh selected endpoint reports with the new service PID,
changed process generation, changed boot when previously known, expected git
version (including `-dirty`) and backend SHA, and the same config/root. Reports
are re-queried during readiness, including when port zero gets a new port.
An interrupted kickstart's status is advisory only when this independent
successor proof succeeds. Neither a default listener nor `public_url` is
probed. The service definition and environment are never rewritten, and actual
ephemeral ports never become listener configuration.

Inspection commands have five-second and combined 64-KiB stdout/stderr bounds.
The build has a 15-minute and 8-MiB combined-output bound; `--timeout` (1–3600
seconds) bounds successor verification. Console errors omit raw command output.
Only build stdout/stderr is captured in `build.log` inside a new private
`evener-deploy-build-*` directory under the operating system temporary directory
(`TMPDIR` when set). The directory is mode `0700`, the file `0600`, and its path
is printed before make starts. It may contain secrets: inspect it privately,
never paste it wholesale into shared logs. Service/environment inspection
output is not included. Both build streams share the 8-MiB capture limit, in
arrival order; overflow retains only that prefix and stops the build's process
group. A deadline also stops that group and retains the available partial log.

On a nonzero build exit, output-limit failure or deadline, the script never
kickstarts the service and reports build completion as false. The predecessor
PID shown is the last inspected state, not a promise that the process or disk
binary is unchanged. There is no rollback. Failed or interrupted builds leave
the private log for diagnosis until you remove its named directory, or the
operating system's temporary-file cleanup removes it. No automatic retention
period is promised. A successful make removes its log and directory immediately,
even if a later revalidation/restart fails. Diagnostic creation failure refuses
before make; a diagnostic write failure stops the build and may leave a partial
file. Failure reports
the phase, last observed selected PID and whether build/restart completed or
was attempted; it does not delete endpoint records or user work. Missing
inspection evidence or an unresolvable launchd/ps representation refuses
rather than guessing. The disposable test is
`bash scripts/ops/deploy-hub-endpoint-test.sh` (Python 3 test prerequisite).
It exercises the actual script under strict command fixtures, not real macOS
launchd or SSH.

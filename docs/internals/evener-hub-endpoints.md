# Hub listeners and advertised origins

Listener settings, endpoint discovery, the SSH attach bridge and the worktree launchd script. People running a hub read [Evener hub](../evener-hub.md) and [remote hubs](../evener-hub-remote-operations.md).

The hub listener and a client destination are different settings. `evener hub --addr` (or `-addr`) and top-level `addr` in `hub.toml` choose where the server binds. `EVENER_HUB_LISTEN_ADDR` overrides TOML. A client URL is an HTTP(S) origin and does not choose the server listener.

The server resolves the listener in this order: supplied `--addr`/`-addr` > present `EVENER_HUB_LISTEN_ADDR` > present top-level `addr` > `127.0.0.1:9180`. Presence matters: `EVENER_HUB_LISTEN_ADDR=` and `--addr=` fail validation rather than falling back. The listener is `host:port`; port `0` asks the operating system for an available port. Wildcard listeners such as `0.0.0.0:9180` are allowed. The configured address stays the configured address after binding; the bound address may differ if the port was zero.

For example:

```toml
addr = "0.0.0.0:9180"
public_url = "https://evener.example.com"
```

`public_url` is an optional **advertised origin**, not a TLS switch or a listener override. A reverse proxy can serve HTTPS while the hub binds local HTTP. Its accepted form is `http://host[:port]` or `https://host[:port]`, with an optional root slash, no credentials, path, query or fragment. Tokens stay in their separate credential fields. The hub publishes this origin in startup output, default device invitations and browser login links; an explicit invitation origin takes precedence. Without it, browser login uses the actual listener's advertised-host fallback and pairing keeps its reachable-origin discovery. Unsafe or unreachable invitation origins fail invitation generation without disabling direct clients.

For a one-off server override, use `evener hub --addr 127.0.0.1:0`. For a persistent environment override, set `EVENER_HUB_LISTEN_ADDR=127.0.0.1:9280` before starting the server. A supplied flag wins over that variable even if it is empty and invalid. The server still accepts both `--addr=value` and `-addr value`.

`mobile_base_url` has been removed; replace it with `public_url` in `hub.toml`. `EVENER_HUB_ADDR` has also been removed; for a server listener use `EVENER_HUB_LISTEN_ADDR`, and for a client destination use `EVENER_HUB_URL` when the client supports it. The server refuses a retired setting even if a new setting is present. No config file or running service is rewritten automatically. Avoid putting credentials in these settings or in copied diagnostics.

## Inspecting the actual listener

`evener hub endpoint --json [--config PATH] [--addr HOST:PORT]` inspects the selected configuration without starting a hub, creating a lock or reading a credential. `--addr` affects the **configured** listener in this inspection; it does not relocate a running hub. The one-object JSON result has `schema_version: 1`, `state` (`stopped`, `starting`, `running`, `unavailable`), `config_path` (an existing file's canonical path; a relative selection resolves from the physical working directory, as the kernel opens it), `config_exists`, `hub_state_root`, `configured_listen_addr`, `listen_source` (`flag`, `env`, `config`, `default`), and optional `public_url`. A non-running result has no `running` record and may give a machine-readable `reason`. A held lock without a published record is `starting`; a held lock with invalid or unreachable metadata is `unavailable`. A free lock is `stopped` even when a crashed hub left an old record. An unbound `:0` has no discoverable assigned port.

The hub publishes `<hub_state_root>/hub-endpoint.json` with mode `0600` after binding the listener and constructing the HTTP handler, immediately before serving. The file contains its `boot_id`, PID, health start time, selected config path and state root, requested listener and source, **actual** bound address, local origin, optional literal-loopback origin, and optional advertised public origin. It contains no token. The hub keeps `hub.lock` on the same inode while it serves, replaces stale endpoint metadata only while holding that lock, and retires only its own published generation. A hub that stops retires its record before it closes its listeners and releases the lock last, so while it finishes readers see `starting` and never dial a port it has given up. A hub that takes the lock first withdraws any record its predecessor left behind, so until it publishes its own, readers see `starting` and never a dead address. An edit to `hub.toml` can change the report's configured listener while `running` still describes the original live listener. Changing `hub_state_root` selects a different owner; it does not search other roots.

The selected hub root must use local storage. Best-effort OS classification
refuses recognized nonlocal storage before credentials or mutation, including
for endpoint inspection. Refusal exits with an error, not a `stopped` result or
bootstrap authorization. A missing admitted root stays missing on inspection.
Linux ownership combines exclusive flock with an OFD marker on the same
descriptor, while discovery uses a non-owning `F_GETLK` query. Darwin queries
its flock without the Linux marker. Coordinate upgrades of all owners and
inspectors, do not mix flock-only Linux owners with the new query. See
[local state and manual relocation](evener-hub-state.md) for preservation,
recovery and the limits of detection and platform evidence.

## The local socket

Commands on the hub's own machine (`endpoint`, `login-url`, `restart` and `attach --stdio`, including an SSH attach from another computer, which runs `attach --stdio` on the host) reach the hub over a Unix socket at `<hub_state_root>/hub.sock`. The socket serves the same HTTP handler as the TCP listener and requires the same bearer. The hub opens it after taking `hub.lock`, before publishing its endpoint record, and removes it on exit; a socket left by a crash is replaced at the next start. When the state root cannot hold a socket, because its path is too long for a socket address (104 bytes on macOS) or its filesystem has no Unix sockets, the socket goes in a fresh owner-only directory under `/tmp` and `hub.sock` is a symlink to it.

A command sends nothing on the socket until the kernel reports that the listening process runs as the command's own user. When there is no socket to reach, the command uses the hub's TCP listener instead, and accepts an answer there only while the hub's endpoint record is still published. A socket that answers is final: if it reports a different instance, or the hub goes away after the command found it there, the command fails instead of trying TCP. That covers a hub still running a version from before the socket, one that could not create it (it logs why and keeps serving), and one in a container or service whose `/tmp` or user the command does not share. Browsers, phones and other remote clients always use TCP.

On startup, human diagnostics identify the configured listener and source, actual bound listener, advertised connection/public origin and locally usable origin. A credential-bearing browser link goes only to the actual stderr descriptor when it is a terminal. Files, pipes and service logs receive the plain origin and a retrieval hint, not the link. The hub never opens another terminal to bypass redirection.

`evener hub login-url [--config PATH]` deliberately writes one browser login link and a newline to stdout, including if you redirect it. The link signs in one browser, once, within ten minutes, and holds no hub token; until then anyone with it can log in. The command selects a verified running instance, reads its existing `<hub_state_root>/auth-token` to ask it for the link with `evener/signIn/createLink`, and uses that instance's published `public_url` or actual bound address; edited but un-restarted TOML cannot change the link. It does not start a hub, make a token, open a browser or edit config. While the hub is starting, it waits up to 30 seconds for it. If the hub is stopped, still starting after that, unavailable, too old to make such a link, or its token is unreadable, it returns an error without a link.

`evener hub restart [--addr host:port] [--config path] [--timeout duration]` uses the same verified running-endpoint discovery to request an in-place exec restart and waits until the successor incarnation answers (see [Restarting the hub](../evener-hub.md#restarting-the-hub)).

Discovery reports `running` only after checking the held lock, a bounded private same-user record, and token-free `/api/health` on a connection to the hub: its local socket, or without one the recorded numeric TCP address, which must be assigned to this machine. The health check verifies that the answering process publishes the recorded `boot_id`, start time and bound address. Over TCP it does not prove that the answering process holds the bearer token. `public_url` is never a probe target. A specific interface remains the local origin; wildcard IPv4 and IPv6 use their same-family loopback address. A scoped IPv6 bind has no portable local origin and is reported unavailable for automatic discovery rather than being rewritten. A client that will send an automatically selected token must repeat the token-free check on **each authenticated connection itself**, drain the health response, then reuse that exact open connection for its authenticated request. A separate probe followed by a new unchecked connection is not sufficient.

For a hub without a reachable local socket, run it only on a machine whose local accounts are trusted to bind its port: health alone identifies the listener there. The SSH bridge performs the same checks on the remote host.

## SSH attachment

`evener hub attach --stdio [--config PATH]` discovers the selected running hub on the host. While that hub is starting, it waits up to 15 seconds for it. It reads that instance's existing token only after live discovery and uses its literal-loopback HTTP origin for the AppWire bridge. It does not start a hub. `--hub-url ORIGIN` is an optional explicit destination that must normalize to the selected instance's loopback origin. An empty or mismatched URL fails before token selection. The former attach `--addr` flag is rejected, while the server's `--addr` remains supported.

The bridge bypasses proxies, rejects redirects and checks the published instance identity on the actual WebSocket connection with token-free health before sending the bearer. A non-loopback-only listener cannot be attached through this bridge, even if direct clients can reach it. Neither `public_url` nor a bootstrap listener override supplies the bridge destination.

The SSH manager probes `launch-check --json` without `--protocol` and requires `hub_endpoint_schema: 1` independently of AppWire compatibility. An installed binary without supported endpoint capability requires manual migration before automatic install or restart. A verified absent executable may still use the authorized fresh-install path. Transport and cancellation errors are not migration or absence.

Ensure, automatic deploy, explicit deploy and restart resolve the selected executable, configuration and state root through `evener hub endpoint --json`. Config-only host registrations need no paired `addr`. Presence comes strictly from the verified endpoint report (`running`, `starting`, `stopped` or `unavailable`), never from a guessed default port or remote process/service-table scraping. Replacing an already-running hub uses in-place `evener/hub/restart` over AppWire and verifies health, expected build and a new process start time over AppWire; a running hub that does not support in-place restart refuses with `ErrEndpointMigration` rather than being killed over SSH.

When the selected endpoint reports `stopped`, explicit connect or restart launches a detached `evener hub` process and waits until `evener hub endpoint --json` reports `running` with the expected build. `[[hosts]].addr` and the internal `HubListenAddr` option are listener overrides only for that fresh ad-hoc start; the per-host value wins. When the endpoint reports `starting`, reconnect waits and retries without spawning a duplicate process. Hosts supervised by systemd or launchd with custom unit environments should be started via their own service manager when stopped rather than relying on SSH unit-file scraping. Port zero may assign a new destination on each start. Failed starts and unfinished deployments retain selected intent for revalidation and retry in the manager's memory, not as durable operation storage. An unrelated listener neither authorizes nor blocks the selected lifecycle by port alone.

An explicit Connect (`evener/host/attach`) marks its dial context (`sshconn.WithAcceptNewHostKey`) so the initial `uname -s` preflight probe runs one native `ssh -G -v -E <log>` check and adds `-o StrictHostKeyChecking=accept-new` only when the effective value is `ask` and every loaded config file in OpenSSH's trace is readable and omits `StrictHostKeyChecking` (preserving explicit `ask`, `yes`, and `no` policies while allowing unrelated drop-ins such as `SendEnv`). OpenSSH then honors `ssh_config` and records a never-seen host's first key in the controller account's `known_hosts`, allowing a brand-new machine to be added without editing that file first. Every later command in the same attempt, Manager/thread-list discovery dials, startup and background reconnects, `AttachUnderGate`, and `Plan`'s preflight keep strict verification, and a changed key still fails closed as `ssh-host-key`.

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

`scripts/ops/deploy-hub.sh [--label LABEL] [--config PATH] [--timeout N]` builds
and replaces one existing launchd-managed worktree hub. Its former `--addr`
health override is rejected. The optional config must agree with the selected
service, including default-path selection under that service's environment.
Node/npm are existing build prerequisites; no jq or Python runtime is needed
by the deployment script.

Selection binds the launchd definition, effective user, PID/birth, argv, working
directory and config/state root before build, then revalidates before restart.
Only HOME, XDG_CONFIG_HOME, XDG_STATE_HOME and EVENER_HUB_LISTEN_ADDR are carried
into endpoint inspection. Caller overrides do not redirect it. The executable
validates listener syntax and supplies live readiness through
`hub endpoint --json`; the script neither parses a second URL grammar nor
probes a guessed/default/public URL. Success requires the selected successor's
new generation, boot, expected version/backend SHA and original root.
Readiness re-queries reports, so wildcard/IPv6 and fresh port-zero assignments
do not become persisted launch settings. Current TOML listener changes remain
intentional inputs, subject to unchanged config/root selection.

An unresponsive or damaged selected service can recover with independently
corroborated root and old-image capability. A replaced disk pathname alone
cannot supply that evidence. A stopped selected job can start with a stopped
report and capable installed image. Unknown ownership/capability refuses
without build/restart; unsupported images require manual migration. An
interrupted kickstart is successful only if successor verification succeeds.

The service definition and environment are never rewritten, and actual ephemeral ports never become listener configuration. Build failures retain
bounded stdout/stderr in a named owner-only temporary file, never in console
output; remove its private directory after inspection. Successful builds remove
it automatically. Treat the file as potentially secret-bearing. The script's
harness uses disposable command fixtures, not actual macOS or SSH deployment.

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

# Evener Hub

`evener hub` is Evener's orchestrator. It serves the web UI — Evener's
default interactive surface — where you start sessions, watch the agent work,
and steer it across many concurrent sessions. The hub launches and supervises
local `evener serve` daemons and indexes saved sessions for search.

**First time here?** [Getting started](getting-started.md)
walks from install to your first session. This document is the
production-style local runbook: config files, credentials, supervised
operation, and smoke checks. For non-local hosts, see
[`evener-hub-remote-operations.md`](evener-hub-remote-operations.md).

## Trust boundary

The hub requires a capability token on every route except the `/auth/<token>`
bootstrap, `/api/health`, `/api/device-pairing`, and the PWA icons. Device pairing
uses an invitation and requires approval before releasing credentials; it does
not require the hub token or cookie. See [device pairing](device-pairing.md).
At startup it loads
`<hub_state_root>/auth-token`; the default `hub_state_root` is
`${XDG_STATE_HOME:-$HOME/.local/state}/evener`, and `hub.toml` may override it.
It creates a fresh 256-bit token when the file is absent. A newly created token
file is written mode 0600; a non-empty existing file is accepted after
surrounding whitespace is trimmed, without format or mode enforcement. With startup
output directly on an interactive terminal, the hub prints an authorization URL:

```
[hub] Private sign-in link (treat as a password): http://127.0.0.1:9180/auth/<token>
```

Routine logs contain only a safe browser address. To request the credential-bearing
URL explicitly, use `evener hub login-url` with the running hub's config and environment.

A browser authorizes by visiting that URL once; the hub sets a long-lived
`SameSite=Lax` cookie and slides its expiry forward on each visit. Scripted
clients pass the token as `Authorization: Bearer`. Treat the token as a
credential: anyone holding it has full hub access.

Daemons spawned by the hub authenticate to it with a separate per-hub bearer
token recorded in their rendezvous file, and are forced to loopback. Direct
`evener serve` also defaults to loopback. When `EVENER_HUB_TOKEN` is unset it
mints a per-daemon token and records that in its rendezvous file; a
non-loopback `--addr` requires an explicit token and refuses to start without
one. The hub serves a strict content security policy. When you expose it
further, put it behind an SSH tunnel, VPN or private-network firewall, or an
authenticated reverse proxy — the token is a bearer capability, not a per-user
login system.

A daemon's shutdown takes its listener's exclusive dial lock before closing the
listener and holds it until the session's ownership proof is released, so no
dial can verify the old owner and reach a replacement listener. The hub holds
the same lock shared across an admitted daemon dial; a concurrent shutdown and
connection therefore either reaches the daemon that owns the listener or
receives a retryable session-unavailable result while shutdown holds the lock.

### Rotate a leaked token or revoke a lost device

Rotate the shared hub credential, not just the pairing invitation. Every browser,
phone, integration, and other client holding that credential loses access.
Canceling or expiring an invitation cannot revoke a credential already delivered.
Deleting a phone's local profile does not revoke its copy either.

The guard loads the token once at startup. Replacing `auth-token` while the hub
runs leaves both its old credential and existing authenticated sockets usable.
There is no `--rotate-auth-token` flag.

```mermaid
flowchart LR
  A[Identify service and state root] --> B[Stop hub and prevent restart]
  B --> C[Move old token to private quarantine]
  C --> D[Start hub with a new token]
  D --> E[Verify old access fails]
  E --> F[Reauthorize trusted clients]
```

Run this on the owning host as the service user. You need control of its
supervisor, the effective `hub.toml` and environment, a private connection to
the host, and a way to reauthorize trusted clients. If the host
itself is compromised, isolate and recover it before issuing a replacement.

1. **Identify the service.** Match the running hub's PID, executable, listener,
   config path, and supervisor entry. Set `hub_state_root` to the effective
   `hub_state_root` in that config; only when absent use
   `${XDG_STATE_HOME:-$HOME/.local/state}/evener` from the **service's** environment.
   Record its startup command without copying credentials. Do not use a guessed
   default root or a broad process-name kill.
2. **Stop the hub and prevent restart.** For a systemd user service, stop the
   identified unit with `systemctl --user stop "$unit"` and disable any timer,
   socket, or external monitor that can start it. An explicit stop suppresses
   the unit's own `Restart=` policy. For a launchd user job, use
   `launchctl bootout "gui/$(id -u)/$label"`, not `kickstart -k`; keep the known
   plist or registration command for restoration. Stop a foreground hub in its
   owning terminal. Confirm that the exact PID has exited and its listener is
   closed. Stop here if it returns automatically. Session daemons and their jobs
   may continue while the hub is down; rotating this token does not stop them.
3. **Remove the old credential from the active path.** Check that `auth-token`
   is the expected regular file owned by the service user. Keep its bytes only
   in a private quarantine for the rejection check. In Bash, with tracing off:

   ```bash
   set +x
   umask 077
   revoked_dir=$(mktemp -d "${TMPDIR:-/tmp}/evener-revoked-token.XXXXXX") &&
     mv "${hub_state_root:?Set the effective hub state root}/auth-token" "$revoked_dir/auth-token"
   ```

   Stop if either command fails. Do not delete the state directory, lock,
   transcripts, or daemon rendezvous files. Protect old backups and startup
   logs too: they retain the old credential.
4. **Start the same hub.** Use `systemctl --user start "$unit"`,
   `launchctl bootstrap "gui/$(id -u)" "$plist"` for a plist-backed job, or the
   recorded registration/foreground command. Restore only the restart sources
   you deliberately disabled. The absent token file makes startup generate a
   new 256-bit credential at `<hub_state_root>/auth-token`. Check that it is
   owned by the service user and mode `0600`. Request the new authorization URL
   privately with `evener hub login-url` using that service's config and environment.
   Supervisor output does not contain the private sign-in link.
5. **Verify revocation before distributing the replacement.** Existing clients
   must disconnect. In a browser still holding only the old cookie, open the
   plain `/api/debug/subscriptions` URL and require HTTP 401. Do not visit the
   new authorization URL first. Check old and new bearer access with this
   Python 3 probe; its arguments are paths, never credentials. Set `hub_origin`
   to the direct, trusted hub origin, with no path or embedded credential:

   ```bash
   python3 - "$hub_origin" "$revoked_dir/auth-token" "$hub_state_root/auth-token" <<'PY'
   import pathlib, sys, urllib.error, urllib.request

   class NoRedirect(urllib.request.HTTPRedirectHandler):
       def redirect_request(self, req, fp, code, msg, headers, newurl):
           return None

   opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
   for label, path, expected in [('old', sys.argv[2], 401), ('replacement', sys.argv[3], 200)]:
       token = pathlib.Path(path).read_text().strip()
       request = urllib.request.Request(sys.argv[1].rstrip('/') + '/api/debug/subscriptions',
                                        headers={'Authorization': 'Bearer ' + token})
       try:
           with opener.open(request, timeout=10) as response:
               status = response.status
       except urllib.error.HTTPError as error:
           status = error.code
       except Exception:
           raise SystemExit('Probe failed, inspect the connection privately') from None
       print(label, status)
       if status != expected:
           raise SystemExit('Stop, credential verification failed')
   PY
   ```

   Expect `old 401` and `replacement 200`. `/api/health` is unauthenticated and
   proves neither. If old access works, stop the hub again and check the process,
   effective root, and proxy destination; do not declare the incident resolved.
6. **Reauthorize trusted clients only.** Authorize browsers through the private
   new URL, pair phones again, and replace integration secrets through their
   secret store. Confirm a trusted client can initialize AppWire and list
   sessions, or open its saved history in the UI. Review uncertain in-flight
   actions before retrying them. Remove only the quarantined credential after
   these checks, according to your secret-retention policy; never restore it to
   the active path.

## Prepare the host

Install Evener using [Getting started](getting-started.md), then run the hub as the user who owns the repositories and configuration. This guide assumes that installation is complete. For routine browser work, use [Daily work](daily-work.md); for headless invocations, use the [CLI](cli.md).

Before starting a service, choose its config and state roots and arrange a provider connection on that host. Do not put secrets in a service command line. A service supervisor does not automatically inherit later changes to your interactive shell.

## Runtime directories

Evener creates runtime and config directories on first use, not at
install time. Paths below use the XDG defaults; when those variables are
unset, the corresponding defaults are under `$HOME/.local/state` and
`$HOME/.config`.

- `${XDG_STATE_HOME:-$HOME/.local/state}/evener/run` holds each live daemon's
  rendezvous file — a small JSON document, named by PID, that tells the hub
  how to reach and authenticate to that daemon — plus per-daemon logs.
- `${XDG_STATE_HOME:-$HOME/.local/state}/evener/projects/*` is durable per-project
  Evener state and saved transcripts.
- `${XDG_STATE_HOME:-$HOME/.local/state}/evener/index.db` holds durable
  past-session state: user archive/favorite/pin/seen decisions and hub
  identity. Its rebuildable session-search mirror is the sibling
  `index.db.session-search.db`. Neither is the message-search `search.db`
  under `hub_state_root`.
- `${XDG_STATE_HOME:-$HOME/.local/state}/evener/auth-token` is the hub's
  capability token (see Trust Boundary).
- `<hub_state_root>/schedules/` stores hub-owned scheduled job definitions
  (`<id>.toml`) and run state. See [Scheduled jobs](schedules.md).
- `${XDG_STATE_HOME:-$HOME/.local/state}/evener/acp-harnesses.toml` and
  `${XDG_STATE_HOME:-$HOME/.local/state}/evener/harness-diagnostics/` hold the
  host's external ACP harness profile configuration and per-profile launch
  failure diagnostics (under the service user's XDG-derived state root, not
  `hub_state_root`). See [External harnesses](external-harnesses.md).
- `<hub_state_root>/attached-hosts/state.json` records remote hosts that reached
  attached state so the hub can reconnect them automatically at startup. See
  [Remote hub operations](evener-hub-remote-operations.md).
- `${XDG_CONFIG_HOME:-$HOME/.config}/evener/skills` and
  `${XDG_CONFIG_HOME:-$HOME/.config}/evener/plugins` are user extension roots
  created by Evener startup.
- `${XDG_CONFIG_HOME:-$HOME/.config}/evener/AGENTS.md` is your personal
  standing instructions file. Newly launched sessions load it at session start
  into their launch system prompt ahead of the repo's own instruction docs —
  AGENTS.md plus whichever sibling the model's surface reads (CLAUDE.md,
  GEMINI.md) — while resumed sessions preserve their recorded launch prompt
  verbatim, and Settings → AGENTS.md in the web UI edits it in place.
  Hub-spawned sessions receive the hub's own path (`--agents-doc`) the way they
  receive the plugin root, so a per-launch `XDG_CONFIG_HOME` override cannot
  make Settings and sessions disagree about the file.

Extension discovery and enablement have separate rules. Use [Extensions](extensions.md) to choose a source; `skills_dirs` and `plugin_dirs` add explicit launch sources, while installed plugins have their own enabled-by-default state.

`hub_state_root` requires local storage, enforced by best-effort OS filesystem
classification. Unknown Linux filesystem types are admitted, not certified.
Changing this root does not relocate the independently resolved `run_dir`,
`state_glob`, `past_index_db` or credentials/config stores. Preserve durable
state and the token before changing it. See [local hub state and manual
relocation](internals/evener-hub-state.md) for refusal/recovery, the selective offline
copy procedure, coordinated upgrades and detection/proof limits.

## Hub config

`${XDG_CONFIG_HOME:-$HOME/.config}/evener/hub.toml` is optional. If it is absent,
the hub uses defaults: `hub_state_root =
${XDG_STATE_HOME:-$HOME/.local/state}/evener`, `run_dir` = the rendezvous
directory described above, `state_glob` =
`${XDG_STATE_HOME:-$HOME/.local/state}/evener/projects/*`, and `past_index_db` =
`${XDG_STATE_HOME:-$HOME/.local/state}/evener/index.db`. Missing config does not
create a default launch stanza; launch defaults still come from the layered
launch files described below.

The hub matches a relative `state_glob` from its working directory. Preview reads,
forks and deletion use the matched project directory, even when the working
directory name contains glob characters such as brackets.

Create `hub.toml` when you need to override those paths or the listen
address. If it already exists, preserve a private copy and edit only the intended fields rather than running this file-creation recipe over it. The shell expands `hub_config` and `hub_state_root` in the heredoc
before writing the file; TOML itself does not expand shell variables.
See [hub endpoints](internals/evener-hub-endpoints.md) for listener precedence, port-zero
binding, public origins, and migration from retired settings.

```bash
hub_config="${XDG_CONFIG_HOME:-$HOME/.config}/evener/hub.toml"
hub_state_root="${XDG_STATE_HOME:-$HOME/.local/state}/evener"
mkdir -p "$(dirname "$hub_config")"
cat > "$hub_config" <<EOF
addr = "127.0.0.1:9180"
# Optional reverse-proxy origin for pairing: public_url = "https://evener.example.com"
# Optional advisory project roots on this machine: roots = ["/srv/projects"]
hub_state_root = "$hub_state_root"
run_dir = "$hub_state_root/run"
state_glob = "$hub_state_root/projects/*"
past_index_db = "$hub_state_root/index.db"
spawn_timeout = "30s"
past_index_rebuild_interval = "60s"
past_results_per_page = 50
api_log = false
EOF

chmod 600 "$hub_config"
```

This recipe explicitly sets `run_dir` to `$hub_state_root/run`.
Omit `run_dir` to use the hub's runtime-directory default.

`api_log` controls the hub's default for durable API-request logging on the
`evener serve` daemons it spawns: `true` passes `--api-log on`, recording every
provider request and response body to the session's
`<state-dir>/sessions/<SID>.api.jsonl` for post-mortem inspection. It defaults to
`false` because those records grow with every model call. The hub's value is
always passed explicitly (`--api-log on` or `--api-log off`) rather than left to
the spawned binary's own default, so the opt-out cannot be defeated by an older
`evener` on `PATH` that still records by default. The hub also refuses to launch
a binary whose `launch-check` does not advertise the `api-log` flag (see
`launch_flags` in the launch contract), reporting an upgrade error up front
instead of letting the launch die on the unknown flag. It is a floor, not a
force: launch config layers that set `api_log` explicitly (either direction)
win over the hub-wide value. The `evener/launch/resolve` preview reports the
same floor (provenance `hub`), so what the Launch settings show matches what a
spawned session actually runs with.

### Daemon idle retirement

The hub retires an idle session daemon after one hour by default, so a session
you stopped using does not keep a process, a listener, and its runtime tree
alive. Retirement is not a delete: the saved session stays resumable, and the
next message to it starts a replacement that restores the same identity. Your
transcript, jobs, and memory are unaffected.

```toml
# hub.toml
# One hour is the default; omit the field to keep it.
daemon_idle_timeout = "1h"
# To disable automatic retirement instead, set this one field to "0s".
```

Only *proven* inactivity counts: an active turn, accepted input, a running shell
job, an outstanding delegate, a pending question, or an active goal resets the
full interval. A directly launched `evener serve` is resident by default and
takes the same value through `--daemon-idle-timeout`. A `hub.toml` change applies
to daemons spawned or resumed afterward, never to one already running. Archiving
a session shortens its running compatible daemon's idle timeout to 1 minute
(even when `daemon_idle_timeout = "0s"`), and unarchiving restores the hub's
configured timeout. An omitted field and an explicit `0s` are different: only
`0s` disables retirement.

If a session appears to stop on its own after an idle period, this is the
expected behavior rather than a failure; sending a message resumes it. See
[daemon idle retirement](internals/daemon-idle-retirement.md) for the inactivity rules and
for how a retired, unavailable, and incompatible daemon differ.

### Other operator knobs

These `hub.toml` fields are set less often. Defaults are the values used when the
field is absent.

| Field | Default | Effect |
| --- | --- | --- |
| `daemon_idle_timeout` | `"1h"` | Idle retirement interval; `"0s"` disables it. See above. |
| `daemon_nice` | `0` | Unix scheduling niceness from `0` to `19` for every session daemon the hub spawns or resumes, inherited by the shells and builds those daemons start. Unix only; a value the hub cannot apply logs a warning and the daemon starts at the hub's priority. |
| `resume_killed_sessions_on_boot` | `false` | Opt-in: a boot resumes the sessions whose daemons died with the previous hub instance (a `KillMode=control-group` restart, a machine freeze), returning them through the ordinary resume path. The live-set that decides which sessions is recorded only while the knob is on, and a knob-off boot discards it. See [Restarting the hub](#restarting-the-hub). |
| `plugin_auto_upgrade` | `true` | Master switch for the background plugin upgrade daemon. A plugin still opts in individually. |
| `plugin_auto_upgrade_interval` | `"12h"` | How often marketplaces refresh and opted-in plugins are re-checked. |
| `host_probe_timeout` | `"10s"` | Deadline for one remote-host health probe; also bounds how long a hung remote holds a deploy gate. |
| `host_min_free_space_bytes` | 512 MiB | Free space each state root needs before the hub reports itself healthy. |
| `host_tombstone_retention` | `"168h"` | How long a removed host's tombstone is retained before pruning. |
| `navigation_cache_bytes` | 64 MiB | Byte budget for the navigation delta history kept for clients holding an older base; a representation the budget cannot hold is not retained, so the client's next read returns a full snapshot. |
| `roots` | unset | Advisory project root directories on the hub's own machine (same shape as `[[hosts]].roots`), reported in `ServerInfo` alongside remote host roots. |
| `public_url` | unset | HTTP(S) origin advertised for pairing and browser login; otherwise use the observed browser origin for pairing and the bound listener for startup login. |
| `hub_name` | the computer's hostname without a trailing `.local` | Name the hub sends to clients; the iPhone app shows it in place of the hub's address unless the person has named the hub there. Control characters are dropped and the name is cut to 64 characters. |

Write every duration as a TOML string, such as `"30s"` or `"1h"`. A bare integer
is read by TOML as a nanosecond count, so `spawn_timeout = 30` arms 30ns rather
than 30 seconds. Some duration fields refuse that form outright
(`daemon_idle_timeout`, `host_probe_timeout`, and `host_tombstone_retention`).
Negative handling then differs by field: a negative `daemon_idle_timeout` is rejected, some fields fall back to their default, and
others keep the negative value. The loader does not validate every duration
field the same way, so assume a typo can take effect and check the resolved
value rather than trusting a silent load.

Every other host-record bound (tombstone and receipt counts, sizes and ages,
operation-store limits, teardown-repair timing) is a built-in default and is not
configurable. A `hub.toml` that still sets a retired key (one of the `host_*`
retention or pruning keys, or `status_poll_interval`) starts normally, ignores
the value, and logs a warning naming the key on every boot while it is present.
By contrast, `codex_sources` and `codex_launches` are explicitly refused in
`hub.toml` and prevent startup until removed.

## Launch configuration

[Configuration](configuration.md) owns launch-file locations, trust, precedence, merging, and reload. Use Settings → Agent setup → Session defaults for user defaults, project settings for local overrides and repository review, and New session for one launch. Select the host before editing host-scoped settings.

The launch resolver reads user defaults, trusted cwd-local shared settings, private project settings, and per-launch overrides. It reports diagnostics and provenance. API logging inherits the hub default only when no launch layer supplies a value. Neither a browser reload nor a saved setting changes an already-running daemon's configuration.

### Session plugin selection

Plugin selection is a new-session control. The default state leaves the
selection omitted, so the session uses every otherwise-loadable plugin from the
resolved explicit directories and installed plugins marked enabled by default.
Every installed plugin appears in the list, including ones whose default is off.
Choosing an individual plugin, **All**, or **None** changes the launch to an
explicit allow-list of manifest names, and an off-by-default plugin named there
loads for that session; **None** sends an explicit empty list and loads no
plugins. This control does not change persistent plugin state — the plugin
detail's **Enabled by default** switch does.

In the desktop new-session pane, the summary appears between the working
directory/model/effort controls and Advanced options:

```text
Plugins for this session
5 of 6 will load · session only                                      v
```

Expanding it shows a filter, **All** and **None** actions, one accessible switch
per candidate, source metadata (marketplace or directory), component counts,
and any preview diagnostics. Diagnostics identify invalid or duplicate
candidates without hiding the remaining valid rows. A stale or unavailable
explicit selection is a blocking error that must be corrected before Start.

On mobile, the **Plugins — N of M** row below the existing launch settings opens
a sheet with the same filter, actions, metadata, and diagnostics. The sheet
stays open while switches are changed; **Done** applies the selection and
**Cancel** restores the selection from before the sheet opened.

The launcher previews the effective candidates for the current working directory
and launch overrides. While inspection is pending it shows `Inspecting
plugins…`; a failed inspection shows `Couldn't inspect plugins` with retry and
never invents a zero count. Preview diagnostics are nonblocking candidate
warnings, while missing names in an explicit allow-list remain blocking and
are revalidated at Start.

The selection applies only to the session being created. After a successful
Start, the new-session form resets to the current defaults; a failed Start keeps
the explicit selection for correction. The created session stores its resolved
plugin directories, so resumes, forks, asides, direct children/subagents, and
durable delegates inherit the same plugin set. `--resume` and `--resume-last`
restore that frozen set rather than accepting a replacement; `--resume-with`
creates a new session and may choose a new set. Global enable/disable changes do
not mutate an existing session.

## Provider credentials

Follow [Connecting a provider](connecting-a-provider.md) for first access. The hub stores literal keys by instance in `credentials.toml`; OAuth records belong to the state root. `openai` and `openai-codex` are distinct connections, not two interchangeable keys for one endpoint.

[Credentials and provider launch behavior](internals/llm-provider-config-and-launch.md) owns storage and subprocess details. [Provider reference](llm-providers.md#credential-resolution-order) owns the exact credential order. Keep both configuration and credential files private, including custom headers and command expressions.

Enable [push-to-talk dictation](product/dictation.md) in **Settings → Hub**
by choosing a provider instance and transcription model. The Hub uses that
instance's existing credential for authenticated clients. The saved choice
is independent of your default chat model.

## Start the hub

Foreground run with logs:

```bash
set -o pipefail
umask 077
hub_config="${XDG_CONFIG_HOME:-$HOME/.config}/evener/hub.toml"
hub_state_root="${XDG_STATE_HOME:-$HOME/.local/state}/evener"
# If hub.toml sets hub_state_root, set hub_state_root above to that same value.
log_file="$hub_state_root/log/hub.log"
mkdir -p "$(dirname "$log_file")"
chmod 700 "$(dirname "$log_file")"
touch "$log_file"
chmod 600 "$log_file"
evener hub --config "$hub_config" 2>&1 | tee -a "$log_file"
```

The hub listens on `127.0.0.1:9180` unless a top-level `addr` in `hub.toml`,
`EVENER_HUB_LISTEN_ADDR`, or `evener hub --addr` overrides it, in that order.
The hub reports a safe browser address on every start. A private sign-in link
is printed only when startup output goes directly to an interactive terminal,
not through `tee` or into supervisor logs. To retrieve it explicitly, set
`hub_config` to the same path in another terminal, then run
`evener hub login-url --config "$hub_config"`. That URL contains the bearer
credential: treat it as a password and do not paste it into logs, tickets, or chat. Keep logs private too;
diagnostics can contain other sensitive data.

If you manage credentials via environment variables rather than
`${XDG_CONFIG_HOME:-$HOME/.config}/evener/credentials.toml`, source your env file
before starting:

```bash
set -a; source "${XDG_CONFIG_HOME:-$HOME/.config}/evener/hub.env"; set +a
```

This Bash recipe uses `pipefail` so a hub failure is not hidden by `tee`.
Production deployments should preferably execute `evener hub --config
"$hub_config"` directly under a supervisor and let it capture stdout/stderr.
The hub logs config errors, past-index rebuild errors, roster watch errors,
child-process launch diagnostics, and the safe browser address there, not the
private sign-in link.

On macOS, [`scripts/ops/deploy-hub.sh`](../scripts/ops/deploy-hub.sh) builds
while the old hub remains running, kickstarts its launchd job to replace it,
then verifies health; see
`scripts/ops/deploy-hub.sh --help`.

The hub acquires a `flock` on `hub.lock` in its state root, so one hub process runs
per `hub_state_root` — one per user under the default layout.

To inspect that selected instance without starting one, run
`evener hub endpoint --json --config "$hub_config"` in the same environment.
Its running report includes the actual bound address and local origin, including
the chosen port for `addr = "0.0.0.0:0"`. A restart can choose another port:
rediscover rather than cache the old address. `evener hub attach --stdio` uses
this discovery for authenticated AppWire; `--hub-url` selects a client origin,
not a listener or permission to start a hub. See [hub endpoints](internals/evener-hub-endpoints.md).

### Restarting the hub

Prefer `evener hub restart` to stopping and starting the hub. The hub verifies
the binary at its launch path and execs it in place: the PID and process
lifetime stay put, `--wait-lock` is dropped, and session daemons keep running.
The exec releases `hub.lock` and the listener; the replacement re-acquires the
lock. Rediscover the bound address before reconnecting.

The replacement binds its listener before it writes the session-search mirror.
Startup scans the session tree, reclaims a legacy mirror when one is present,
installs the resident rows, and binds; the first background sweep then
publishes the mirror, which on a large index takes minutes. Until that publish
lands, session search answers from the resident rows, and a rename, a fork, or
any other request-side scan installs its rows and answers the same way: the
publish already owed mirrors them, so no request waits for it. A graceful stop
during the write cancels it instead of waiting for the whole rewrite. `evener
hub endpoint --json` reports the new boot once the replacement is healthy. The
listener binds before the mirror rewrite, so how large the search mirror is
never delays a restart's serving window.

Under systemd, set `KillMode=process` in the unit's `[Service]` section:

```ini
[Service]
ExecStart=/usr/local/bin/evener hub --config /etc/evener/hub.toml
KillMode=process
```

Run the restart as the service user with the unit's config path and
state-root environment, including `XDG_STATE_HOME` when `hub_state_root` is
implicit: `evener hub restart --config /etc/evener/hub.toml`. Use the same
config path and environment to rediscover. A private-network-only bind has no
published loopback origin; use **Restart hub** in **Settings → System → Hub**
(**Settings → Hub**), under **Updates**.

systemd's default `KillMode=control-group` signals every process in the unit's
cgroup. Hub-spawned session daemons start in their own session
(`daemonSysProcAttr` in `cmd/evener-hub/spawn_detach_unix.go` sets `Setsid`),
which detaches them from the hub's terminal but not its cgroup, so
`systemctl restart` would kill active daemons mid-turn. `KillMode=process`
signals only the hub, so the daemons keep running.

A hub that starts under a systemd service whose KillMode would kill those
daemons anyway says so in its startup log, once per unit and mode; a later
boot that finds the mode safe clears the note, so a regression warns again.

Sessions stopped by such a restart do not have to stay stopped. With
`resume_killed_sessions_on_boot = true`, the hub records a durable live-set of
the sessions it believes live, and each boot resumes exactly the rows whose
daemon it finds gone: a leftover rendezvous file whose process the shared
verifier says is not the daemon (a hard kill, a machine freeze, a power loss,
even one older than the roster's crash retention), or no leftover at all with
no live row for the session (the supervised restart itself, where every
daemon gets SIGTERM, tears down cleanly and removes its own file). A daemon
that survived the restart is left running. A session that comes back does so
through the ordinary resume path, and what happens to an interrupted turn
follows how the daemon died: a turn still running when a hard kill took the
daemon is reclaimed by the replacement daemon and continues on its own,
while a turn interrupted by the serving daemon's supervisor SIGTERM is
likewise preserved for the replacement daemon to reclaim and continue; an
explicit Stop still settles the turn as cleanly interrupted. The knob is off by default, because an
unattended resume can repeat a side-effectful tool call whose external effect
already happened ([handle completion, cancellation and
retries](automation.md#handle-completion-cancellation-and-retries)). The
live-set is recorded only while the knob is on, and a boot with the knob off
discards it, so sessions that stopped before the knob was enabled are never
resumed. The set freezes when the hub begins shutting down, so a daemon whose
departure is observed in that window — it died with the hub, not before it —
stays recorded for the next boot to adjudicate. Sessions that stopped while a
hub was watching are not recorded, and
force-stopped sessions are never resurrected: the resume goes through the same
automatic path a user action's retry uses, so every fence that governs an
ordinary resume governs these too.

A supervisor that cannot scope its stop signal to one process should send
`kill -TERM <hub-pid>` to the hub PID, wait for the process to exit, then start
the replacement. If the replacement can start before the old hub releases
`hub.lock`, pass `--wait-lock <duration>` (for example, `--wait-lock 30s`) so
startup waits for the lock instead of failing immediately.

### Updating the hub from Settings

**Settings → System → Hub** (or **Settings → Hub**) groups **Updates** and
**Resident daemons** as sub-sections. The **Updates** card shows the running
build, the selected channel's latest build, and any differing binary already
staged on disk:

- **Update and restart** downloads and installs the selected channel's archive
  with the same code as `evener upgrade`, then automatically runs
  `evener/hub/restart` so the new binary takes over in one click. Every managed
  installer — the hub's own update action, `evener upgrade`, and another hub
  installing into the same prefix — shares one install transaction
  ([`acquireInstallLock`](../internal/selfupdate/install_lock_unix.go),
  [`installExtractedBinaries`](../internal/selfupdate/update.go)): an
  exclusive `flock` on `.install.lock` in the managed bin directory
  serializes concurrent installs, each binary is staged under a temporary
  name, and a commit failure rolls back to the captured pre-install binaries
  and entrypoint links. When in-place restart is supported, **Install without
  restarting** is offered alongside **Update and restart** to stage the binary
  on disk without restarting immediately; when a hub reports in-place restart
  unsupported, the primary button degrades to **Install update** without
  restarting.
- **Restart hub** (or **Restart to apply** when a different binary is already
  staged on disk) execs the binary at the hub's launch path in place: same PID,
  arguments, working directory, environment, and stdio. Before answering, the
  hub probes that binary with `--version` and refuses a missing, unreadable, or
  non-Evener target; the running hub stays up on a refusal. On Unix the
  `hub.lock` flock and listener are released by the exec and re-acquired by
  the new process. A root-owned installation without a writable lock file is
  restarted with the final digest check alone.
- **Review `<offer>` instead** appears as a collapsed disclosure when a staged
  update is waiting for restart, letting you inspect or install the channel
  offer instead of restarting into the staged binary.
- **Build details** is a collapsed disclosure carrying the Running, On disk, and
  Release/Snapshot build ledger, GitHub commit and release links, date stamps,
  and a compare link.
- A restart is confirmed by process incarnation (`/api/health` `started_at`),
  not by version. A rebuild at the same commit still reloads the page.
- Transient check, install, and restart errors surface as system toasts so the
  action buttons stay anchored in place.
- `evener hub restart` runs the same restart from a terminal and waits for the
  new process to answer. A lost response is ambiguous: the command succeeds
  only when the new incarnation appears, and fails on a refusal or timeout.
- `evener/update/apply` remains for older installed clients and hubs whose
  check response omits `restartSupported`.
- A channel-lookup failure is reported in `checkError` while the local build,
  incarnation, and restart facts stay populated. Clients older than that field
  read the answer as "up to date" during the failure; the hub does not
  negotiate a separate error shape for them.

The install targets the prefix the running hub was launched from (derived
from its own binary path, e.g. `/usr/local` for a system install), not
always `~/.local`. The whole operation runs under a 4-minute overall
deadline (both downloads, verification, install) so a stalled server fails
the install instead of blocking later updates. Before
extraction, the archive's SHA-256 is checked against the release's
`checksums.txt` entry (same fail-closed guarantee as `install.sh`); a
mismatch or missing entry refuses the install. Note the limit: the
checksums travel over the same GitHub TLS transport as the archive,
unsigned, so this stops corruption and asset-swaps but not a compromise
that rewrites both files the way a signature would.

The channel selector has no stored setting. It defaults to the channel the
running binary was built for (Release for a local build), and after an update
the installed binary's channel becomes the new default.

A locally built hub (a worktree `make build-hub`, channel `dev`) offers the
same channel check and Install action as a published build. Install writes the
selected channel's published build into the managed installation the hub was
launched from; the running process keeps its current binary until Restart. A
launch path outside a managed installation reports that the install target
does not match the launch path, so a worktree binary started in place is not
replaced. A local build at the channel's current commit still offers Install,
because the local binary is not the channel's published build, unless a
rebuilt binary is already waiting for a restart.

Install is offered only on platforms with a published archive (linux/amd64 and
darwin/arm64), so a hub on another platform reports no installable update
instead of failing after the download starts.

Running session daemons keep the binary they were spawned from (see the
[upgrade procedure](#upgrading-and-migrating-safely) below). Shut down the
daemon and resume the saved session to move it to the new build.

### Deploying to remote hosts

Connect first verifies the running remote hub's AppWire handshake. A compatible
hub stays on its existing build and process, even when the controller has a
different version, is a development or dirty build, or cannot supply an artifact
for the host's platform. Optional capabilities control the features available on
that connection; their absence does not trigger deployment.

```mermaid
flowchart TD
    A[Connect] --> B{Running hub handshake}
    B -->|Compatible| C[Use existing channel and build]
    B -->|Proven older| D[Install suitable build and verify replacement]
    B -->|Proven newer| N[Refuse and update the controller]
    B -->|Authentication, transport or malformed response| E[Report connection failure]
    B -->|No hub listening| F{Installed launch contract usable}
    F -->|Yes| G[Start installed build and verify connection]
    F -->|Verified missing or older| D
    F -->|Verified newer| N
    F -->|Malformed or unknown| E
```

Connect can still install software on a fresh or older host. A host whose
protocol is newer than the controller's is refused rather than downgraded: the
controller must be updated. A stopped compatible installation is started without
replacement on an explicit Connect or on hub startup reconnect for a previously
connected host; mid-run background reconnect does not start a stopped hub. An
unclassified handshake failure is a connection error, not
permission to overwrite the installation. The same rule applies to malformed or
incomplete cold-start launch metadata. Use `--no-deploy` to prohibit both pushes
and installer fallback. Explicit Deploy retains its plan, confirmation and
requested-build checks.

The source rules below apply **when installation is required**, not on every
Connect:

| Hub invocation or condition | Binary source | Overwrite or refusal behavior |
|---|---|---|
| `evener hub` with no deploy flags, same platform | File at the controller's own executable path | Pushes that file when deployment is needed. A dirty controller may use this source. |
| `evener hub` with no deploy flags, different OS or architecture | Published artifact through `install.sh` | A clean release needs a stamped release tag; a clean snapshot uses the snapshot artifact. Dev, dirty, or tag-less release builds refuse this cross-platform deployment. |
| `evener hub --deploy-binary <path>` | Named pre-built Evener executable | Needs no Go toolchain or source. Refuses a non-Evener binary or wrong OS/architecture before pushing. A dirty controller refuses this source. After installation, a build mismatch refuses attachment. |
| `evener hub --build-source <path>` | Cross-compiled checkout on the controller | Needs Go, the Evener module root, and a built web UI. A stamped controller requires the same commit, a clean checkout, and no ignored untracked Go files. A dirty controller refuses this source. An unstamped dev controller skips revision checks. |
| `evener hub --no-deploy` | None | Writes no build, including through the installer. Keeps an existing compatible host build; refuses a host that needs installation or a protocol/launch-contract upgrade. |
| No flags, but the controller cannot adopt its executable as an Evener binary | Published artifact if available | Uses the release/snapshot installer when installation is required; refuses if no suitable artifact is available. |

`--no-deploy` wins over both source flags; `--deploy-binary` wins over
`--build-source`. Named paths are still validated at startup even when another
flag takes precedence. The startup log records the effective source and any
ignored flags. Read attach failures and the connected host's build in host
details in the web or native client. The live handshake's optional
`serverInfo.buildVersion` reports that remote process's build; absent metadata
stays unknown. `serverInfo.version` is the protocol package version and is not a
substitute for the remote build. Launch-check describes the installed executable,
which can differ from the process still running.
An executable launch-check failure that can be distinguished from a transport
failure does not block a usable live connection or already-authorized deployment
repair. Startup and post-install verification still require a valid launch
contract; SSH and environment failures remain connection errors.

**Installation target.** Deployment uses the host entry's `evener_path`, then
the running host hub's executable, then `command -v evener`, then
`~/.local/bin/evener` if no installation exists. The push path resolves symlinks,
stages a temporary file, verifies its length, and renames it atomically over the
target. A failed transfer does not leave a partial executable. The installer
preserves the existing installation location and layout. A deploy target
must have basename `evener` (`checkRunTarget`), not another program name:
Connect and standalone Restart still work against a valid custom-named
executable when configured explicitly, while remote deploys and one-click
`adopt-running-path` healing require an `evener`-named target.
While an effect is pending, default-path discovery cannot replace its selected
target, even when a concurrent plan refresh began discovery before the deployment
recorded that target. If that executable disappears or loses its execute bit, an
authorized deployment repairs the selected installation rather than switching to
another one.

**Build verification.** A source build carries the controller's build identity;
a named artifact carries its own. After deployment, the controller re-reads the
host's launch contract and refuses attachment if the build differs. A successful
installation is not proof of successful attachment. In particular, installer
verification happens **after the binary is written**: a moved snapshot channel
can replace the host binary and then fail the version check. Prefer a push source
when the published snapshot has moved beyond the controller's commit.

**Interrupted deployment.** A compatible connection cannot settle an unfinished
build replacement or restart. Recovery retains the requested build identity and
the predecessor process identity before the first remote write, including writes
whose acknowledgement is lost. Reconnect verifies the installed build and finishes
the recorded replacement even if the original attempt failed before choosing a
restart command. A confirmed deploy-only operation remains deploy-only on retry.
Explicit Restart authorizes starting or replacing that installation even when
its acknowledged write already matches the requested build and needs no rewrite.
An unacknowledged write is retried before recovery can settle, since equal build
labels such as `dev` do not prove the requested executable was installed.
Even an acknowledged deploy-only write remains pending until its build and startup
contract are verified, preserving its repair authority for a later Restart.
Before stopping the live hub, Restart re-reads the selected executable's startup
contract and uses those fresh facts to reconcile any pending deployment. An
already-authorized deployment can repair an invalid contract or a changed build;
its requested build must be verified before restart. If the SSH channel has
dropped, Restart performs this recovery under its persisted operation gate before
requiring attachment. It then reattaches and independently verifies the requested
build and replacement process without issuing a second restart. Recovery rechecks
the operation-bound host entry before each remote mutation. Pending effects retain
that check across installation, command recording, worker completion and channel
loss; a reconnect attempt cannot replace it with a new settings snapshot. An entry
edit during installation refuses replacement while retaining the verified
installation. Restoring the entry permits a later retry. A fresh explicit Restart
can instead accept the changed entry after admission and validation, retaining the
original requested build, target and process proof. Replaying the same operation
ID does not renew this authorization. A new confirmed Deploy supersedes old intent
only when its first authorized write begins; source refusal leaves it untouched.
An already-completed effect can settle through independent read-only verification
despite later entry drift. None of these paths transfers pending work to a different
host registration or silently reloads its target. These reads do not atomically
exclude external edits after the check. Ordinary Restart
without pending deployment authority still attaches first. Without that repair, an
incompatible protocol, missing required flag or unreadable contract refuses the
restart and preserves the live connection. Fix the executable, then retry Restart.
Connect and reconnect also validate the executable before retrying
a pending restart, whether the predecessor is still running or has stopped.
Refusal retains the pending intent so recovery can finish after the repair.
A pending standalone start or Restart retains its original build and predecessor;
enabling automatic deployment does not authorize replacing that intent with a
controller-build installation. A known different executable build refuses another
start or restart until the requested executable is restored. An already-completed
expected process can still settle without another command despite later disk drift,
including an incompatible protocol or missing launch flag. Recovery verifies the
recorded build and process before requiring the executable to support another
launch. An unverified effect remains pending, and another launch still requires a
valid startup contract.
A verified restart retires the predecessor's bridge before reattaching and
checking the replacement, even if the old SSH connection has not reported EOF.
If the first health probe missed the predecessor, a later probe can identify it
before the first restart command runs; an issued command retains its original
predecessor identity across retries.
If a supervisorless predecessor exits before a restart command is recorded,
recovery proves the port is free and starts the saved target with the deployment's
build expectations. An occupied or unprobeable port leaves the recovery pending.
The same startup proof applies when a dormant systemd, systemd user, or launchd
unit starts on a proven-free port; a live supervisor remains a replacement.
When the predecessor is unknown, the public operation independently verifies the
actual startup process after reattachment. A known predecessor still requires a
different process start time. Retrying a recorded startup completes that effect
without requesting another replacement.
Source refusals before a write leave no recovery intent. Recovery does not
reinterpret the operation from a newly observed executable or hide its failure.

**Stable installation paths.** Keep executable symlinks and their parent
directories unchanged while a deployment is in flight. A push resolves the
configured `evener_path` through its symlinks to the real file and stages the
replacement over that resolved file, never over the link itself; `deployPush`
re-resolves the target after staging and refuses to write when the resolution
changed mid-attempt. A retried write of a retained deployment resolves only its
recorded install target and revalidates the launch path against it, so a symlink
redirected between attempts refuses rather than following the link to a new
destination, and the untouched attempt's evidence stays separate. A new
explicit Deploy re-resolves and re-verifies the target as a fresh attempt, so
redirecting a link and deploying again is the supported way to move an
installation.

**Concurrent deployers.** Two controllers racing to install on the same host
are outside what deployment protects against: there is no host-side
installation lock, and each push stages under a fresh `mktemp` name so
concurrent writes cannot interleave into a torn file, but the last writer
wins. The ordinary single-controller checks — a proven-older host is upgraded,
a proven-newer host refuses the downgrade — remain the whole guarantee.

**Own-executable limit.** The default reads the executable file at deploy time,
not a copy of the running process. Replacing that file while the controller runs
changes what it pushes. A cross-commit replacement fails the post-install build
check, but another dirty build at the same commit can report the same label and
escape that check. Restart the controller after replacing its executable.

### Trace browser AppWire traffic

Use `--appwire-trace` to diagnose excessive browser WebSocket traffic. The flag
records every AppWire data frame on each browser `/rpc` connection:

```bash
umask 077
hub_config="${XDG_CONFIG_HOME:-$HOME/.config}/evener/hub.toml"
trace_dir="$(mktemp -d)"
trace_file="$trace_dir/hub-appwire.jsonl"
evener hub --config "$hub_config" --appwire-trace "$trace_file"
```

The hub creates `trace_file` with mode `0600` and refuses to overwrite an
existing path. Omit the flag during normal operation; tracing is off by default.

Each JSONL record contains a UTC `timestamp`, a process-local `connection`
(`conn-N`), and an `event` (`open`, `frame`, or `close`). Frame records also
contain a hub-relative `direction` (`browser_to_hub` or `hub_to_browser`), the
exact `bytes` count, and the complete raw JSON `frame`. The trace covers AppWire
data frames, not WebSocket ping, pong, or close control frames. It excludes the
hub's separate connections to Evener daemons.

The raw frames can contain prompts, transcripts, paths, tool arguments, and
credentials entered through Settings. Keep the file private, inspect it before
sharing it, and never commit it. Stop the traced hub after reproducing the issue,
then analyze it locally. Share only a reviewed, sanitized excerpt, never an unreviewed raw trace.

For a compact first pass, list each frame's connection, direction, size, request
ID, and method:

```bash
jq -r '
  select(.event == "frame") as $record
  | ($record.frame | fromjson) as $frame
  | [$record.connection, $record.direction, $record.bytes,
     ($frame.id // "-"), ($frame.method // "response")]
  | @tsv
' "$trace_file"
```

To find the connections and message types producing the most traffic, aggregate
frame counts and bytes before inspecting individual payloads:

```bash
jq -s -r '
  [ .[]
    | select(.event == "frame")
    | . + {message: (.frame | fromjson)}
  ]
  | group_by([.connection, .direction, (.message.method // "response")])
  | map({
      connection: .[0].connection,
      direction: .[0].direction,
      method: (.[0].message.method // "response"),
      frames: length,
      bytes: (map(.bytes) | add)
    })
  | sort_by(-.bytes)
  | .[]
  | [.connection, .direction, .method, .frames, .bytes]
  | @tsv
' "$trace_file"
```

The columns are connection, direction, method (or `response`), frame count, and
total bytes, ordered by total bytes. Use the process-local connection ID to
correlate an `open` record, its frames, and the final `close` record.

## Check the running hub

Visit the private authorization URL once in your browser. It sets the cookie; afterward, open the plain hub origin without the token path.

This unauthenticated health check requires only `curl`:

```sh
curl -fsS http://127.0.0.1:9180/api/health
```

Check the version and startup time against the process you intended to run. Health does not validate provider credentials. For client integration, use the [AppWire protocol](appwire-protocol.md) and [integration guide](integrations.md), not an unauthenticated model-list URL.

A source build must embed the built web app. `make build` runs `build-web`
before compiling, so the hub binary carries `frontend/dist`. A plain `go build`
embeds only `frontend/dist/PLACEHOLDER`: `/api/health` still answers `200`, but
`/` and every other page route return `503`. For a source build, confirm
`"web_app_built": true` in the health check above, then load `/` in the
authorized browser and confirm the app shell renders. When the web app is
missing, the 503 body names `make build-web`, and startup logs a warning naming
`make build`.

A live functional check can incur provider charges: authorize the browser, choose a known directory and model, start a small task, confirm transcript updates, then refresh and confirm the same session remains readable. Review the task's actual output separately from hub health.

## Upgrading and migrating safely

The documentation site tracks main. Release builds can lag it; snapshot builds follow ongoing development. Record the current version and installation prefix before changing channels. The installation guide owns download procedures; **Settings → System → Hub** (**Settings → Hub**, **Updates** sub-section) owns an installed hub's update flow above.

**Before shutting down an older daemon:** saved session trees containing legacy
delegate lifecycle or legacy delegate-addressed watch state resume with that
state ignored. Read [what is and is not
resumed](../UPGRADING.md#before-shutting-down-an-older-session). Finish
essential work first. Layout migration does not convert that format, and
saved-history visibility is not proof that old delegates continue.

1. Finish work that must not straddle a version change. In each session's actions menu, choose **Shut down** and confirm. This stops the agent process; the composer's **Stop** only interrupts a turn. Verify that the old daemon process has exited before copying state. A hub restart alone does not stop its session daemons.
2. Inventory effective paths and make a private [backup](security.md#storage-and-backups). Copying live state is not guaranteed consistent.
3. Preview any legacy-layout migration on the owning host:

   ```sh
   evener migrate --dry-run --verbose
   ```

4. Review the paths before running `evener migrate`. It moves supported legacy layouts and converts old provider schema, preserving `providers.toml.pre-registry`. It is not a universal session-format repair or a promise that old project identities become current ones.
5. Restart the intended hub, check health/build, and verify saved-session visibility. Resume only compatible saved state after installing the intended runtime. If restoration rejects legacy state, preserve it for reading and continue in a fresh root as described above.
6. Verify the session daemon separately from the hub. On the owning host, check its new rendezvous record's PID against the process's start time and executable path. For a direct authenticated AppWire connection to that daemon, `initialize` returns its running build in `serverInfo.version`; compare it with the intended build. A hub health response or `evener --version` alone does not prove that an existing daemon was replaced. Keep rendezvous credentials private.

Keep the pre-upgrade backup until you have checked workspaces and saved sessions. Do not restore over new work or assume an older executable can read newly written state. See [provider migration](internals/llm-provider-config-and-launch.md#upgrading-from-the-old-schema) for renamed instances and changed credential variables.

## Operations notes

- Evener daemons spawned by the hub keep running if the hub exits. Use the
  session actions menu's **Shut down**, not the composer's **Stop**, to end a daemon.
- Existing daemons keep the `evener` binary they were spawned from. Install the
  intended build, shut down the old daemon, then resume the saved session. Verify
  the new daemon as described in the [upgrade procedure](#upgrading-and-migrating-safely).
- Do not blanket-prune `run_dir`, and never delete a live rendezvous file or
  log. The hub owns cleanup. For a specific suspected stale rendezvous file,
  inspect its recorded PID, verify it is the expected Evener daemon, and
  confirm that process is no longer alive (for example, `kill -0` fails; a PID
  can be reused). Re-check before removing only that file. Leave logs in place
  for diagnosis.
  Saved transcripts live under the state directories matched by `state_glob`.
- Keep `hub.toml`, env files, the auth token, run directories, and state
  directories private to the service user.

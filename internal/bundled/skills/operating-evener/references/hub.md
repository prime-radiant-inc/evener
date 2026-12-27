# Running a hub: reference

Exact facts for configuring and diagnosing an Evener hub. [Evener hub](https://evener.org/docs/evener-hub.html) is the guide for people.

## What needs the user's decision

Changing the listen address, setting `public_url` or putting a proxy in front, showing the sign-in link, creating or rotating tokens, pairing devices, and stopping or restarting a hub are the user's decisions. Ask before doing any of them. A hub you are running inside may be hosting your own session.

## Find the setting that controls this view

First identify the browser, the connected hub, and any selected remote
host. A remote session can use a different machine for each role.

| Symptom | What to check |
| --- | --- |
| Enter sends unexpectedly | In **Input & shortcuts**, check **Enter sends** in the affected browser. The switch also changes Shift+Enter from the steer action to a newline. |
| A letter still runs a command | **Character-key shortcuts** controls the built-in `?` trigger here. Look for a custom shortcut under **Customize shortcuts**. Changing it affects other clients on this hub. |
| A shortcut conflicts | Press Escape and capture a different shortcut. A local rejection sends nothing to the hub. |
| The hub failed to confirm a shortcut | **Retry** reloads the hub's bindings. The capture still shows the proposal. Note it, wait for the reload, then focus the capture and press Escape to see the effective shortcut. Recapture only if needed. |
| A shared conversation view seems to have no effect | In **Conversation display**, match **Desktop** or **Mobile** to the affected layout. Look for a local override. **Use the shared default** clears just that override. A save error's **Retry** on the layout card can write to the hub. |
| The conversation opens above the latest message | Check the session reference first. If the right conversation opens at an older reply, check **Open at unread replies** in this browser. |

Keep these changes separate from session defaults and project permissions.
To verify, return to the same browser and layout. For a shared change,
check another connected client if available and account for its local
overrides. Avoid editing a remote host's files to change a browser preference.

### Check for newer messages

Confirm the session and pane. Two panes showing one session can
hold different places. **New since your last visit** uses the
last finished turn saved when switching sessions or closing a
pane in Evener. Closing or reloading the browser tab can leave
that record stale or missing. It cannot tell you what the user
read.
If the arrow says **Failed turn**, inspect that turn. The arrow
can point up. Use the arrow marked **latest**, **needs you**, or
a count of **new** items to return to live work. The separate
Next control can change sessions. Check the end again before
reporting the outcome. A held page can end before the latest
reply.

## Commands

| Command | What it does |
| --- | --- |
| `evener hub [--config PATH] [--addr HOST:PORT] [--evener PATH] [--wait-lock DURATION]` | Starts the hub. `--evener` selects the binary for session processes (default: `evener` on `PATH`). |
| `evener hub endpoint --json [--config PATH] [--addr HOST:PORT]` | Reports `stopped`, `starting`, `running` or `unavailable`, the config path, and the bound address. Starts nothing and reads no credential. |
| `evener hub login-url [--config PATH]` | Asks the running hub for a private sign-in link and prints it. The link signs in one browser, once, within ten minutes; until then anyone who has it can use it. |
| `evener hub restart [--config PATH] [--addr HOST:PORT] [--timeout DURATION]` | Execs the binary at the hub's launch path in place and waits for the new process. Session processes keep running. |
| `evener hub attach --stdio [--config PATH] [--hub-url http://127.0.0.1:PORT]` | Run on the hub's machine. Carries AppWire messages between the running hub and stdin/stdout, one JSON message per line. It never starts a hub. A controller runs it over SSH. |

Run `endpoint`, `login-url` and `restart` as the service user with the service's config path and XDG environment, or they select a different hub. These commands and `attach` reach the hub over `<hub_state_root>/hub.sock`, or its TCP listener when there is no socket to reach.

`evener hub restart` and `attach` need a hub with a loopback origin, even when the socket exists. For a hub bound only to a private network address, `attach` is refused and the user restarts it from **Settings → Hub**.

## Help a user navigate Needs you

In the web workspace, **Needs you** above the composer advances in
the hub's queue order. The sidebar can show a different sort order.
The ellipsis opens a list of other sessions. The command palette also
offers **Go to next session needing you**.

If the button disappears, check the focused conversation for a question,
permission request, or text composition in progress. Check open dialogs
and the palette. A count alone cannot establish that another session
is ready to open. A stale row can stay visible during a refresh.
Use **Load more** when available to retry a failed page. Avoid asking
the user to reload or close a pane with unsent attachments. Browser
Back can restore the original reader while it remains in memory.

## Listener and origins

The listener is chosen in this order: `--addr`, `EVENER_HUB_LISTEN_ADDR`, `addr` in `hub.toml`, then `127.0.0.1:9180`. A variable or flag that is present but empty is an error. Port `0` picks a free port, which can change on each start.

`public_url` is the origin the hub advertises in sign-in links and pairing invitations: `http://host[:port]` or `https://host[:port]`, with no path, query or credentials. It changes neither the listener nor TLS. The hub serves plain HTTP and its cookie is not marked `Secure`, so a TLS proxy has to add `Secure`, proxy WebSockets, and keep `/auth/` paths out of public access logs.

Every route needs a signed-in browser's cookie, a paired device's secret or the hub token, except `/auth/` links, `/api/health`, `/api/device-pairing` and the app icons. `/auth/code/<code>` is the single-use sign-in link. `/auth/<secret>` takes the secret of a signed-in browser or paired device, or the hub token. Scripts send `Authorization: Bearer <token>`. `mobile_base_url` and `EVENER_HUB_ADDR` are retired and refused: use `public_url` and `EVENER_HUB_LISTEN_ADDR` (server) or `EVENER_HUB_URL` (client).

**Settings → Clients** lists signed-in browsers and paired devices, each with **Sign out**. Each phone or other device gets its own secret when it pairs, never the hub token. An unused pairing secret stops working after 30 days. Signing out does not cut off anything that holds the hub token, such as scripts and phones paired with an older version, which are not in the list; replacing the token does, and signs out every browser and device.

## Files

State root: `$XDG_STATE_HOME/evener`, or `~/.local/state/evener`. Config root: `$XDG_CONFIG_HOME/evener`, or `~/.config/evener`. Evener ignores relative XDG paths. `hub_state_root` in `hub.toml` moves the hub's state root and requires local disk.

| Path | Holds |
| --- | --- |
| `<hub_state_root>/auth-token` | The hub token. Created with mode `0600` if missing. An existing file's mode is not repaired. Read once at startup. |
| `<hub_state_root>/browser-sessions.json` | Signed-in browsers and paired devices, with a hash of each one's secret. |
| `<hub_state_root>/hub.sock` | Socket for commands on the hub's machine. Removed when the hub stops. |
| `<hub_state_root>/hub.lock` | One hub per state root. Never delete it to clear a lock error. |
| `<hub_state_root>/schedules/` | Scheduled jobs. |
| `<hub_state_root>/attached-hosts/state.json` | Remote hosts to reconnect at startup. |
| `<state root>/run/` | One rendezvous file, socket and log per live session process. The rendezvous files contain tokens. |
| `<state root>/projects/*` | Saved sessions and project state. |
| `<state root>/index.db` | Default `past_index_db`. Preserve the hub identity, archive decisions, favorites, pins, and seen markers here. |
| `<past_index_db>.session-search.db` | Rebuildable search index for session metadata. Storage calls this file **Past index**. |
| `<hub_state_root>/search.db` | Rebuildable message index. Protect both indexes as private session data. |
| `<config root>/AGENTS.md` | The user's standing instructions, loaded by new sessions. |
| `<config root>/skills`, `plugins` | User extension folders. |

Moving `hub_state_root` does not move `run_dir`, `state_glob`, `past_index_db` or the config and credential files.

## Check a missing search result

Check which hub owns the session. Cross-session search uses the
connected hub's own roster and indexes. For an attached host, open
the session in the sidebar and use **Find in session**. On the owner,
verify the service account, config, `state_glob`, and session ID.
A match in the web palette can come from the roster, saved metadata,
or messages. In **Found in messages**, unquoted words match prefixes
in one message. Quote consecutive whole words. Tool output and reasoning
fall outside that index. Try the session ID or check the saved transcript
on its host. A search miss cannot establish that a session was deleted.

After startup the hub may still be indexing. A nonzero session count
under **Storage** measures entries in memory. It says nothing about
whether either search file is current. Check the hub log for search
errors. Never delete `past_index_db` to repair search.

## hub.toml

Location: `<config root>/hub.toml`, or `--config`. The file is optional. A path named with `--config` must exist. Restart the hub after editing. Paths are literal (no `$HOME` expansion). Keep it mode `0600`. The hub rewrites the file when hosts change in Settings, and comments and formatting are lost.

```toml
addr = "127.0.0.1:9180"
hub_state_root = "/var/lib/evener/state/evener"
run_dir = "/var/lib/evener/state/evener/run"
state_glob = "/var/lib/evener/state/evener/projects/*"
past_index_db = "/var/lib/evener/state/evener/index.db"
spawn_timeout = "30s"
api_log = false
```

| Key | Default | Effect |
| --- | --- | --- |
| `addr` | `"127.0.0.1:9180"` | Listener. |
| `public_url` | unset | Advertised origin. |
| `hub_name` | hostname without `.local` | Name shown to clients, up to 64 characters. |
| `hub_state_root` | state root | Token, sign-ins, lock, schedules, host records. |
| `run_dir` | `<state root>/run` | Rendezvous files and session logs. |
| `state_glob` | `<state root>/projects/*` | Where saved sessions are indexed from. A relative glob matches from the hub's working directory. |
| `past_index_db` | `<state root>/index.db` | Durable hub database. Include its SQLite companions in offline backups. |
| `past_index_rebuild_interval` | `"60s"` | Index refresh. |
| `past_results_per_page` | `50` | Shown in Settings. Search limits Past to 20 results and message matches to 20 sessions regardless of this value. |
| `spawn_timeout` | `"30s"` | Time allowed for a session process to start. |
| `daemon_idle_timeout` | `"1h"` | Idle retirement of session processes. `"0s"` disables it. Applies to processes started afterward. |
| `daemon_nice` | `0` | Niceness `0` to `19` for session processes and the commands they run. |
| `peer_messaging` | `true` | Whether sessions on this hub, and on hubs connected to it, can message each other and see each other's name, project, status, tasks and whiteboard. Both hubs must have it on. Applies to every session when the hub restarts. |
| `resume_killed_sessions_on_boot` | `false` | At boot, resume every session whose process died with the previous hub, and allow unattended crash restart of turns interrupted mid-run. Sessions that crashed with unstarted accepted messages start again without this setting. A resumed interrupted turn can repeat a tool call that already had an effect, so the user chooses. |
| `api_log` | `false` | Save provider attempts when the hub starts an Evener process, including on resume. Explicit launch settings win. Running processes keep their setting. |
| `plugin_auto_upgrade` | `true` | Background upgrades for plugins that opted in. |
| `plugin_auto_upgrade_interval` | `"12h"` | Time between ticks after the startup pass. Use quoted durations. Zero or negative selects 12 hours. The minimum positive interval is one minute. |
| `navigation_cache_bytes` | 64 MiB | Cache for sidebar updates. |
| `roots` | unset | Project root folders on the hub's machine, shown to clients. |
| `host_probe_timeout` | `"10s"` | Deadline for one remote-host health check. |
| `host_min_free_space_bytes` | 512 MiB | Free space needed to report healthy. |
| `host_tombstone_retention` | `"168h"` | How long removed hosts are remembered. |

Let the user decide whether to record provider traffic. Prefer a single
launch over changing the hub default. A resumed process can pick up a
different setting, and a launch file that fails to resolve on resume can
leave the hub default in effect. Logs can grow large and contain private
prompts and replies. Use `evener doctor apilog SESSION --summary` on the
session host first. An empty file can simply mean the process held the
session lock with recording off. Turning recording off preserves past records.

Write durations as strings. A bare integer means nanoseconds: `daemon_idle_timeout`, `host_probe_timeout` and `host_tombstone_retention` refuse it, others accept it silently. Retired `status_poll_interval` and other `host_*` retention keys are ignored with a warning. `codex_sources` and `codex_launches` stop startup until removed.

`[[hosts]]` entries are covered in `use_skill(skill_name="operating-evener", doc="references/remote-hosts.md")`.

With `plugin_auto_upgrade` on, the hub can fetch **every** marketplace
at startup and on each tick, even with no plugins installed. Turning
it off leaves manual checks available. See
[automatic upgrades](plugins.md#check-an-automatic-upgrade).

## Running under a service manager

The service user should own the repositories and Evener's config. A service does not see variables exported in a login shell, so set provider variables and XDG paths in the service definition or an env file only that user can read.

systemd:

```ini
[Service]
ExecStart=/usr/local/bin/evener hub --config /etc/evener/hub.toml
KillMode=process
OOMPolicy=continue
```

Without `KillMode=process`, the default `control-group` makes `systemctl restart` kill every running session mid-turn. The hub logs a warning once when it detects this. Without `OOMPolicy=continue`, systemd stops the hub when a session is killed for lack of memory. A supervisor that signals a whole process group should instead send `kill -TERM <hub-pid>`, wait for exit, then start the replacement, with `--wait-lock 30s` if they can overlap.

Supervisor and redirected logs never contain the sign-in link. Use `evener hub login-url`.

## Check a waiting session

If a user asks why a session says **Waiting**, check its jobs, delegates,
and watches in **Overview**. A turn can finish while a managed job runs
or a watch waits for an event. Don't send a reminder just to wake the
agent. A job or watch alone can leave the row without a working indicator.

Check the session named in the browser's **Overview**. **Agents**
includes descendants at every depth. Check **Jobs** on the session
that ran the job and **Watches** on the one that receives the
notification. If a parent watches a child's job, look for the job
on the child and the watch on the parent. Scroll for older rows.

For foreground work, check the recorded shell call. If the
command moved to the background, follow it in Jobs. Read the exit
status before reporting success. **Tasks** counts cancellations.
When task sharing is on, parent and child can show the same list.
Count it once.

Distinguish **Waiting** from **Waiting for you**. The latter asks for a
reply. Check the hub's Needs you queue separately. A warning can put a
session in that queue even while the web sidebar shows it under Working.
An offline host leaves you with the last report. Recheck after it reconnects
before you conclude a process stopped.

## Follow a delegation

In a desktop browser, read the name on each conversation before
typing. Selecting text in a parent column leaves the child's
counters in the bottom bar. Use the parent's counters to check
its own jobs. If the child is still under its owner's control,
request the follow-up through the owner. Closing the inspection
tab leaves the agent running.

## Session processes

Stopping the hub leaves session processes running, and they keep the binary they started with. To move a session to a new build, the user chooses **Shut down** in its actions menu (the composer's **Stop** only interrupts a turn), then resumes it.

Leave files in `run_dir` alone. For one suspected stale rendezvous file, confirm its PID is an Evener session process that is no longer alive, then remove only that file and keep the logs.

## Checks

```sh
curl -fsS http://127.0.0.1:9180/api/health
```

Health says nothing about provider credentials. For a source build, check `"web_app_built": true`; a plain `go build` omits the web app, and every page returns `503` while health still answers. Build with `make build`.

To confirm which build a session runs, match the PID in its rendezvous file against the process's start time and executable path. `evener --version` alone does not prove a running process was replaced.

## A session stops updating

Keep the session running. Save the draft and check for a waiting message
or an accepted turn before retrying. Compare another session on the same
host and the same conversation in a second tab. A working sidebar and
a successful health check leave the session feed untested.

With an authorized trace, match `evener/thread/resync` to the affected
ref. Look for a new `evener/thread/history/read` or `thread/read` for
that ref and match its response by request ID on the same connection.
The hint alone cannot tell you whether the agent received a message.
Record method names, times, and outcomes. Keep raw frames private.

The hub can log a snapshot when a request waits for a read slot or
a queue fills. A lone stalled read may leave none. Look for `targets`,
`owners`, and counts for active phases such as `relay`, `daemon`, and
`publish`. A count alone cannot identify the session. Report which
reads completed and whether the second tab caught up.

## Updates from Settings

**Settings → Hub**, **Updates**: **Update and restart** downloads the selected channel (Release or Snapshot), verifies the SHA-256 against the release's `checksums.txt`, installs into the prefix the hub was launched from, and restarts. The checksums are not signed. Published builds exist for linux/amd64 and darwin/arm64. A hub launched from outside a managed installation cannot be replaced this way.

## Verifying a token rotation

The user rotates by stopping the hub, moving `auth-token` aside and starting the hub again. The hub has to stay stopped in between: `systemctl --user stop UNIT` for a user unit (also disable any timer or socket that starts it), or `launchctl bootout "gui/$(id -u)/LABEL"` for a launchd job (`kickstart -k` restarts it at once). `/api/health` needs no token, so it proves nothing. Check `/api/debug/subscriptions` instead: it must answer `401` with the old token and `200` with the new one. Pass the tokens from the files without printing them or putting them in command arguments.

## Diagnose a missing browser alert

1. Check **Needs you** and the tab title first. A normal final
   message or a job waiting in the background need not raise either.
   Check that the host is online and that the user hasn't archived
   the session or its project.
2. If the session entered **Needs you** or its reason changed,
   check **Settings → Preferences → Notifications** in that browser
   even if the count held steady. The title count starts
   on. The icon, desktop alerts, and sound start off. Ask before
   changing preferences or browser permissions. A saved desktop
   preference alone cannot grant permission.
3. For a test, use one disposable tab. Reload it if a different hub
   tab just closed. The browser can give one tab control of sound
   and desktop alerts for its lifetime. Let the hub connect and
   observe a session change first. Move focus away, then test a
   new question. Startup and reconnection can absorb the first
   change silently. A plain warning needs **Everything needing me**
   to sound.

## Tracing browser traffic

`evener hub --appwire-trace NEWFILE` records every browser AppWire frame as JSON lines (`timestamp`, `connection`, `event` of `open`, `frame` or `close`, and for frames `direction`, `bytes`, `frame`). The file is mode `0600` and must not exist. It can contain prompts, file contents and keys typed into Settings, so keep it private and turn tracing off afterward.

```sh
jq -r 'select(.event=="frame") | [.connection,.direction,.bytes,(.frame|fromjson|.method // "response")] | @tsv' "$trace_file"
```

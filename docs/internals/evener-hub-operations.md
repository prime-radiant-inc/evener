# Hub operations internals

How the hub authenticates, stores state, restarts, updates, deploys to hosts and serves Managers. People running a hub read [Evener hub](../evener-hub.md) and [remote hubs](../evener-hub-remote-operations.md).

## Daemon tokens and the dial lock

Each daemon the hub spawns mints its own bearer token, records it only in its
owner-only rendezvous file, and serves AppWire on a Unix socket in the
owner-only run directory (`evener serve --addr unix`), named `<pid>.sock`
beside its rendezvous file. When the run directory cannot hold the socket,
because its path is too long for a socket address (104 bytes on macOS) or its
filesystem has no Unix sockets, the socket goes in a fresh owner-only directory
under `/tmp` that the daemon removes on exit. The hub dials each daemon with
the token from its rendezvous file, and before it writes a request to a daemon
socket it checks that the kernel reports the listening process as the hub's own
user; a socket that is gone or served by another account counts as a stopped
daemon.

A daemon whose rendezvous endpoint is TCP is dialed over TCP with its token and
no check of who is listening. That covers a hand-started `evener serve`, whose
default address is loopback TCP, and any daemon already running when the hub is
upgraded from a version that spawned TCP daemons: its session stays with it, and
moves to a Unix socket when the daemon next restarts. Remote hosts are reached
through their own hub, which dials its daemons by these same rules.

When `EVENER_HUB_TOKEN` is unset, a direct `evener serve` mints a per-daemon
token the same way, whatever its `--addr`. The hub serves a strict content security policy. When you expose it
further, put it behind an SSH tunnel, VPN or private-network firewall, or an
authenticated reverse proxy — the token is a bearer capability, not a per-user
login system.

A daemon's shutdown takes its listener's exclusive dial lock before closing the
listener and holds it until the session's ownership proof is released, so no
dial can verify the old owner and reach a replacement listener. The hub holds
the same lock shared across an admitted daemon dial; a concurrent shutdown and
connection therefore either reaches the daemon that owns the listener or
receives a retryable session-unavailable result while shutdown holds the lock.

## Runtime directories

Evener creates directories as needed. The default locations below use
the service user's [config and state roots](../../envvars/userdirs/userdirs.go).
An absolute `XDG_CONFIG_HOME` or `XDG_STATE_HOME` selects the corresponding
base. Otherwise Evener uses `.config` or `.local/state` under the home
directory. On Unix, an unset or empty `HOME` falls back to the account
database. A relative `HOME` supplies no usable home directory. The roots
append `evener` to the bases. By default `hub_state_root` uses the
state root.

- `<state-root>/run` holds each live daemon's
  rendezvous file — a small JSON document, named by PID, that tells the hub
  how to reach and authenticate to that daemon — plus per-daemon logs.
- `<state-root>/projects/*` is durable per-project
  Evener state and saved transcripts.
- `<state-root>/index.db` holds durable
  past-session state: user archive/favorite/pin/seen decisions and hub
  identity. Its rebuildable session-search mirror is the sibling
  `index.db.session-search.db`. Neither is the message-search `search.db`
  under `hub_state_root`.
- `<hub_state_root>/auth-token` is the hub's
  capability token (see above).
- `<hub_state_root>/schedules/` stores hub-owned scheduled job definitions
  (`<id>.toml`) and run state. See [Scheduled jobs](../schedules.md).
- The service account's XDG state root holds
  [external harnesses](../external-harnesses.md) independently of
  `hub_state_root`. Manual profiles and tool grants live in
  `acp-harnesses.toml`. Settings saves enabled IDs in
  `acp-harnesses-managed.toml` and installs connectors under
  `harnesses/<id>/`. Check `harness-diagnostics/<id>.json` for
  the latest recorded launch failure. A sign-in request during a
  turn leaves a separate marker under `acp-turn-observations/`
  keyed by profile fingerprint. See [harness diagnostics](acp-diagnostics.md).
- `<hub_state_root>/attached-hosts/state.json` records remote hosts that reached
  attached state so the hub can reconnect them automatically at startup. See
  [Remote hub operations](../evener-hub-remote-operations.md).
- `<config-root>/skills` and
  `<config-root>/plugins` are user extension roots
  created by Evener startup.
- `<config-root>/AGENTS.md` holds the host's
  [personal instructions](#personal-and-project-instructions). Edit it in
  **Settings → Agent setup → AGENTS.md**.

Extension discovery and enablement have separate rules. Use [Extensions](../extensions.md) to choose a source; `skills_dirs` and `plugin_dirs` add explicit launch sources, while installed plugins have their own enabled-by-default state.

`hub_state_root` requires local storage, enforced by best-effort OS filesystem
classification. Unknown Linux filesystem types are admitted, not certified.
Changing this root does not relocate the independently resolved `run_dir`,
`state_glob`, `past_index_db` or credentials/config stores. Preserve durable
state and the token before changing it. See [local hub state and manual
relocation](evener-hub-state.md) for refusal/recovery, the selective offline
copy procedure, coordinated upgrades and detection/proof limits.
The hub matches a relative `state_glob` from its working directory. Preview reads,
forks and deletion use the matched project directory, even when the working
directory name contains glob characters such as brackets.

## Personal and project instructions

The personal file follows the host's user config root. A hub launch
passes its absolute path to the native [daemon](../../cmd/evener-hub/spawn.go)
with `--agents-doc`. Setting `XDG_CONFIG_HOME` for the child therefore
leaves it on the file the host editor uses. `EVENER_LAUNCH_CONFIG_ROOT`
moves launch configuration only. Without an explicit path, the daemon
uses its own default user config root. A relative path yields no personal
file. If the hub cannot resolve a config root, its editor refuses reads
and writes.

### Which text reaches the model

[Session initialization](../../agent/session_init.go) normally
reuses recorded instructions on native resume. It can update app and
sandbox disclosures without rereading those files. A fresh render, including a
restore without a saved prompt, calls the [instruction loader](../../agent/internal/workspace/instructions.go).
It places a readable, nonblank personal file first. It resolves the
working directory and walks down from the Git root, or checks just the
working directory outside Git. At each level it tries the files in
[model surface order](../../agent/provider/profile.go).

| Native surface | Files in order |
| --- | --- |
| OpenAI | `AGENTS.md`, `.codex/instructions.md` |
| Anthropic | `CLAUDE.md`, `AGENTS.md` |
| Google | `GEMINI.md`, `AGENTS.md` |
| Generic | `AGENTS.md` |

The personal file gets 32,768 input bytes. All project files share
a separate 32,768 bytes. A file that fits exactly stays intact.
On overflow the loader backs up to a UTF-8 boundary, appends a personal
or project truncation marker, and omits later files in that group.
The `instruction_docs_truncated` warning reports the affected files
after session start. The [renderer](../../agent/session_prompts.go)
omits both groups for `explorer` to save context. For other native roles
the [template](../../agent/prompts/system.md.tmpl) labels each block by
path. `tildeCollapse` abbreviates a personal path under the home
directory returned by `os.UserHomeDir`. On Linux without `HOME`,
config lookup can still succeed through the account database, but
the prompt can show the full path.

An [external harness](../../cmd/evener/serve_acp.go) in traditional
mode manages its prompt. In Full mode Evener builds a new
[tools host](../../cmd/evener/serve_acp_full.go) and passes its prompt
to the adapter. Reopening that host can reread instructions. This
profile checks `AGENTS.md` alone for project files. The hub's ACP
launch and resume paths skip `--agents-doc`. A direct `evener serve`
launch in Full mode can supply that option. On resume the saved
`AgentsDocPath` fills an empty option, even through the hub. Without
either value the personal file follows the daemon's user config root.

### How an edit reaches disk

The host's [AppWire handlers](../../cmd/evener-hub/app_rpc_agents_doc.go)
serialize reads and saves. `evener/settings/agentsDoc/get` takes `{}`
and returns `path`, `exists`, and `content`. A missing file returns
`exists: false` and empty text. `evener/settings/agentsDoc/set` takes
`content` and replaces the entire file, including any final newline.
There is no revision check. The last write wins.

- The writer follows a resolvable symlink. A missing target causes
  replacement at the configured path, so saving over a dangling file
  link replaces that link. Other resolution errors stop the save.
- The writer creates missing parent directories, writes and syncs a
  temporary file in the target directory, closes it, then renames it
  over the destination. It sets mode `0644` even if the previous file
  had stricter permissions.
- After rename the store reads back the file and publishes
  `evener/settings/agentsDoc/changed` in commit order with the same
  fields as a read. If the read fails, it broadcasts the text it
  wrote and returns an error to the caller. A failure before rename
  sends no change. Read again before retrying an uncertain save.

The [editor](../../cmd/evener-hub/frontend/src/panes/settings/sections/agentsDoc.tsx)
uses the selected host's store. Switching hosts drops the draft.
A clean editor adopts a received change. If it matches the draft, the
draft becomes clean. A change differing from both draft and baseline
leaves the draft visible with **Load current**. This button adopts
the [store's copy](../../cmd/evener-hub/frontend/src/stores/agentsDoc.ts)
without a disk read. **Revert** restores the edit baseline. A failed
refresh with a cached document offers **Reload**. Reopen the section
after an initial read failure or to pick up an outside edit. Editing
the file on disk alone sends no notification. An unsaved draft can
still overwrite a newer version. Copy the draft before leaving and
compare before saving.

For a regression check, use a disposable home and repository with
distinct instructions. Compare the native launch prompt before and
after a save, on resume, and in a fresh session. Check both size
limits independently. Cover two writers, a read failure after rename,
and changing hosts with a draft. Start with the [public loader](../../agent/project_docs_test.go),
[workspace limits](../../agent/internal/workspace/instructions_test.go)
and [hub](../../cmd/evener-hub/app_rpc_agents_doc_test.go) tests.

## API request logging

The hub passes `--api-log on` or `--api-log off` to each `evener serve`
process it starts. An explicit launch setting wins in either direction.
Otherwise `applyHubAPILogDefault` uses `api_log` from `hub.toml` (default
`false`). The `evener/launch/resolve` preview reports `hub` provenance
for this default. The hub requires `launch-check` to advertise `api-log`
so an older binary cannot silently enable recording.

A running daemon keeps its setting across hub restarts. When the hub
spawns a replacement for a saved session, `resumeRequestForConfig` can
resolve launch files again. A failed resolution leaves the hub default
in effect. A one-time override on the original launch may therefore
differ from the setting on resume.

See [Provider attempts](../../llm/apilog/README.md) for the private file,
its role in session ownership even with logging off, and the limits of
request and response capture.

## Session plugin selection

[Choose plugins for one session](../extensions.md#choose-plugins-for-one-session)
describes the controls. A new native session starts with one decision
per **manifest name**. Excluding a plugin keeps its hooks, skills,
commands, delegate roles, and MCP servers out of session initialization.
It leaves independent sources alone. The resolver still reads candidates
to validate them. Selection provides no isolation from untrusted files.

### Preserve presence across the launch boundary

| `launchOverrides.enabledPlugins` | CLI | Effect |
| --- | --- | --- |
| absent | no flag | Use explicit directories and installations enabled by default |
| `[]` | `--enabled-plugins=` | Select no plugins |
| `["one","two"]` | `--enabled-plugins=one,two` | Load only those names, even if off by default |

`internal/launchconfig` appends `plugin_dirs` across layers.
The `enabled_plugins` schema row has no defaultable layer.
`evener/launch/setLayer` rejects a selection and the TOML resolver
diagnoses that key. Keep the pointer to a list through AppWire
conversion, merge, and argument construction. A present list replaces
the previous value. Collapsing an empty list into an omitted field can
start a hook the user turned off.

`cmd/evener/plugin_selection_flag.go` trims each comma-separated
name, accepts lowercase ASCII letters and digits separated into words
by single hyphens, and rejects duplicates and empty elements. Repeated
flags append. A blank value marks the flag present without clearing
earlier names. Send exact names in the AppWire array.

### Resolve each name once

`internal/plugins/resolve.go` tries these sources in order.

1. Explicit plugin roots in the order supplied.
2. Installed entries enabled by default, then other installed entries.
   Each group keeps registry list order by plugin and marketplace.
3. A bundled plugin only when the selection asks for its name and
   no previous candidate supplied it. An ordinary preview therefore
   cannot offer every bundle through **All**.

The first loadable manifest wins. Match its name even when the catalog
key differs. The installed version can come from the registry. A broken
copy doesn't reserve a name. A loadable copy with a skipped component
does. Keep diagnostics for skips and duplicate paths. A disabled
installation can satisfy an explicit name, including a name also
shipped in the binary. A list fixes which names may load. It cannot
pin their sources or prevent an upgrade between inspection and start.

An unresolved store root leaves explicit roots available
with a diagnostic. A failure listing installations returns a partial
result and an error. Cancellation and deadlines stop the launch.
For other listing failures the direct CLI and worker warn and can
continue with omitted or empty selection. The hub rejects a listing
failure for any explicit selection, including `[]`, in native
`thread/start` and `evener/spawn/slashCatalog`. An empty, duplicate,
or unresolved *name* produces a selection error. `ValidateSelection`
reports these in name order. Candidate warnings alone do not veto a
launch.

### Preview, validate, and load

- `evener/plugin/preview` takes `cwd` and `launchOverrides` on the
  target host. `prepareLaunchPreview` handles a directory that doesn't
  yet exist. The controller calls `PreviewForLaunch` and returns
  `plugins`, `diagnostics`, and `selectionErrors`. A listing failure can
  fail the RPC. Preview runs no plugin code. It can create a bundled
  store and lock, stage and remove a private copy, and report a
  conflicting destination or failed cleanup. It leaves a conflicting
  bundle in place.
- `evener/spawn/slashCatalog` also takes `harness`. For Evener it
  resolves the draft, merges commands, and discovers skills. Check
  `available` and `userInvocable` for the menu. A foreign harness
  gets an empty catalog. This call uses `ResolveForLaunch`, so it
  can publish a requested bundle even though it starts no session.
  The draft catalog calls `plugin.SkillSources` even when
  `EVENER_NO_USER_SKILLS=1` suppresses plugin skills at native startup.
  In that environment a draft can advertise a skill the session lacks.
- Native `thread/start` rechecks the working directory, settings,
  model, and selection before spawning. The child receives the
  explicit directories, selection, and store root. The hub keeps
  registry paths out of `--plugin-dir` so the child can resolve the
  selection again. Otherwise a default installation could acquire
  the priority of an explicit path.
- An external ACP start through the hub rejects native overrides.
  The web picker applies to Evener. A fresh `evener serve --acp-harness`
  with a Full profile can take plugin flags for its Evener tool host.
  Traditional mode rejects nondefault plugin flags.
- Native `SessionConfig.PluginDirs` records the selected directories.
  Normal resume, fork, aside, and native child and delegate snapshots
  carry those directories. A historical snapshot without plugins
  stays empty. Loading the files again can expose edits or skip a
  broken copy. A directory supplied on the CLI can remain relative in
  the snapshot and resolve under a different working directory on
  resume. Changing an installation default leaves saved paths intact. `--resume` and `--resume-last` reject `--enabled-plugins`.
  `--resume-with` builds a new aside and replaces its directories
  with a fresh resolution.

Resolve the selection **before sandbox setup**. `SessionInfraRoots` passes
`PluginDirs` to the [sandbox root checks](../../agent/internal/sandboxinfra/roots.go)
to derive read and execution grants for hooks and servers. Waiting until
`initPlugins` to filter the list could grant access for plugins the
user excluded. Keep this ordering even when an independent sandbox
rule already allows access to the same files.

### Keep the picker in sync

Keep the browser's **Plugins** count visible before Advanced. Users
need to see what may run before sending the first prompt. A count
shows selected candidates. It cannot predict startup failures. Open
the panel for switches, sources, component details, and diagnostics.
Older hubs may supply only component counts.

`spawnPluginSelectionState.ts` starts from the preview defaults.
A switch, **All**, or **None** creates an explicit list. Reconciliation
orders it by candidate and retains missing names so the user can
remove them. A failed refresh cannot clear known issues. With a
retained response the panel permits removals and retry. Without a
response the browser shows inspection progress or an error. A local
start waits for a pending explicit preview and blocks on known issues.
A remote launch can submit despite that state. `scopedHostRead.ts`
routes preview through the selected host, which validates again at
start. A host change or a switch to an unsupported harness clears
the browser selection. A failed start keeps the draft and a successful
start resets the submitted selection unless the user edited it meanwhile.

The mobile web sheet stages changes until **Done**. Dismissing or
canceling it discards the edits. Native iOS uses `LaunchOptionsView`
when the working directory is set. Its toggles update `LaunchStore`
directly. **Use project defaults** restores omission. Both clients
must preserve the distinction between an empty list and defaults.

### Check the owning session

The web palette gets controller defaults from `evener/command/list`.
It filters plugin commands against the active session's reported
plugin names. Missing diagnostics hide plugin commands for an active
session. Without an active session the palette keeps the full list.
A filter cannot add a command from a plugin enabled just for one
session. The web composer's `Composer.tsx`
merges built-ins with the owning session model's commands and skills.
The SDK's separate `createSessionCommandCatalog` reads
`thread.evener.diagnostics` from `thread/read` and checks the returned
reference. Neither substitutes global commands for missing session
commands. An omitted `plugins` inventory
means unknown. An empty array reports no loaded plugins.

For regression coverage, start with `internal/plugins/resolve_test.go`,
`cmd/evener-hub/app_threadlifecycle_plugin_test.go`,
`agent/plugin_integration_test.go`, and `Spawn.plugins.test.tsx`.
The [plugin scenario](../../test/scenarios/dev-plugin-superpowers-brainstorming.md)
compares a draft with the live session using an isolated plugin.

## Restart

Prefer `evener hub restart` to stopping and starting the hub. The hub verifies
the binary at its launch path and execs it in place: the PID and process
lifetime stay put, `--wait-lock` is dropped, and session daemons keep running.
The exec releases `hub.lock` and the listener; the replacement re-acquires the
lock. Rediscover the bound address before reconnecting.

The exec keeps the PID, so the replacement inherits any direct children the
outgoing image had started, including detached session daemons, live SSH
channels, and children that already exited. The outgoing image's waiters die
with it. At hub process entry, before the hub command can spawn a command, the
hub snapshots its direct children from kernel process data
(`/proc/self/task/<pid>/children`, falling back to `/proc/<pid>/stat`, on
Linux; `kern.proc.all` on Darwin) and starts one exact-PID wait for each. Those
waits reap inherited children when they exit without signaling them or waiting
for any other process; commands the replacement spawns keep their own waiters.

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

Under systemd, set `KillMode=process` and `OOMPolicy=continue` in the unit's
`[Service]` section:

```ini
[Service]
ExecStart=/usr/local/bin/evener hub --config /etc/evener/hub.toml
KillMode=process
OOMPolicy=continue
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

The shared cgroup also counts when the kernel kills a daemon for lack of memory:
systemd's default `OOMPolicy=stop` then stops the whole unit, the hub included.
With `OOMPolicy=continue` the hub stays up and starts that session again if it
had messages to run.

A hub that starts under a systemd service whose KillMode would kill those
daemons anyway says so in its startup log, once per unit and mode; a later
boot that finds the mode safe clears the note, so a regression warns again.

A session whose daemon was killed outright with unstarted accepted messages
comes back by itself in every configuration (see [a session that crashed with
messages to run](../product/message-recovery.md#a-session-that-crashed-with-messages-to-run)).
`resume_killed_sessions_on_boot = true` opts into unattended re-execution of
interrupted turns and adds the others that a restart stopped: crashed sessions
whose turn was already mid-run, daemons that ended on SIGTERM, and sessions
without a message to run. With it on, the hub records a durable live-set of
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
explicit Stop still settles the turn as cleanly interrupted. A turn that
continues, here as after a crash, can repeat a side-effectful tool call whose
external effect already happened ([handle completion, cancellation and
retries](../automation.md#handle-completion-cancellation-and-retries)). The
knob is off by default. The live-set is recorded only while the knob is on, and
a boot with the knob off discards it, so sessions that stopped before the knob
was enabled are never resumed. The set freezes when the hub begins shutting
down, so a daemon whose departure is observed in that window — it died with the
hub, not before it — stays recorded for the next boot to adjudicate. Sessions
that stopped while a hub was watching are not recorded, and force-stopped
sessions are never resurrected: the resume goes through the same automatic path
a user action's retry uses, so every fence that governs an
ordinary resume governs these too.

A supervisor that cannot scope its stop signal to one process should send
`kill -TERM <hub-pid>` to the hub PID, wait for the process to exit, then start
the replacement. If the replacement can start before the old hub releases
`hub.lock`, pass `--wait-lock <duration>` (for example, `--wait-lock 30s`) so
startup waits for the lock instead of failing immediately.

## Automatic plugin upgrades

The hub can fetch Git content before the first browser connects.
[Startup](../../cmd/evener-hub/hub_startup.go) seeds marketplace
registrations before starting [maintenance](../../cmd/evener-hub/main_background.go).
[Seeding](../../internal/plugins/seed.go) writes unfetched pointers
for `claude-plugins-official` and `superpowers-marketplace` only when
`known_marketplaces.json` is missing. An existing empty map preserves
the operator's decision to remove them. In an isolated test, use a
temporary account and plugin root. To avoid startup network traffic
from this loop, set `plugin_auto_upgrade = false` before starting the
hub.

### Choose the operation

| Caller | Catalog work | Installed content |
| --- | --- | --- |
| Hub timer or `evener/plugin/checkNow` | Refresh all registrations | Try opted-in upgrades |
| `evener plugin check-now` | Use the manager's catalog lookup without the initial sweep | Try opted-in upgrades |
| `evener/plugin/checkUpdates` | Can refresh eligible catalogs and compare revisions | No installation |
| `evener plugin upgrade --all` | Use the manager's catalog lookup | Try upgrades regardless of opt-in |

The [hub settings](../../cmd/evener-hub/config.go) gate only the timer
and its initial pass. Startup seeding and garbage collection are
independent. A manual pass can run even when automatic passes are off.
By default the [loop](../../cmd/evener-hub/app_plugin_autoupgrade.go)
runs once immediately. It starts a 12-hour ticker after the first pass
finishes. The loop runs each pass synchronously and stops the ticker on
cancellation. Positive intervals below one minute become one minute.
Zero or negative intervals select 12 hours.

### Follow one pass

1. List marketplaces on the same manager the hub serves. A list error
   ends the pass. [Refresh](../../internal/plugins/marketplaces.go)
   each name in sorted order. This can clone a previously unused
   source. Reuse an intact pin and restore a damaged one at the pin.
   A directory refresh counts as changed. A timestamp-only write
   leaves update checks and subscribers alone.
2. Log individual refresh errors and continue. A failed refresh can
   leave the previous catalog available. The
   [manager](../../internal/plugins/autoupgrade.go) enumerates installed
   pairs in sorted order. A pair added after enumeration can wait for
   the next pass.
3. Under the store lock, [reread the installation](../../internal/plugins/install.go)
   and check `autoUpgrade` and the recorded source. `enabled` controls
   default selection only. Check consent and compare revisions inside
   the same lock so concurrent passes cannot both report the same
   change. Honor an opt-out recorded before a pair's turn.
4. Skip direct directory sources. A relative source in a directory
   marketplace also yields no new revision while used in place.
   A relative source in a Git marketplace can change after refresh.
   A changed staged revision must pass validation before publication.
   Keep prior published directories for live and resumable sessions.
   Repoint the registry and preserve both switches.
5. Report only changed revisions for the automatic pass. Explicit
   `UpdateAll` can count a successful no-op. Per-plugin failures do
   not undo earlier changes or prevent later attempts. The hub logs
   errors and reports `errors` alongside `updated` when applicable.
   The [CLI](../../cmd/evener/plugincmd.go) can exit successfully with
   a warning or a nonempty JSON `error`. Inspect both fields.

[Store callbacks](../../cmd/evener-hub/app_rpc.go) trigger
`evener/marketplace/updated` and `evener/plugin/updated` for their
respective changes. A catalog refresh can notify clients even when
no plugin changed. Reread the affected list. A lost
[remote checkNow response](../../cmd/evener-hub/app_host_admin.go)
can leave the outcome unknown. Inspect the selected host before retrying.

### Maintain the agent workflow

The bundled `operating-evener` skill's
[plugin reference](../../internal/bundled/skills/operating-evener/references/plugins.md)
covers inspection, trust, installation, updates, and removal.
Keep these procedures on the CLI and Settings so agents use the same
registry, validation, and locks as people. Avoid copying directories
into a guessed search path, pulling into a published revision, or
deleting a cache entry by hand. Keep credential handling separate.
Test the [bundled reference list](../../internal/bundled/bundled_test.go),
[concurrent passes](../../internal/plugins/autoupgrade_test.go),
[manual checks](../../cmd/evener-hub/app_plugin_autoupgrade_test.go),
and [notifications](../../cmd/evener-hub/plugin_store_broadcast_test.go).
Include two runs against the same revision, a failed source alongside
a working one, and a disabled installation with automatic upgrades on.

## Updating the hub from Settings

**Settings → System → Hub** (or **Settings → Hub**) groups **Updates** and
**Resident daemons** as sub-sections. The **Updates** card shows the running
build, the selected channel's latest build, and any differing binary already
staged on disk:

- **Update and restart** downloads and installs the selected channel's archive
  with the same code as `evener upgrade`, then automatically runs
  `evener/hub/restart` so the new binary takes over in one click. Every managed
  installer — the hub's own update action, `evener upgrade`, and another hub
  installing into the same prefix — shares one install transaction
  ([`acquireInstallLock`](../../internal/selfupdate/install_lock_unix.go),
  [`installExtractedBinaries`](../../internal/selfupdate/update.go)): an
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
- From an installation until the hub restarts, the running hub starts new and
  resumed sessions with the new binary: it fixes only the path of the binary at
  its own start, not the file behind it. Within one AppWire protocol version
  those sessions work under the old hub. Across a change of the protocol version
  the new binary refuses the hub's launch check, so the hub can start and resume
  no session until it restarts; running sessions go on. A message to a stopped
  session then stays on the client that sent it, shown as being sent or waiting
  without the reason, and is delivered once by itself after the restart. A new
  session is refused with the reason and its text stays in the form.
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
[upgrade procedure](../evener-hub.md#upgrading-and-migrating-safely) below). Shut down the
daemon and resume the saved session to move it to the new build.

## Deploying to remote hosts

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

## AppWire tracing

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

## Remote Manager and input support

A Manager on hub B uses B for `job_status` and other management calls, even
when someone views or starts it through hub A. Hub A does not install a
runtime binding on B's Manager.

On AppWire `thread/start`, `manager: true` starts a Global Manager. It can
supervise any session its own hub can reach, including Project Managers.
Add `projectManager: true` to limit supervision to ordinary sessions in the
[same Evener project](managers.md#project-admission) across connected hosts.
The daemon persists and reports both flags. The hub checks current membership
using project information from each session's host.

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
The real-stack [TestE2E_ManagerAcceptance](../../cmd/evener-hub/e2e_manager_acceptance_test.go)
exercises `delegate_send`, the remote worker's `ask_user`, the Manager's answer,
and the saved actors. It also checks a Manager on B using B's own hub for `job_status`.

The existing authenticated connection exchanges the hubs' persisted IDs. This
identifies cooperating hubs; it is **not cryptographic isolation between hostile
token holders**. A hub bearer token is not a hub identity. Tool arguments cannot
supply caller authority or actor metadata.

Session configuration supplies Manager schemas even while transport is down.
Calls may report unavailable, but healthy ordinary session work continues.
Resume, process restart and Clear preserve the role and scope. Fresh roots and
forks do not inherit them. See [Manager sessions](../automation.md#manager-sessions).

The shared remote source carries text Send, Queue and Steer, plus skill and command input **only when the target advertises those capabilities**. Human and Manager input use the same remote mutation receipts and target validation. Unsupported input modes stay unavailable; unrelated remote mutations are not advertised. Reads, status and sandbox approval use their existing routes.

Only a native Global Manager can use `delegate` with `hub` to start an
independent worker. The optional `hub.host` selects a host from the Manager's
hub roster and defaults to local. The hub refuses unknown or unreachable
hosts. The receiving hub checks the working directory and model before
starting the worker. Discovering a host and its models creates no session.

The real two-hub localhost SSH
[remote approval test](../../cmd/evener-hub/manager_readiness_approval_test.go)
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

## Host config storage and recovery

`hub.toml` holds the hosts and your settings. The hub rewrites it in place when a host is added, edited or removed, and comments and formatting are not preserved. The machine records behind those changes (each host's identity and generation, mutation receipts, removal tombstones, and teardown repair) live in the hub's operation store under its state root, so editing `hub.toml` by hand never touches them. A `hub.toml` written by an earlier build that still carries those record sections is moved into the store at the first start, and the original is kept beside it as `hub.toml.pre-records`.

The hub retries a failed operation store open a few times at startup. If it still cannot open the store, the hosts in `hub.toml` keep serving. Adding, editing and removing hosts resumes when the hub starts with a working store.

If a store file grants group or other permissions, the refusal names the file and its mode. On the hub machine, run `chmod 600` on that file, then restart the hub. The running hub does not reopen the file. For other open failures, check the hub log before restarting.

When a corrupt operation store file has an intact custody snapshot, the hub recovers automatically: it quarantines the corrupt file aside, serves a replacement store at the same path rebuilt from the custody records, logs the quarantine, and shows a **Host operation store was quarantined** notice in **Settings → Hub** (listing the set-aside path, store path, custody file, and quarantine epoch). A store file too damaged for custody recovery (without an intact custody snapshot) is left untouched on disk; once the file is repaired or removed, the next start opens the store and the host records move into it. Records the store holds in a shape this build cannot read (written by a newer build) pause host changes the same way until a build that reads them runs.

| Hub startup option | Effect |
| --- | --- |
| `--deploy-binary /absolute/path/to/evener` | Use a prebuilt artifact; target and Evener identity are checked |
| `--build-source /absolute/path/to/checkout` | Cross-compile from an Evener source tree on the controller |
| `--no-deploy` | Disable push and installer deployment paths |

`--no-deploy` wins over the other options; `--deploy-binary` wins over `--build-source`. When installation is required, a cross-platform host cannot run the controller's own executable, so the hub may use a published release/snapshot installer instead. Development, dirty, or unstamped builds cannot always be pinned to a published artifact. These source constraints do not apply to using an already-compatible installation. A host that needs provisioning still needs a suitable artifact and deployment permission.

The [hub deployment reference](#deploying-to-remote-hosts) retains the exact artifact, dirty-build, atomic replacement, identity, and retry rules. After an interrupted deployment, the connection manager reconciles the pending replacement against its captured requested build and predecessor process. A compatible handshake alone cannot settle that operation, and later disk changes cannot redefine its target. Inspect the operation's status when recovery remains unresolved; response loss does not prove the remote write failed.

Automatic recovery retains the host-entry check that authorized the unfinished
work. If that entry changes, it refuses further writes or restarts while keeping
the pending work. Restore the entry and retry, or issue a fresh Restart to accept
the changed entry after validation. Fresh Restart keeps the originally requested
build and installation target; it does not silently retarget the work. Replaying
the same operation ID or reconnecting cannot authorize the changed entry. A new
confirmed Deploy can replace the unfinished request at its first authorized write.

### Hub-assisted in-place restart and cross-platform channel deploys

Online remote hubs self-report their symlink-preserving `launchPath`, canonical `resolvedLaunchPath`, and `restartSupported` on `evener/host/running`. When `evener_path` is unset and the serving hub reports an absolute installable `launchPath` (basename `evener`), `Plan` and `Deploy` revalidation bind that path so pushes and installer upgrades replace the serving binary instead of installing beside it.

`evener/host/plan` records the chosen `strategy` (`push` or `remote-installer`), `targetRevision`, and optional `channel` on `HostPlan`, and persists `strategy`, `targetRevision`, `restartFollows`, and `channel` on the confirmation token. Same-platform hosts and controllers whose deploy source can push (`Manager.WillPush`) plan `push`. Cross-platform hosts on a published controller channel (`release` or `snapshot`) plan `remote-installer`, pinning the stamped release version or bounded current snapshot tip (dev, dirty, or tag-less controllers with no cross-compile source refuse terminally with `cross-platform-no-source`). During execution, `remote-installer` installs via the remote installer script (`AllowChannelTip` accepts a mutable snapshot tip that advanced between `Plan` and install, verifies the installed launch contract, refuses a newer AppWire protocol with `ErrHostProtocolNewer` before restarting, preserves the shared backing directory when an explicit `evener_path` is a cross-prefix symlink alias, and updates the pending intent and post-restart target version to the verified installed commit). The Deploy confirmation dialog displays `Install method` (`Remote installer`) and `Channel` for published-channel plans, `Observed snapshot tip` (noting it may advance before installation) for mutable `snapshot` plans versus exact `Target revision` for `push` and pinned `release` plans, and `Controller revision` when the target revision differs from the controller's own build.

When the selected install target positively matches the serving hub's reported launch path (directly or via canonical remote path resolution for binary pushes, and after installation for `remote-installer` by resolving both the installed target and `launchPath` on disk so distinct symlink aliases sharing a backing binary still use in-place restart while diverged symlinks do not) and `restartSupported` is true, online push and `remote-installer` deploys invoke `evener/hub/restart` over the attached AppWire channel (bounded by a 15-second RPC deadline and 15-second `Channel.Lost()` wait). After the old channel drops, the controller marks any active pending deployment intent in-place dispatched so reattach attaches directly to the replacement, and clears that intent only after `evener/host/running` proves health, a new `processStartTime`, and the target version; if verification fails after the channel drops, the controller retains an entry-bound startup recovery intent (converting any active deployment intent, or recording a start intent for a standalone restart when the expected version is known; empty versions never fabricate unprovable intents) so a stopped hub can be started again on reconnect. If SSH drops after installation is verified on disk and before `evener/hub/restart` reaches the hub while the compatible predecessor is still running, reconnect attaches to that predecessor while keeping the deployment pending, and explicit Restart drives `evener/hub/restart` over AppWire and settles the pending deployment after verifying the requested build and new process start time. Standalone `evener/host/restart` checks the staged launch-contract protocol (`CheckInstalledProtocol`) of the recorded `launchPath` (binding its staged build version before `exec`) and validates endpoint config (`ValidateEndpointConfig`) before invoking `evener/hub/restart`, refusing newer staged protocols or invalid remote configs while keeping the compatible hub attached. Bridge-originated `evener/hub/restart` and `evener/update/apply` requests preserve configured ephemeral listener arguments (such as `127.0.0.1:0`) so the controller rediscovers the successor's bound port through `hub-endpoint.json`, while direct browser clients keep bound-port URL preservation. Typed `update-in-progress` and `restart-config-invalid` refusals fail without falling back. If the remote hub is stopped, the endpoint-only start helper launches the configured `evener_path` and waits for `hub endpoint --json` to report running; if a hub is running without `evener/hub/restart` support, the controller returns `old-remote-binary` guidance to upgrade the selected remote installation (for example with `install.sh`) and restart any running hub on that host rather than scraping process tables or killing remote processes.

### Plan-time drift detection

`evener/host/plan` validates controller and target readiness before minting a confirmation token, returning structured `HostDiagnostic` payloads on `HostPlanNoToken.diagnostic` for the closed diagnostic vocabulary:

- **`deploy-disabled` (terminal):** Refused immediately when the controller was started with `--no-deploy`.
- **`controller-dirty` (terminal):** Refused unconditionally when the controller was built from a dirty source tree.
- **`controller-restart-required`:** Refused when the plan would push the controller's own executable and the on-disk binary drifted from the running process's startup digest or `buildinfo.GitSHA` commit. Explicit `--deploy-binary` and `--build-source` pushes are not blocked by controller disk drift.
- **`cross-platform-no-source` (terminal):** Refused when no deploy source can serve the host's OS/architecture, including when an explicitly pinned `--deploy-binary` targets a different platform (the planner does not silently fall back to a published channel).
- **`target-path-mismatch` (`evener-path-mismatch`):** Refused when the host's configured `evener_path` resolves to a different executable than the running hub reports on `evener/host/running` (or is missing/dangling while the hub runs elsewhere, including before `endpoint-migration` or custom-basename refusals on an attached probe-capable hub), directing the operator to update `evener_path` in Host Settings or stop the running hub before deploying.
- **`endpoint-migration` / `handler-absent` (`old-remote-binary`):** Returned when an attached host's preflight reports `ErrEndpointMigration` or its running probe is absent, or when a detached host's retained, non-retired `lastAttachDiagnostic.code` is `old-remote-binary` (evaluated with zero extra SSH dials), directing the operator to upgrade the selected remote installation (for example with `install.sh`) and restart any running hub on that host.
- **Basename `evener` prerequisite:** Remote deploys require the target executable's basename to be `evener` (`checkRunTarget` / `DeployRunTargetFor`), because `install.sh` and managed deployment always install the runtime as `evener`; custom-named binaries still work for Connect and standalone Restart when configured manually.

### Structured host failure diagnostics

The controller classifies every deploy, restart, and attach failure (both terminal `EventFailed` and retryable post-failure `EventState` attach errors) into a structured `HostDiagnostic` (`code`, concise `summary`, and bounded verbatim `detail`) persisted on `OperationResult` (including compacted dedup tombstones) and projected on `HostRow.lastAttachDiagnostic`. Both `HostRow.lastAttachError` and `OperationResult.message` retain the bounded verbatim failure text so existing clients that do not read `diagnostic` keep the actionable target, policy, and failure cause while updated clients render `diagnostic.summary` inline and fold `diagnostic.detail` behind **Technical details**.

Notable classification rules:

- Plan-time executable path mismatches map to `evener-path-mismatch` and tell the operator to update `evener_path` in Host Settings or stop the running hub.
- Controller on-disk binary drift (`sshconn.ErrControllerRestartRequired`, when the controller's own-executable deploy source changed digest against the startup launch digest or changed commit against `buildinfo.GitSHA`) maps to `controller-restart-required`.
- Pending-launch executable drift (`sshconn.ErrPendingLaunchDrift`) maps to `restart-failed`, separate from installer channel movement (`snapshot-channel-moved`).
- Dirty controller refusals (`sshconn.ErrControllerDirty`) identify the unverified selected deploy source while preserving the documented recovery paths (rebuilding from a clean checkout or using this controller's own executable for same-platform hosts).
- Unusable supplied artifacts (`sshconn.ErrDeployArtifactUnusable`) map to `deploy-failed` and direct the operator to `-deploy-binary`, separate from cross-platform own-executable refusals (`ErrOwnExecutableCannotServe`, `cross-platform-no-source`).
- Pre-endpoint, missing-probe, and unsupported-restart errors (`ErrEndpointMigration`, `PlanHandlerAbsentError`, `ErrLaunchContract`) map to `old-remote-binary` and direct the operator to upgrade the selected remote installation (for example with `install.sh`) and restart any running hub on that host.
- Newer remote protocols (`ErrHostProtocolNewer`) map to `protocol-newer` and direct the operator to update the controller.
- Present remote binaries that fail to execute during `launch-check` (for example missing execute permissions / exit 126) map to `preflight-failed` while preserving the existing attach refusal, reserving `old-remote-binary` for missing capabilities.
- Invalid host configuration (`ErrHostAddr`, `ErrRunTargetUnservable`), SSH authentication failures (`ssh-auth`), and unreachable SSH hosts (`ssh-unreachable`) direct the operator to update the host in Host Settings. Untrusted SSH host keys (`ssh-host-key`) direct the operator to verify the server key and update the controller account's SSH `known_hosts`.
- Unmatched `ErrSSHStart` command failures produce a concise step-naming summary while retaining the full exit status and stderr in `detail`.

`evener/host/operations` supports `latest: true` to return at most one newest matching record for a host, prioritizing genuinely in-flight (`pending` or `running`) operations over settled and historical `orphan-unverified` records and ranking settled records by the journal's monotonic terminal sequence (so a parent Restart that fails after an attach-first install wins over the higher-ID install record).

Web Settings -> Hosts (`HostSheet`, `DeployDialog`, `RestartDialog`, and remnant-repair dialogs — served to both browser clients and the iPhone app through the hub's hosted web workspace) renders the concise summary inline and folds `detail` behind a collapsed **Technical details** disclosure, including retryable Connect SSH refusals whose failure settled without recording a row attach diagnostic and `handler-absent` deploy plans on older remote hubs. The disclosure is keyed by the failure's own content, so a replacement failure starts folded while re-rendering the same failure keeps the reader's expansion.

Web Settings -> Hosts reads the newest persisted operation via `evener/host/operations` with `latest: true` and `limit: 200` (matching the store's single-page maximum, so an older hub that ignores `latest` still returns a host's full 50-terminal retained window plus any live record on one page, which `latestOperationFromPage` ranks active-first and then by `updatedAt` with ID breaking ties), refreshing when opening a host, on connection recovery or attachment change, and after Connect settles while preserving locally tracked in-flight operations.

Client-side `normalizeHostDiagnostic` and `resolveAttachDiagnostic` in `@evener/appwire-client` strip recognized transport wrappers and embedded exit-status/stderr tails from legacy or unannotated raw errors without splitting meaningful colons inside the cause, and keep fresh Connect failures visible over stale row diagnostics.

Unattended `Ensure` stops retry loops immediately and publishes the structured diagnostic on `HostRow` for unretryable drift classes including `ErrControllerRestartRequired` (`controller-restart-required`) and `ErrEndpointMigration` (`old-remote-binary`, including an older remote binary exiting with unsupported `endpoint --json` arguments). Explicit `Connect` retries fresh after the operator resolves the drift. Each hub also shares one process-start instant across `/api/health`, `hub-endpoint.json`, `evener/hub/restart`, and `evener/host/running`.

### Provisioning a remote host

The Hosts settings section provisions a connected host from a portable bundle:
the controller's authored `providers.toml` entries with their default and globs,
stored credentials, remote marketplaces and plugins, personal `AGENTS.md`,
portable global `launch.toml` defaults, global `mcp.json` servers, and user
skills and commands. The plan joins that bundle with the host's secret-free
inventory, so every item shows whether the run would add or update it, is
already unchanged, conflicts, is skipped, or needs the operator. Start a plan
with Add & provision in the add-host dialog, Provision on the host sheet, or
Provision full config… from **Providers & credentials** settings.

Merging is additive by default. A conflicting item stays unselected until the
operator opts into overwrite, and a Google credential JSON document always
needs that explicit opt-in because it carries long-lived private material.
Host-local paths and directory marketplaces stay on the controller and are
reported as skipped rather than copied. Codex OAuth stays on the host: the plan
carries an `action-needed` sign-in row, and the host completes its own inline
device-code flow.

`evener/host/provision/run` writes a durable `hostops.KindProvision` operation
before any work starts and flushes a secret-free per-item report after each
category. Progress and the final report stay available through
`evener/host/operations` after a browser reconnect. Each host admits one
provisioning run at a time, and an open teardown remnant fences the host until
it is repaired. A host that does not advertise `FeatureSet.HostProvisionV1` (or
answers `CodeMethodNotFound` to `evener/host/provision/inspect`) returns an
empty plan with `remoteSupportsBundle: false` and a warning directing the
operator to deploy the latest build before provisioning.

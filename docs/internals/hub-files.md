# Files the hub reads and writes

Every file the hub (`evener hub`) owns or consults, with the code that names
each path. What a session writes inside its project bucket is a separate
inventory: [session files](session-files.md). The hub indexes those buckets
and performs archival, deletion and compression in them, but the files
belong to the sessions.

## Roots and knobs

The hub reads two roots, resolved independently:

- **Config root**, `$XDG_CONFIG_HOME/evener` or `~/.config/evener`
  ([`userdirs.ConfigRoot`](../../envvars/userdirs/userdirs.go)): the
  user-editable layer. `EVENER_LAUNCH_CONFIG_ROOT` repoints the launch
  configuration alone.
- **Hub state root**, `hub_state_root` in `hub.toml`, defaulting to
  `$XDG_STATE_HOME/evener` or `~/.local/state/evener`
  ([`DefaultHubStateRoot`](../../cmd/evener-hub/config.go)): the
machine-generated layer. Startup creates a missing default root with mode
`0700` (tightening an existing one) and takes `hub.lock` before serving; see
  [state and relocation](evener-hub-state.md) for permissions, storage
  checks, and how to move a root by hand.

Three further knobs name paths that do not follow `hub_state_root`:
`run_dir` (default `<state root>/run`), `state_glob` (default
`<state root>/projects/*`), and `past_index_db` (default
`<state root>/index.db`). With `run_dir` or `past_index_db` pointed
elsewhere, the run directory and the past index (with its search mirror)
live at those selected paths, not under the hub state root.

## Config root

| Path | What it is |
| --- | --- |
| `hub.toml` | The hub's configuration ([`Config`](../../cmd/evener-hub/config.go)): listener, public URL, state knobs, daemon and scheduling policy, `[[hosts]]` entries; read from the config root, or the path the `--config` flag names. The host-management surface rewrites it in place when hosts are added or edited; a rewrite is validated by the same decoder that reads it. |
| `hub.toml.pre-records` | The one-time copy of `hub.toml` kept when machine records moved out of its reserved sections into the host-operations store, so a bad import or a downgrade is recoverable by hand. |
| `hub.toml.stash.<16 hex>` | Recovery stashes of `hub.toml` that an older build's host-management writes left beside it, the suffix a digest of the receipt key. A host-operations compensation record names its stash, and only one beside the selected config path with a valid suffix is this hub's to restore. |
| `providers.toml` | Provider configuration, shared with sessions and the CLI — or the path `EVENER_PROVIDERS_CONFIG` names (present but empty means no user layer at all). When one stops loading, the hub leaves it in place and gives each spawned child a private copy of the last good content, under the same file name in a `retained-providers-*` directory beside it. |
| `credentials.toml` | Provider secrets, the sibling of `providers.toml` (or the path `EVENER_CREDENTIALS_CONFIG` names). |
| `launch.toml` | User-wide launch layer, forwarded to spawned sessions. The legacy per-project `<config root>/projects/<id>/launch.toml` applies only while no trusted `launch.local.toml` exists. |
| `projects/<id>/meta.toml` | Per-project trust record under the launch config root: the hashes that approve a project's launch layers and MCP configuration, written when a project is marked trusted. |
| `mcp.json` | User-level MCP servers. |
| `AGENTS.md` | User agent instructions, provisioned to hosts and read by sessions. |
| `skills/` | The user's own skills (`EVENER_NO_USER_SKILLS=1` omits them). |
| `commands/` | Evener-wide slash commands. |
| `plugins/` | The plugin store: installed plugins under `cache/` and `bundled/`, marketplace clones under `marketplaces/`, private areas (`publishing/`, `clone-locks/`, `managed-git-archive/`) the manager maintains, and the registries `installed_plugins.json` and `known_marketplaces.json`. See [plugins](plugins.md). |

## Hub state root

### Coordination

| Path | What it is |
| --- | --- |
| `hub.lock` | Whole-file `flock` proving single ownership of the root (plus an OFD write marker on Linux). Created `0600`; never copied to a new root. |
| `hub.sock` | The owner-verified Unix socket this machine's `evener` commands reach the hub at. When the state root cannot hold a socket, the root carries a symlink to it ([`hubendpoint`](../../internal/hubendpoint/socket.go)). |
| `hub-endpoint.json` | The published endpoint record (schema, boot ID, PID, listener). A record does not mean ready until a reader verifies the boot on the live socket; see [endpoints](evener-hub-endpoints.md). |
| `run/` | The rendezvous and daemon-log directory (`run_dir`). See below. |

### Durable

| Path | What it is |
| --- | --- |
| `auth-token` | The bearer token scripted clients use, written at startup. `evener hub` prints its path; treat it as a secret. |
| `browser-sessions.json` | Hashes of the secrets of each signed-in browser, paired device, and unused pairing link; without it they sign in again. See [device pairing](device-pairing.md). |
| `index.db` | The past index (`past_index_db`): archive decisions, favorites, pins, seen markers, peer identity, and the hub identity store. Its default path stays under the default state root even when `hub_state_root` moves elsewhere. Created `0600`; SQLite companions (`-wal`, `-shm`) take the database's mode. |
| `deletions/state.json` | The deletion fence: sessions and groups whose deletion is under way, so late writers and racing clients are refused rather than resurrecting deleted work. |
| `creations/state.json` | Durable `thread/start` idempotency: client-mutation outcomes and Turn 1 keys, so a retried create answers instead of creating twice. |
| `recovery/state.json` | Force-stop recovery authority: exit confirmations, ownership groups, and the process identity that proves an old owner's exit. Written with strict file and directory durability; an unsupported fsync is an error here, never a claim. |
| `live-sessions/state.json` | The live-set `resume_killed_sessions_on_boot` records; a boot with the knob off discards it. |
| `attached-hosts/state.json` | State for SSH-attached remote hubs (reconnection bookkeeping). |
| `keybindings/state.json` | Saved keybindings and their revision. |
| `transcript-display/state.json` | Saved transcript display preferences and their revision. |
| `hostops/operations.json` | The host-operations journal: the machine host records, and their tombstone pruning past `host_tombstone_retention`. With companions: `operations.json.custody-*.json`, `operations.json.quarantined-*` payloads, `operations.json.quarantine-epoch.json`, and a `operations.json.quarantine-intent.json` that must settle before a relocation copies anything. See [operations](evener-hub-operations.md). |
| `speech.json` | The persisted speech selection (provider and model for voice input). |
| `voice/journal.db` | The voice journal: voice-session bindings and speech delivery records, in a SQLite database the hub creates under `voice/`. |
| `schedules/*.toml` | One scheduled job per file (the filename minus `.toml` is the job ID), with a `state.json` beside them for run state. See the [schedules reference](../../internal/bundled/skills/operating-evener/references/schedules.md). |

### Derived

| Path | What it is |
| --- | --- |
| `index.db.session-search.db` | The rebuildable session-metadata FTS mirror, one per durable index filename. The hub can rebuild it on a later sweep. See [session search](session-search.md). |
| `search.db` | The message-search full-text index over transcripts. Rebuildable; both search files can contain private text. |
| `transcript-catchup.json` | The compression worker's saved cursor (`state_glob` scan position). Losing it costs a re-scan, nothing else. |

## Default state root (shared)

These resolve from the default state root —
[`userdirs.DefaultStateRoot`](../../envvars/userdirs/userdirs.go):
`$XDG_STATE_HOME/evener` or `~/.local/state/evener` — whatever
`hub_state_root` says, so they coincide with the hub state root only when
the hub uses the default one. The hub loads its registry there; a login kept
anywhere else is one the registry, the credential probe and any session
resolving this same root never see (a launch environment can repoint a
daemon's registry through `XDG_STATE_HOME`).

| Path | What it is |
| --- | --- |
| `auth/` | Provider OAuth records (`<instance>.json`, `github-copilot/`), read through the hub's registry for provider availability. Written by `evener openai login`, `evener github-copilot login`, the hub's own provider sign-in flow, and sessions ([session files](session-files.md)). |
| `mcp-oauth/` | The MCP OAuth credential store ([`mcpauth.DefaultStoreRoot`](../../agent/mcpauth/store.go)); an absolute `EVENER_MCP_OAUTH_STORE_ROOT` in the hub's own environment overrides it. The hub resolves the root, pins it outside the launch environment overlay, and passes it to sessions as `EVENER_MCP_OAUTH_STORE_ROOT`. |
| `catalog/` | The model catalog cache (`models.dev.json`, `models.dev.meta.json`), written by whichever process loads the provider registry, this hub included. |
| `acp-harnesses.toml`, `acp-harnesses-managed.toml` | The ACP harness registry and the manager's list of enabled harnesses, read and rewritten through the hub's harness admin surface. |
| `harnesses/`, `harness-options/`, `harness-diagnostics/` | Managed harness installations (`harnesses/<id>/`), the cached advertised options of harnesses (`harness-options/`), and their diagnostics (`harness-diagnostics/<id>.json`). |
| `endpoint-fingerprint.key` | The key behind the endpoint fingerprints the hub shows clients, kept with the auth records and published through a hard link so a second hub cannot silently replace the first's key. A sibling `.lock` guards its creation. |
| `memory/` | Personal memory. The hub does not write it; sessions do, through their memory tools ([session files](session-files.md)). |
| `projects/*` | The session buckets matched by `state_glob`: the hub indexes them, spawns their daemons, and performs archive, deletion, compression and scratch cleanup in them; the sessions own the files ([session files](session-files.md)). |

## Host files the hub consults

- **Google application-default credentials**, for Vertex-backed provider
  availability: `GOOGLE_APPLICATION_CREDENTIALS`, or
  `~/.config/gcloud/application_default_credentials.json`
  ([`llm/registry/instances.go`](../../llm/registry/instances.go)).
  Sessions authenticate through the same files
  ([session files](session-files.md)).
- **The controller account's OpenSSH configuration and `known_hosts**, for
  SSH-attached remote hubs: host trust and identity resolve the way the
  operator's `ssh_config` does.

## Opt-in recorders

Both recorders are off by default and sensitive. `hub-http.jsonl` lives under
the hub state root; `appwire-frames.jsonl` under the default state root, which
does not move with `hub_state_root`.

| Path | What it is |
| --- | --- |
| `hub-http.jsonl` | Requests to the hub's main mux, recorded by `EVENER_RECORD_HTTP` for fuzz-corpus harvesting. Voice and pairing paths are excluded. |
| `appwire-frames.jsonl` | Raw AppWire frames on the WebSocket transport, recorded by `EVENER_RECORD_APPWIRE` in any Evener process serving one (hub or session daemon). The hub's `--appwire-trace` flag separately records raw browser frames at a named path. |

## The run directory, `run/`

Owner-only (`0700`). Every hub-spawned daemon publishes and reclaims its own
entry; the hub watches the directory
([`rendezvous`](../../rendezvous/rendezvous.go)).

| Path | What it is |
| --- | --- |
| `<pid>.json` | One live daemon's rendezvous entry: PID, address, protocol, endpoint, session and workspace identity, and the bearer token the daemon minted at startup — its own credential; the hub strips `EVENER_HUB_TOKEN` from launch environments, so a hub-spawned daemon never inherits one (a directly launched daemon accepts a token from `EVENER_HUB_TOKEN`). Written atomically at startup, removed under a per-PID ownership lock at exit; stale cleanup leaves a replacement's entry alone. |
| `<pid>.lock` | The persistent per-PID flock inode guarding `<pid>.json`. Never garbage-collected: deleting a lock inode lets a concurrent opener take a second, non-mutual lock. The bound is the host's PID space. |
| `<pid>.sock` | The daemon's AppWire Unix socket, in `run/` when the directory can hold one; a path too long for a socket address or a filesystem without Unix sockets puts it in a private fallback directory instead (the rendezvous entry carries the address). The hub spawns every daemon with `--addr unix`, so session traffic stays on Unix sockets, off TCP. |
| `logs/daemon-<session-id>.log` | Where the hub redirects a spawned daemon's stdout and stderr. Sensitive; not reconstructed authority. |

## What moves and what stays

When relocating a hub state root by hand, the durable entries above are
preserved, coordination entries (`hub.lock`, `hub.sock`, `hub-endpoint.json`)
are recreated by the new owner, and everything that resolves independently
stays where it was: the three knobs above — with their companion files, so
`past_index_db` and its sidecars stay at the path they were given even when
it sits inside the old root — the config root, and the default-state-root
entries above. The full procedure, with the hostops custody rules, is
[local hub state and manual relocation](evener-hub-state.md).

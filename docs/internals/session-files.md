# Files a session reads and writes

Every file an Evener session owns or consults, with the code that names each
path. The [hub's files](hub-files.md) are a separate inventory. What reaches
a session through the environment (`EVENER_SCRATCH_DIR`,
`EVENER_APPS_DIR`, `EVENER_RUN_DIR`, and the rest) is in
[environment variables](../developing-evener/environment.md).

## The state directory

A session's durable files live under one state directory. A hub-spawned
daemon runs with `EVENER_STATE_DIR` set to its project's bucket,
`<state root>/projects/<project-id>`, where `<state root>` is
`$XDG_STATE_HOME/evener` or `~/.local/state/evener` and `<project-id>` is
the workspace identity the [`identifier`](../../identifier) package derives
from the workspace's canonical path. A one-shot `evener` run uses the same
bucket, or the directory given by `--state-dir`/`EVENER_STATE_DIR`; a launch
configuration can override a hub-spawned daemon's state directory the same
way, since the hub honors `EVENER_STATE_DIR` in the launch environment
([`resolveStateDirForProject`](../../cmd/evener-hub/spawn.go)). A
session with no state directory keeps its work dir under a private
per-process temporary root, so no path resolves against the process working
directory ([`SessionStateRoot`](../../agent/schema/session_layout.go)).

[`CanonicalStateDir`](../../agent/schema/session_layout.go) anchors a
relative state dir to the process working directory and resolves symlinked
components before the session records anything, so recorded paths stay
readable from a different working directory.

The authoritative path helpers live in
[`agent/schema/session_layout.go`](../../agent/schema/session_layout.go) and
the packages under `agent/internal`. Search for an existing helper there
before introducing a new file name.

## Layout

The tree shows the default bucket. A state-directory override moves the
whole layout except the entries whose rows below say they resolve
independently (project memory, managed worktree checkouts).

```text
<state dir>/
├── installation_id            per-project install identity (Codex metadata)
├── continuation/
│   └── local_scope_secret     OpenAI Responses continuation secret (0600)
├── html-apps.git/             published HTML displays (bare Git repository)
├── memory/                    project memory wiki
├── mutations/<session>.json   durable client-mutation journal
├── queues/<session>.json      steering-queue snapshot
├── tasks/<session>.json       task-list store
├── worktrees/<project-id>/
│   └── .meta/<encoded-name>.json  one record per managed worktree
└── sessions/
    ├── <id>.transcript.jsonl            the session body
    ├── <id>.transcript.jsonl.attention  delegate-attention checkpoint
    ├── <id>.meta.json                   session snapshot
    ├── <id>.meta.json.lock              cross-process meta lock
    ├── <id>.meta.json.deleted           deletion tombstone
    ├── <id>.api.jsonl                   provider API log
    ├── unattributed.api.jsonl          API calls with no session
    ├── <id>.log.jsonl                  session action log
    ├── <id>.livelock                   root process livelock
    ├── <id>.boot-generation            boot counter
    ├── <id>.transcript.jsonl.index-*/  shared transcript-index sidecars
    └── <id>/                           the session's work directory
        ├── jobs.jsonl
        ├── jobs/<job-id>.log[.meta.json[.pending]]
        ├── delegates.jsonl
        ├── acp.json                    ACP session journal (harness-owned sessions)
        ├── artifacts/
        ├── code_workspace/
        ├── worktrees/<delegate-id>/    delegate lanes (controller fallback)
        └── apps/                       HTML authoring (root sessions)
```

## Flat session files, `<state dir>/sessions/`

| Path | What it is |
| --- | --- |
| `<id>.transcript.jsonl` | The only authoritative session body: every turn as v2 JSONL, or a seekable zstd archive of the same bytes once the hub's compression worker converts it. The session appends; the hub replaces and restores. See [transcript archives](transcript-archive.md). |
| `<id>.transcript.jsonl.attention` | The delegate-attention checkpoint derived from the transcript. A transcript is removed before its checkpoint, so a reader writing a checkpoint in between finds the transcript gone. |
| `<id>.meta.json` | The session snapshot: identity, config and environment, and the launch system prompt a fork saves. The hub reads it to identify and label the session in its attention view. |
| `<id>.meta.json.lock` | Cross-process lock serializing meta writes; a hub fork holds both metadata writer locks while publishing a child. |
| `<id>.meta.json.deleted` | Tombstone marking a deleted session; it outlives the removal to fence late writers with `schema.ErrSessionDeleted`. |
| `<id>.api.jsonl` | Provider API log (request and response bodies) while API logging is on (`--api-log`, hub `api_log`). With logging off the file still exists and holds the per-session ownership lock that reserves the ID before persistence. Private; see [security](../security.md). |
| `unattributed.api.jsonl` | API calls this state directory saw with no session to attribute them to. |
| `<id>.log.jsonl` | The session's action log: naming, plugin changes, compaction strategy actions, and close, written through the shared `sessionlog` substrate. |
| `<id>.livelock` | A root session's process livelock. A held lock proves the owner live; a free one is no proof of death — an idle, resumable root holds none — so worktree sweeps corroborate through the owner probe, and a dead-looking report never authorizes reclamation on its own. |
| `<id>.boot-generation` | The boot counter, incremented and made durable once per daemon start before it serves any read, so clients holding an older generation replace rather than ignore history. |
| `.<id>.history-lock` | Hidden transcript-admission guard. It survives the deletion sweep; byte zero coordinates admission, byte one excludes re-creation through the sweep. |
| `.<id>.transcript.jsonl.restore-stage`, `.<id>.transcript.jsonl.idle-stage` | Private compression and restore stages. Never recovery sources. |
| `<id>.transcript.jsonl.index-<hash>/` | The transcript-index sidecar directory the daemon and the hub share; the name carries the binary's projection, so a daemon on an older build keeps its own. Rebuildable; a superseded sidecar is reclaimed after 30 idle days. |

## The work directory, `<state dir>/sessions/<id>/`

| Path | What it is |
| --- | --- |
| `jobs.jsonl` | The job journal: jobs, watches, output receipts and watch-send records. See [job control](job-control.md). |
| `jobs/<job-id>.log` | Retained job output, capped. The sibling `<job-id>.log.meta.json` is the validated metadata readers use; a `.pending` beside it is a batched metadata write in flight. |
| `delegates.jsonl` | The delegate journal, the lifecycle authority every reader of this session's delegate subtree folds. See [delegates](subagent-runtime-contracts.md). |
| `acp.json` | The ACP session journal of a session an external harness owns: harness identity, vendor session ID, and mutation receipts. It travels with the transcript and metadata; a hosted child can rebuild a lost journal, a root never adopts native history. |
| `acp-harness-failure.json` | The thread's harness failure diagnostic, saved beside `acp.json` and never inside it: a diagnostic write must never fault a healthy session. |
| `acp-vendor-group.json` | The harness worker's process-group record, for recovering processes running in the workspace. |
| `mcp-memory-audit.jsonl` | The MCP memory-mutation audit journal an ACP harness session appends through its MCP tools; it lives and expires with the session. See [ACP tool calls](acp-tools.md). |
| `artifacts/` | The per-delegation artifacts directory, created when this session is spawned as a delegate: where the delegate writes the files it reports. It lives with the delegation's own state, never under a `/tmp` scratch base. Distinct from the retained tool-output artifact store below. |
| `code_workspace/` | The Code Mode workspace store: `head.json`, generation records, and the `blobs/` content-addressed store it pins. |
| `worktrees/<delegate-id>/` | The controller's fallback isolation lanes: a worktree-isolated delegate runs in the descriptor's working directory — normally a checkout inside a managed worktree, wherever `worktree_dir` points — and only here when the descriptor names none. See [worktrees](../worktrees.md). |
| `apps/` | The HTML authoring directory of an interactive, project-bound root session, exported as `EVENER_APPS_DIR` and carried across workspace changes and restore. `display_html` publishes from here into the bucket's `html-apps.git`. See [HTML app storage](../product/html-app-storage.md). |

## Project-level files, `<state dir>/`

| Path | What it is |
| --- | --- |
| `installation_id` | Per-project installation identity, created once under a sibling `.lock`, sent as Codex client metadata. |
| `continuation/local_scope_secret` | The OpenAI Responses continuation local-scope secret (mode `0600`). Loaded when present, created only when missing: a move that preserves the file keeps the scope, and a missing or replaced secret invalidates continuation anchors. |
| `html-apps.git/` | Bare repository of published HTML displays, one create-only ref per display under `refs/evener/displays/<session>/<display>`, each a tree of `display.json` and `source.html`. See [HTML app storage](../product/html-app-storage.md). |
| `inline-prompts-*/` | A hub launch with an inline system prompt: `system-prompt.md` and `system-prompt-append.md` (mode `0600`), written at spawn. They stay after the launch RPC because the daemon reuses the resolved session config. |
| `memory/` | The project memory wiki (memory scope `project`), bound to the host's state root: `<state root>/projects/<project-id>/memory/`, which is this directory for a standard bucket and stays at the default root when `--state-dir` points elsewhere. Personal memory is host-wide, at `<state root>/memory/`. See [memory](../product/memory.md). |
| `mutations/<session>.json` | The durable client-mutation journal: queued input, steering, receipts and their outcomes. |
| `queues/<session>.json` | The steering-queue snapshot, removed when the queue is empty so "nothing pending" is absence, not noise. |
| `tasks/<session>.json` | The task-list store. |
| `worktrees/<project-id>/.meta/<encoded-name>.json` | One record per managed worktree; the sidecar name escapes `/` as `%2F` (a flat namespace, so legal branch names cannot collide with a directory). Records decide ownership. The checkout directories default to `<state root>/worktrees/<project-id>/` for a state directory inside a state root, else `<state dir>/worktrees/<project-id>/`. See [worktrees](../worktrees.md). |

## Outside the state directory

| Path | What it is |
| --- | --- |
| `<tmp>/evener-<uid>/scratch/<root-id>/<id>/` | The session's private scratch (`EVENER_SCRATCH_DIR`, mode `0700`), including `uploads/` (materialized attachments) and the `.evener-session.lock` lease. |
| `<base>/evener-<uid>/tmp/<id>` | The session temp directory (`TMPDIR`, mode `1777`), including the private `.evener-cache/` redirected tool caches. |
| `evener-artifacts-pid-<pid>-<suffix>/` | The retained tool-output artifact store (`artifact:` refs), created under the process temp directory, else the user cache directory. Mode `0700`, files `0600`; closed at root shutdown; creation reclaims stores whose owner PID is dead. |
| `<state root>/memory/` | Personal memory, read and written through the memory tools like project memory. |
| `<caller-chosen path>` | The ATIF v1.7 trajectory export `--export-atif` writes when the session closes. It lives wherever the caller pointed it, outside every Evener root, so hub deletion leaves it in place. |

## Host files a session consults

A session reads, and sometimes rewrites, files it does not own:

- **Config root** (`$XDG_CONFIG_HOME/evener`): `providers.toml` and
  `credentials.toml` (provider config and secrets), `launch.toml` (user
  launch layer), `mcp.json` (user MCP servers), `AGENTS.md` (user agent
  instructions), `skills/`, the home skills at `~/.agents/skills`,
  `commands/`, and the `plugins/` store. The hub's own use of these files is
  in [hub files](hub-files.md).
- **State root**: `auth/<instance>.json` OAuth records (refreshed by the
  session's provider stack), `mcp-oauth/` (MCP server credentials, written
  through MCP tools — the hub-carried root for a hub-spawned session, the
  default state root otherwise, and `<state-dir>/mcp-oauth/` for a
  standalone `--state-dir` run), `catalog/models.dev.json` and
  `models.dev.meta.json` (model catalog cache, refreshed by whichever
  process loads the registry).
- **Workspace**: `AGENTS.md` (and the per-profile alternates such as
  `CLAUDE.md`, `GEMINI.md`, `.codex/instructions.md`), the trusted
  `.evener/launch.toml` and `.evener/launch.local.toml` layers,
  `.evener/mcp.json` (discovery reads its bytes to check content approval;
  the layer loads once approved), `.evener/commands/`,
  `.agents/skills/` and `skills/`.
- **Google application-default credentials**:
  `GOOGLE_APPLICATION_CREDENTIALS`, or
  `~/.config/gcloud/application_default_credentials.json`, which Vertex-backed
  models authenticate through. The hub consults the same files; see
  [hub files](hub-files.md).

Every enabled sandbox mode denies the session's commands the state root's
credential paths (`auth-token`, `browser-sessions.json`,
`endpoint-fingerprint.key`, `hub.sock`, `auth/`, `run/`, `mcp-oauth/`) and
the provider credential files. The default mode is off, which is no sandbox
at all: commands run with the user's access and nothing is masked. See
[sandboxing](../sandboxing.md) and [security](../security.md).

## Lifetimes

[`SessionArtifactSuffixes`](../../agent/schema/session_layout.go) names the
flat files a session owns: meta, meta lock, transcript, attention
checkpoint, API log, action log, and livelock. A normal close preserves all
of them for resume — only the work directory of a session with no state
directory is removed at close, since nothing there can be resumed. The
suffix set's removal caller is branch rollback, which discards an
unpublished fork child. The hub's deletion sweep removes more — every
`<id>.`-prefixed flat file under `sessions/` (the boot counter included),
then the work directory, the transcript-index sidecars, the per-session
`mutations/`, `queues/` and `tasks/` stores, and the run-directory entries.
The tombstone outlives the removal, and the hidden `.<id>.history-lock`
survives the sweep. The hub owns deletion, archiving and compression of
these files; see [hub files](hub-files.md) and
[transcript archives](transcript-archive.md). Scratch and the session temp
directory follow the rules in
[environment variables](../developing-evener/environment.md); worktree lanes
follow [worktrees](../worktrees.md).

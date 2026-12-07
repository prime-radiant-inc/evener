# An ACP harness can read and steer its Evener surfaces: notes, links, tasks, memory

Deliverable 1 of 2. Jesse's rulings for v1: the same review pipeline as the predecessor project; a hard ceiling of 2,600 added production Go lines for this deliverable (the second deliverable, general delegation, is its own design at `2026-12-07-acp-general-delegation-design.md`, its own ceiling, and converges against this one's landed base); memory is full read AND write on BOTH project and personal scopes. Revision 3 after VEGA/DENEB rounds 1-2; the accepted-findings ledger follows the source map.

## Decision and user experience

Give an opted-in ACP conversation one session-supplied stdio MCP server, named **evener**, exposing the surfaces a native Evener session already owns: the session whiteboards, the session link list, the session task list, and project and personal memory. A hosted agent such as Codex calls `notes_read`, `urls_add`, `task_list` or `memory_search` and gets the native contracts. The hub UI can see what changed: opted-in threads advertise their notes, links and tasks the way native threads already do.

Ten tools, native names, native contracts, with the deltas named rather than glossed:

| Group | Tools | Contract |
|---|---|---|
| Notes | `notes_read`, `notes_agent_set` | `notes_read` returns the human whiteboard, the agent whiteboard, and the full URL list with entry IDs (the native contract; no `urls_list` exists or is needed). `notes_agent_set` writes the agent whiteboard. The human whiteboard is read-only for the harness, exactly as for the native model; the hub's own `notes/human/set` stays the human's path. |
| Links | `urls_add`, `urls_remove` | Native contracts. `addedBy` records the actor role `agent` (native parity, not a session ID). Real refusals: unknown URL id, invalid or out-of-scope URL, label over 280 characters. |
| Tasks | `task_list` | Bare call lists the same session task list the hub renders; `add` and `update` steer it. Native refusals apply: unknown task id, a second `in_progress`, empty update. Completion and next-task information the native session delivers through steering is returned inline in the tool output. |
| Memory | `memory_read`, `memory_write`, `memory_edit`, `memory_search`, `memory_delete` | Both scopes, project and personal, read and write (Jesse's ruling). Same state root, page format, `MEMORY.md` write refusal, and scope resolution as native. `memory_read` over MCP is text-only: no `vision_prompt`, no image or PDF input (that path needs the native vision client the worker does not have). |

**Keyed admission is not applied to surface mutations.** The native tools have none, the stores are shared-file, and no atomic commit spans an external memory page and a per-session receipt journal. Instead the retry contract is honest and per-tool, and the relay never retries on its own:

* Idempotent under a lost reply and retry: `notes_agent_set`, `urls_add`, `memory_write`, `memory_delete`.
* Not idempotent: `task_list` with `add` appends duplicate tasks with new IDs; `task_list` with `update` notes appends duplicate note lines; `urls_remove` fails with an unknown-id error after a lost success reply; `memory_edit` fails when `old_string` was already replaced, and can double-edit when `new_string` contains `old_string`.
* Recovery contract: after an uncertain transport reply, the caller reads state first (`task_list({})`, `notes_read`, `memory_read`) and only then decides to re-apply.

## Where the tools run

The worker implements the tools directly over the session's on-disk state — `meta.json` whiteboards and URL list, the file-backed task store (`agent/task`), and the memory page format — using format primitives extracted from the `*agent.Session`-coupled implementations into shared headless helpers. The native session keeps its wrappers over the same helpers; nothing is implemented twice, and native behavior is unchanged.

* **Whiteboards and URLs.** All `meta.json` read-modify-writes inside the worker go through a new atomic `UpdateMeta` seam on `acpbridge.Store`, so turn start/settle (`recordTitleFallback`, `settleMeta`) and the surface tools share one lock instead of racing.
* **Tasks.** The worker holds the same file-backed task store the native session uses, and seeds the hub's task publication so `evener/tasks/list` answers on a live ACP thread: seeding establishes the `TaskStore` epoch and revision through a dedicated `Server` method so `EventTaskUpdated` pushes are accepted. No synthetic `EventSessionStart` or `thread/started` frame is emitted.
* **Memory binding.** `serveACP` persists `MemoryProjectID` in `SessionMeta.Config` (the field the native config snapshot defines); `MemoryStateRoot` is never persisted — it resolves at launch and resume from `userdirs.DefaultStateRoot()`, exactly as the native command does.
* **Human-note mutation persistence.** The hub's `notes/human/set` and `urls/remove` on an ACP root commit to the native client-mutation snapshot at `<stateDir>/mutations/<sessionID>.json`, with `MutationProjectionReflected` and **no** `PendingSteering` (the ACP worker has no native steering loop to consume it). Both mutation-status readers merge the two stores: the live worker's `evener/mutation/status` and the archived hub reader join `acp.json` receipts with `mutations/<sessionID>.json` instead of the archive path's current acp.json-only behavior.

## The helper and its grant

The worker supplies one server descriptor on `session/new` and on an explicitly supported `session/resume`, using the protocol's `mcpServers` field (present in the pinned SDK's session-setup types). The harness launches an absolute Evener helper executable and speaks MCP on its stdin/stdout. The helper relays bounded, typed calls over a private Unix socket to its issuing worker. It never calls the hub API, never shells out, never opens a listener, and never receives the hub bearer, provider credentials or a second app-server identity. The helper is disposable and stateless. The 2026-12-02 grant rules carry over verbatim: one unguessable grant per live binding, passed only in the descriptor environment, bound to thread, host, boot and policy, owner derived by the worker, invalidated on failed setup, replacement or shutdown.

The reused spine is the R2 slice at `recovered/acp-r2-owner-read` (02cad911de): `internal/reviewmcp/relay.go` and `stdio.go` (118 lines) plus its integration shape. The slice's gross 353 added lines are counted in the budget; the owner-read service itself belongs to the delegation deliverable.

**Mutating tools require a committed binding and a live parent prompt.** A helper whose parent is idle cannot mutate anything. Read tools require the binding. The parent harness's own approval flow for MCP tool calls (Codex's request-permission path, for example) is its ordinary flow: it reaches the human through the existing root-only `evener/acp/permission/resolve` surface like the harness's other permission requests; Evener's tools add no second approval layer.

## Opt-in configuration

**Default off, per profile.** A dedicated overlay table in manual `acp-harnesses.toml` — `[mcp.<harness-id>]` with `tools = true` and ceiling overrides — attaches MCP policy to a resolved profile without replacing its `command`, `binDir` or `acpinstall.LaunchBlocked` check. It never shadows a Settings-managed install (a matching `[[harness]]` entry would: the loader drops the managed row, loses the private bin directory, and skips the managed-install launch gate — so that route is forbidden by design). Settings-managed harnesses opt in through the same overlay table; the managed file schema is not extended.

The `[mcp.<id>]` block is decoded lazily (`toml.Primitive`) per profile: a malformed block fails isolated — that profile gets no descriptor and no MCP behavior — and never fails the whole registry or sibling profiles.

* `session/new` with an invalid block: the plain text session launches normally, no descriptor.
* Resume of a previously opted-in root after the block is revoked or becomes invalid: every MCP tool is refused for that root (its own surfaces stay visible in the hub UI like any thread's); no previously started thread gains or keeps tools merely because it is restored.
* Opting in on Pi (which stores but does not forward session servers on this pin) suppresses the descriptor without touching Pi's text sessions.

## Memory is a trust decision already made

The design implements Jesse's full read/write ruling and names what it exposes. Personal memory is not passive storage: every native Evener session — including unsandboxed and Manager sessions in any project — auto-loads the personal index with its recorded `when:` triggers and treats it as standing guidance. The concrete risks a prompt-injected foreign session can realize on the personal scope are: (1) cross-project persistent prompt injection — planting `when:`-triggered directives that load into future privileged native sessions; (2) irreversible destruction of the knowledge base via `memory_delete`; (3) exfiltrating personal pages into the harness's own vendor cloud through read access.

Compensating controls, all owned by this design:

* Default-off per profile; mutations gated on a live parent prompt.
* Native-parity `by:` frontmatter stamping on every write and edit of a stampable `.md` page.
* Because native stamping skips non-`.md` files and flow-mapping frontmatter, a worker-owned durable audit covers **all three** memory mutations — `memory_write`, `memory_edit`, `memory_delete` — as an append-only JSONL beside the session state (`<sessionDir>/mcp-memory-audit.jsonl`: time, acting session ID, operation, scope, page path, outcome). The audit record is the attribution of record; transcript presence proves nothing (vendor-emitted tool notifications are neither faithful nor complete).
* `memory_read` over MCP is text-only; media and vision inputs are refused.

## Server and hub wiring (owned by this design)

* Opted-in roots (live and saved) register the handlers the surfaces need: `notes/human/set`, `urls/remove`, `evener/tasks/list`, plus the notes/urls/task update events; `Features.Tasks` and `SharedNotes` advertise true on opted-in live threads, and the four hub sites that project saved ACP capabilities (`requireArchiveResume`, the list path, and the two relay paths) preserve `SharedNotes: true` for roots whose persisted opt-in marker says so.
* The persisted opt-in marker is a nonsecret `MCPToolsEnabled` flag in `SessionMeta`, so archived threads advertise their surfaces without reading `acp.json` during roster sweeps.
* `evener/mutation/status` merges receipts from `acp.json` and `mutations/<sessionID>.json`, live and archived.

## Qualification

| Side | Evidence bar |
|---|---|
| MCP caller (parent harness) | Codex ACP 2.12.1 first (pinned upstream stdio MCP invocation test); OpenCode 1.19.6 and Claude Agent ACP 0.113.0 are **unqualified until an actual tool call succeeds through the helper**; Pi 0.0.35 stores but does not forward session servers on this pin (unsupported as a caller, text untouched); Antigravity behind interactive sign-in. |
| Surfaces | Every tool called at least once through a real ACP subprocess and helper with scripted providers: the four read operations (`notes_read`, bare `task_list`, `memory_read`, `memory_search`), each mutation under its retry behavior with the per-tool matrix observed, and the real refusals (unknown URL id, bad label, MEMORY.md write, unknown task id, second `in_progress`, empty update, memory_read media refusal). |

No live accounts are charged for qualification beyond the existing scripted and loopback routes; any live route needs its own opt-in.

## Complexity and budget against the 2,600-line ceiling

Gross added production Go lines against `main` at bdb27f3667, counting the reused R2 spine (353 gross, measured: 118 helper lines plus its integration):

| Area | Target lines |
|---|---|
| Helper executable, MCP server loop, ten typed schemas, relay (includes the 118-line spine; its 147 integration lines count here) | 550 |
| Per-binding grant lifecycle, descriptor plumbing, `[mcp.<id>]` overlay with lazy decode | 350 |
| Surface format primitives extracted to headless helpers, plus the ten tool implementations in the worker | 900 |
| Server and hub wiring: handler registration, capability advertisement, task seeding, mutation-status merge, `UpdateMeta` seam, `MemoryProjectID` binding, opt-in marker | 500 |
| Memory audit, typed refusals, bounds, config | 250 |
| **Total** | **2,550** (50 reserve) |

Qualification fixtures are `*_test.go` and count zero. If estimates move past the ceiling at any staging boundary, the plan stops and brings Jesse the measured shortfall and the trim menu rather than absorbing scope.

**The full predecessor pipeline applies, named:** (1) a fresh independent Neon Max approves the implementation plan before the first production edit; (2) a fresh GLM 5.3 controller drives fresh DeepSeek 4.1 implementers, with controller-verified independent RED reruns before every GREEN; (3) each implementation task gets an independent per-task review; (4) a fresh independent Neon Max reviews the integrated tip before it is presented to Jesse. Staging discipline throughout: red-first per target, measured totals at every boundary, stop early with the measured shortfall.

## Evidence required before calling this built

1. **Real caller.** Through a real ACP subprocess and spawned helper with scripted providers: every tool called and answered; the retry matrix observed per tool (lost reply, re-apply for the idempotent set; duplicate-task and failed-edit behavior for the rest, with the read-first recovery demonstrated); the human's Codex MCP approval path exercised **to allow**, not only reject, through `evener/acp/permission/resolve`.
2. **Persistence and visibility.** Notes, links and tasks round-trip between the helper and the hub UI on an opted-in ACP thread, live and after restart; the human whiteboard edits through the hub and renders on the phone; `evener/mutation/status` shows the merged receipts live and archived; the `UpdateMeta` seam proven against concurrent turn settle.
3. **Boundaries.** Grant scope (no cross-thread use); the helper grant distinguished from hub bearer and provider secrets in every leak check (argv, environment, output, journal); memory writes stamped `by:` on stampable pages and **all three** memory mutations audited in the JSONL record; live-prompt gate refusing mutations on an idle parent; `[mcp.<id>]` malformed, revoked, and absent tested on `session/new` and on resume; Pi descriptor suppression verified with its text sessions untouched.
4. **No regression.** Plain ACP hosting including Pi unchanged; native parents unchanged; native surface behavior byte-identical through the extracted helpers (native suites green); no previously started thread gains tools merely because it is restored.

## Source map for reviewers

* Bridge and worker: `cmd/evener/serve_acp.go`, `internal/acpclient/session.go`, `internal/acpprofile/profile.go`, `internal/acpprofile/managed.go` (overlay must not shadow managed rows), `cmd/evener-hub/spawn.go` (`acpOwnerEnvironment`).
* Helper spine: `recovered/acp-r2-owner-read` at 02cad911de (`internal/reviewmcp/relay.go`, `internal/reviewmcp/stdio.go`).
* Surfaces: `agent/session_tools_notes.go`, `agent/session_notes.go`, `agent/session_notes_mutations.go`, `agent/task/task_store.go`, `agent/session_memory.go`, `agent/session_tools_memory.go` (`by:` stamping skips non-`.md` and flow mappings), `agent/session_client_mutation_persist.go` (`mutations/<sessionID>.json`), `appwire/protocol.go` (`notes/human/set`, `urls/remove`, `evener/tasks/list`).
* Wiring sites: `server/appwire_read_handlers.go`, `server/appwire_task_projection.go`, `server/appwire_record_events.go`, `cmd/evener-hub/app_mutation_status.go`, `cmd/evener-hub/acp_archive.go`.
* Posture: `docs/product/acp-harnesses.md`, `docs/product/session-activity.md`.

## Accepted-findings ledger (rounds 1-2: VEGA 27 across both rounds, DENEB 20; points to VEGA each round, none disqualified)

Round 1 (25 accepted, revision 2): native-child exclusion; topology; fail-closed child permissions; report capture; enforceable budgets; honest catalog; injection vector named; hub wiring; spine preserved and counted; qualification aligned; pipeline gates; config schema; source map.

Round 2, carried into this split (15 accepted): settings-managed opt-in must not shadow (overlay table); no rail rows for subagents (applies to the delegation design); `validateOutcome` conformance (delegation design); mutation persistence path (`mutations/<sessionID>.json`) and status merge; `UpdateMeta` seam; `MemoryProjectID` only in config, state root resolved fresh; invalid config fail-isolation via `toml.Primitive`; per-tool retry matrix; live-prompt gate; audit for all three memory mutations; tool counts corrected (ten surface tools); spine measured at 353 gross; pipeline gates named; task seeding via a dedicated Server method; evidence bar extended (Codex allow-path, media refusal, revoked-config behavior).

Round 2 items that moved wholly to the delegation design: child env union construction, observed-activity caps, report two-bound fix, outcome mapping, disposition and delivery acknowledgment, child residency and `not_resumable`, child reaping, Agents-view visibility, `JobTreeRootSessionID`, child archive `thread/resume` refusal, `SharedNotes` preservation sites (shared: the marker this design defines).

# An ACP harness can use Evener's surfaces: notes, links, tasks, memory, and delegates

Revision 2 after the VEGA/DENEB adversarial round. Every change from revision 1 addresses an accepted reviewer finding; the accepted-findings ledger follows the source map.

## Decision and user experience

Give an opted-in ACP conversation one session-supplied stdio MCP server, named **evener**, exposing the surfaces a native Evener session already owns: the session whiteboards, the session link list, the session task list, project and personal memory, and general delegation. A hosted agent such as Codex calls `notes_read`, `urls_add`, `task_list`, `memory_search` or `delegate_start` and gets the native contracts.

Delegation is general: any ACP session can start a hosted child on any allowlisted **foreign ACP** harness with an arbitrary task brief. Reviewing the parent's work is one preset brief. The parent gets a stable child identity and a receipt per run, reads the child's settled report, sends exactly one follow-up while the child can still take it, or stops it.

**v1 child boundary.** Children are foreign ACP harnesses only. The native `evener` harness is not a v1 child: it would require the hub-to-worker provider and credential handoff the predecessor plan budgeted separately (Task 4/7, 240+ lines) plus native attempt metering, none of which v1's ceiling covers. The hub lists `evener` alongside ACP profiles; the v1 allowlist excludes it, and that exclusion is flagged to Jesse as a ruling narrowing, not hidden in a detail.

**Visibility.** Children are real hosted threads under the parent's root: nested rail rows and Agents-view entries, human Stop available, first-class transcripts openable directly as threads. v1 defers only the in-view parent-to-child drill-in projection (`appDescendants`); a child thread opens from the rail like any thread. The human whiteboard stays human-owned in the hub UI exactly as today.

Out of scope for v1: native `evener` children (above), cross-host children, recursive delegation (a child never receives an MCP descriptor), a general agent-control API over MCP, vendor-subagent import, synchronous parent wake, parent-to-child transcript drill-in, and any tool the native harness does not already have.

## Topology: where children and surfaces actually live

* **Child process model.** Children are in-process `acpclient.Session` instances owned by the parent's detached worker, launched through the same `session/new` path and launch admission as any hosted thread. No second `evener serve` process per child.
* **Lineage.** Child `SessionMeta` is written with `IsSubagent: true` and `ParentSessionID` set to the parent's ACP root ID, so the hub tree and rail nest children under the parent rather than surfacing them as siblings. All `meta.json` read-modify-writes inside the worker go through one lock.
* **Environment.** The hub passes the parent worker the union of the parent profile's environment plus the allowlisted child profiles' declared env entries (child harnesses still receive only their own profile's env); the parent vendor keeps its separately filtered environment, unchanged.
* **Reaping.** Every child records its own vendor-group claim (`acp-vendor-group.json` under the child's session ID); the hub's departed-session reap and the parent's restart recovery reap child groups exactly as parent groups are reaped today.
* **Surfaces.** The worker implements the surface tools directly over the session's on-disk state — `meta.json` whiteboards and URL list, the file-backed task store (`agent/task`), and the memory page format — using format primitives extracted from the `*agent.Session`-coupled implementations into shared headless helpers. The native session keeps its own wrappers over the same helpers; nothing is implemented twice, and the native path is unchanged in behavior.

## Path of one delegated run

```mermaid
sequenceDiagram
    participant P as Hosted parent harness
    participant H as Thread-bound stdio MCP helper
    participant W as Detached ACP worker
    participant C as In-process child acpclient session
    P->>H: delegate_start(harness, name, brief, request_id)
    H->>W: relay over the binding grant, live parent prompt
    W->>W: Keyed admission: child meta + run receipt before launch
    W->>C: session/new with the brief; child runs on its own harness
    W-->>P: Child and run receipt (via helper)
    C->>C: Trailing assistant text captured at settle, bounded
    P->>H: delegate_read(run) after reconnect
    H->>W: Resolve this owner's recorded generation
    W-->>P: Same immutable report and thread ref
```

**ACP boundary.** The worker supplies one server descriptor on `session/new` and on an explicitly supported `session/resume`, using the protocol's `mcpServers` field. The harness launches an absolute Evener helper executable and speaks MCP on its stdin/stdout. The helper relays bounded, typed calls over a private Unix socket to its issuing worker. It never calls the hub API, never shells out, never opens a listener, and never receives the hub bearer, provider credentials or a second app-server identity. The helper is disposable and stateless. The 2026-12-02 grant rules carry over verbatim: one unguessable grant per live binding, passed only in the descriptor environment, bound to thread, host, boot and policy, owner derived by the worker, invalidated on failed setup, replacement or shutdown. Child `session/new` calls always carry `McpServers: []`: no recursive delegation and no child MCP surface.

**Tool-call approval on the parent.** The parent harness's own approval flow for MCP tool calls (Codex's request-permission path, for example) is its ordinary flow: it reaches the human through the existing root-only `evener/acp/permission/resolve` surface exactly like the harness's other permission requests. Evener's own tools never add a second approval layer.

**Child permission requests are fail-closed.** A child ACP session's `session/request_permission` never blocks on a human: the worker auto-cancels it immediately and records a bounded observation in the child's transcript. The root permission surface stays root-only. Child profiles that must execute tools therefore need non-interactive harness modes configured by the operator; the design adds no child approval UI.

## Tool catalog

Names and contracts mirror the native tools; the intentional deltas are named rather than glossed.

| Group | Tools | Contract |
|---|---|---|
| Notes | `notes_read`, `notes_agent_set` | `notes_read` returns the human whiteboard, the agent whiteboard, **and the full URL list with entry IDs** (the native contract; no `urls_list` exists or is needed). `notes_agent_set` writes the agent whiteboard. The human whiteboard is read-only for the harness, exactly as for the native model. |
| Links | `urls_add`, `urls_remove` | Native contracts. `addedBy` records the actor role `agent` (native parity, not a session ID). Real refusals: unknown URL id, invalid or out-of-scope URL, label over 280 characters. |
| Tasks | `task_list` | Bare call lists the same session task list the hub renders; `add` and `update` steer it. Native refusals apply: unknown task id, a second `in_progress`, empty update. Completion and next-task information the native session delivers through steering is returned inline in the tool output instead. |
| Memory | `memory_read`, `memory_write`, `memory_edit`, `memory_search`, `memory_delete` | Both scopes, project and personal, read and write (Jesse's v1 ruling). Same state root, page format, `MEMORY.md` write refusal, and scope resolution as native. `memory_read` over MCP is text-only: no `vision_prompt`, no image or PDF input (that path needs the native vision client the worker does not have). Every mutation stamps the page's YAML frontmatter `by:` with the acting session ID, exactly as native. |
| Delegation | `delegate_start`, `delegate_send`, `delegate_read`, `delegate_stop` | New tools, not native names (the native `delegate`/`delegate_send` pair has different semantics); the quartet's contracts follow. |

**Keyed admission is scoped to delegation.** `delegate_start`, `delegate_send` and `delegate_stop` take `request_id` and get the full 2026-12-02 keyed-admission contract: durable journal, lookup of an accepted `(operation, key, canonical parameters)` before capacity and lifecycle checks, replay returns the original receipt, conflicting reuse is refused. The surface mutations do **not** get keyed admission: the native tools have none, the stores are shared-file, and no atomic commit spans an external memory page and a per-session receipt journal. A retried surface mutation may re-apply, exactly as a retried native call would; the tool outputs carry the result so a caller can notice.

## General delegation

The 2026-12-02 receipts, stop fence and crash recovery carry over in shape. What changes or becomes explicit:

* **Child backend.** A child is a hosted ACP thread on an allowlisted foreign harness, chosen by `delegate_start`'s `harness` argument. Ceilings: two concurrent children, four lifetime children per parent, one initial prompt plus one follow-up per child.
* **Report capture.** The report is the child prompt's trailing assistant text after the last tool-call round — falling back to all assistant text in the prompt when there is no trailing segment — assembled from the observed `AgentMessageChunk` stream at settle, bounded to 32 KiB with an explicit truncation flag. Oversized packets page through `delegate_read` with an opaque run-bound cursor, per 2026-12-02. Foreign harnesses have no structured result; the report is text, and nothing else is claimed.
* **Outcome mapping.** `TerminalPrepared` is written before `RunFinished`. The mapping from prompt results to delegate outcomes is fixed and explicit: `end_turn` → `completed`; `max_tokens` or `max_turn_requests` → `exhausted`; `refusal` → `failed` with the refusal reason; authentication-required → `failed` (auth); abrupt exit or item-limit overflow → `failed` (unavailable) with the uncertainty recorded, never upgraded; deadline cancel → `cancelled` (deadline); stop fence → `stopped`.
* **Cancellation and lifetime.** Parent turn interrupt and run deadline send `child.Cancel` with the existing 5-second grace first, escalating to `child.Close` only on refusal; an escalated close on a harness that cannot `session/resume` closes that child's resumability honestly. The child subprocess stays resident while the parent worker is up. After a worker restart or child exit, `delegate_send` is admitted only when the child harness advertises `sessionCapabilities.resume`; otherwise it returns the typed `not_resumable` refusal, while settled reports stay readable.
* **Child admission.** The worker runs the same launch admission the hub runs for a hosted thread: `admitACPLaunch` parity against host/repo/project `launch.toml` (a child is refused when any layer mandates a native sandbox, since the bridge provides none) plus `acpinstall.LaunchBlocked` for managed installs. The child's `cwd` is the parent's canonical workspace root; `AdditionalDirectories` is empty.
* **No child sandbox exists.** A foreign child runs as the host OS user with the confinement `docs/product/acp-harnesses.md` documents for every ACP thread: none. The design refuses children that would violate a configured sandbox and binds the workspace root, and states the truth: a child can read what the host user can read. This matches the parent harness's own posture; it is not a new exposure introduced by delegation.
* **Reviewer preset.** A reviewer is `delegate_start` with the review brief preset; nothing about it is special-cased.

## Who opts in, and what memory exposure means

**Default off, per profile, in manual `acp-harnesses.toml`.** A `[[harness]]` entry gains an optional `[harness.mcp]` table: `tools = true`, `children = ["codex", "claude", ...]` (the allowlist; `evener` is rejected), and ceiling overrides within the fixed caps. Settings-managed installs opt in by adding a matching manual entry; the managed file schema is not extended in v1. Policy is pinned at thread creation; resume refreshes the binding; a root created without an opt-in never receives a descriptor; opting in on Pi (which stores but does not forward session servers on this pin) suppresses the descriptor without touching its text sessions. An invalid `[harness.mcp]` block disables **all MCP mutations and delegation** for that profile's roots on resume; reads of already-settled reports stay available like saved history. Every mutating tool requires a committed binding **and** a live parent prompt; a helper whose parent is idle cannot mutate anything.

**Memory is a trust decision already made: full read/write on both scopes.** The design implements Jesse's ruling and names what it exposes. Personal memory is not passive storage: every native Evener session — including unsandboxed and Manager sessions in any project — auto-loads the personal index with its recorded `when:` triggers and treats it as standing guidance. So the concrete risks a prompt-injected foreign session can realize through `memory_write`/`memory_edit`/`memory_delete` on the personal scope are: (1) cross-project persistent prompt injection — planting `when:`-triggered directives that load into future privileged native sessions; (2) irreversible destruction of the knowledge base via `memory_delete`; (3) using read access to exfiltrate personal pages into the harness's own vendor cloud. Compensating controls: default-off per profile, the live-prompt gate, native-parity `by:` frontmatter stamping on every write and edit, and a worker-owned durable audit record for every `memory_delete`. The attribution evidence must prove the frontmatter stamp and the delete audit, not transcript presence: vendor-emitted tool notifications are neither faithful nor complete.

**Spending.** A foreign child spends its own harness authentication (a Codex child uses the Codex login). Evener's ceilings are therefore the ones the worker can actually enforce: the two-minute wall-clock deadline per run, the one-plus-one prompt rule, the two-children/four-lifetime caps, and an observed-activity cap on ACP tool calls per prompt enforced by worker-side cancel. Internal vendor model turns are bounded by the deadline and the observed caps, not by model-turn counts — the ACP protocol has no turn-limit field, and any design that claimed one would be unenforceable. No harness is ineligible for lacking a field that does not exist; a harness is ineligible when the worker cannot enforce the deadline or observe activity on it.

## Server and hub wiring (owned by this design)

* Opted-in roots (live and saved) register the session activity, delegate-list and stop handlers, `notes/human/set`, `urls/remove` and `evener/tasks/list` — the reads and human mutations the hub UI needs to render what the tools change. `Features.Tasks` and `SharedNotes` advertise true on opted-in threads, live and archived.
* Task publication is seeded for ACP roots the way `EventSessionStart` seeds it natively, so `evener/tasks/list` answers on a live ACP thread.
* The worker wires the mutation callbacks the server registers (`SetNotesHumanSetFunc`, `SetUrlsRemoveFunc`, `SetTasksFunc`, `SetDelegateStopFunc`, `SetSubagentTallyFunc`), stores the canonical human note where the hub reads it (`client-mutations.json`), and emits the notes/urls/task/delegate update events.
* The delegate tree controller and `delegatestore` validation are decoupled from `*agent.Session` (and from the native `communicate` tool-ceiling requirement) through the same low-level seam the predecessor design required, so stop and fold work for ACP-owned children.
* `serveACP` resolves and persists `MemoryStateRoot` and `MemoryProjectID` in `SessionMeta.Config`, as the native command does.
* A child ACP archive never advertises `ResumeRequired`; children resume through `delegate_send`, not through a standalone Resume harness button.

## Qualification and cost

| Side | Evidence bar |
|---|---|
| MCP caller (parent harness) | Codex ACP 2.12.1 first (pinned upstream stdio MCP invocation test); OpenCode 1.19.6 and Claude Agent ACP 0.113.0 are **unqualified until an actual tool call succeeds through the helper**; Pi 0.0.35 stores but does not forward session servers on this pin (unsupported as a caller, text untouched); Antigravity behind interactive sign-in. |
| Child harness | The four harnesses with loopback routes (OpenCode, Pi, Claude, Codex): one real child launch, one settled report, one follow-up, one stop, and hub-restart recovery each. Antigravity is unqualified as a child without a loopback route or an explicit live-account opt-in; none is implied. |
| Cold vendor resume | Reported separately and only if separately proven: `session/new`, live-owner reconnect and cold `session/resume` are distinct facts on all five harnesses today. |
| Surfaces | Every tool called at least once through a real ACP subprocess and helper with scripted providers: all five read operations (`notes_read`, bare `task_list`, `memory_read`, `memory_search`, `delegate_read`), each mutation under its retry behavior, and the real refusals (unknown URL id, bad label, MEMORY.md write, unknown task id, second `in_progress`, empty update). |

No live accounts are charged for qualification beyond the existing scripted and loopback routes; any live route needs its own opt-in.

## Complexity and budget against the 3,500-line ceiling

Gross added production Go lines against `main` at bdb27f3667, counting the rebased R2 helper spine (~200 lines on `recovered/acp-r2-owner-read`) since it is not on main:

| Area | Target lines |
|---|---|
| Helper executable, MCP server loop, 15 typed schemas, relay (includes the ~200-line spine) | 650 |
| Per-binding grant lifecycle and descriptor plumbing (new + resume) | 200 |
| Surface format primitives extracted to headless helpers, plus the thirteen surface tool implementations in the worker | 900 |
| Delegation: keyed admission journal, in-process child supervision, report capture, outcome mapping, lease and cancel escalation, stop fence, per-child vendor claims | 1,250 |
| Server and hub wiring: handler registration, capability advertisement, task seeding, update events, controller seam, child reaping, Resume suppression | 200 |
| Budgets, ceilings, typed refusals, delete audit, config schema | 250 |
| **Total** | **3,450** (50 reserve) |

What the ceiling bought, stated plainly: no keyed admission on surface mutations (native has none), no parent-to-child transcript drill-in projection in v1 (children are still openable as threads), and no native `evener` children. Qualification fixtures are `*_test.go` and count zero. The predecessor's staging discipline applies with its full pipeline: red-first per target, measured totals at every boundary, stop early with the measured shortfall — and if estimates move past the ceiling, the plan stops and brings Jesse the shortfall and the trim menu rather than absorbing scope.

## Evidence required before calling this built

1. **Real caller.** Through a real ACP subprocess and spawned helper with scripted providers: every tool called and answered; each surface mutation retried and its re-apply behavior observed; disconnect after a delegated run and before the reply, reconnect, and read the byte-identical report **and** assert it equals the stored durable packet, with single-child and single-prompt dispatch counts.
2. **Delegation lifecycle.** Start, follow-up, stop, deadline expiry, ceiling refusal and crash recovery across journal and process boundaries; no ambiguous run repeats; stopped children stay stopped; conflicting `request_id` reuse refused; equal-key races, stale `after_run`, and stop-vs-send at the commit fence; the parent interrupt lease cancels only the active turn's run; generation-1 reports immutable after a generation-2 follow-up; a real installed Codex adapter completes one delegated run end to end, and one cross-harness run (a Codex parent with a Claude or OpenCode child) proves the general case.
3. **Boundaries.** Grant scope (no cross-thread or cross-binding use); the helper grant distinguished from hub bearer and provider secrets in every leak check (argv, environment, output, journal); child `McpServers: []` proven; memory writes stamped `by:` in frontmatter and `memory_delete` audited; the personal-scope injection surface documented and its controls verified; disabled, invalid and revoked `[harness.mcp]` tested on new and on resume; child admission refusing a sandbox-mandating `launch.toml` and a blocked managed install.
4. **Visibility and no regression.** Notes, links and tasks round-trip between the helper and the hub UI on an opted-in ACP thread; Agents-view lists children with human Stop working; the human whiteboard edits through the hub; plain ACP hosting including Pi unchanged; native parents still receive deliveries exactly once; no previously started thread gains tools merely because it is restored.

## Source map for reviewers

* Bridge and worker: `cmd/evener/serve_acp.go`, `internal/acpclient/session.go` (descriptor and permission sites), `internal/acpprofile/profile.go`, `cmd/evener/serve_acp_permissions.go`, `cmd/evener/serve_acp_updates.go`, `cmd/evener/serve_acp_worker.go`.
* Helper spine: `recovered/acp-r2-owner-read` at 02cad911de (`cmd/evener/reviewer_read_service.go`, `internal/reviewmcp/relay.go`, `internal/reviewmcp/stdio.go`), preserved durably from the R2 recovery checkout.
* Surfaces: `agent/session_tools_notes.go`, `agent/session_notes.go`, `agent/session_notes_mutations.go` (whiteboards, URLs, `addedBy: "agent"`), `agent/session_tools_task.go` and `agent/task/` (task store and refusals), `agent/session_memory.go` and `agent/session_tools_memory.go` (memory tools, `by:` stamping, MEMORY.md refusal), `appwire/protocol.go` (`notes/human/set`, `urls/remove`, `evener/tasks/list`).
* Delegate machinery: `agent/internal/delegatestore/` (events, records, fold), `agent/delegate_tree_controller.go`, `docs/subagent-runtime-contracts.md`.
* Gates and posture: `cmd/evener-hub/app_threadlifecycle.go` (`admitACPLaunch`), `internal/acpinstall` (`LaunchBlocked`), `docs/product/acp-harnesses.md`, `docs/product/session-activity.md`.

## Accepted-findings ledger (round 1: VEGA 14, DENEB 11; 5 points to VEGA on volume, none disqualified)

1. Native `evener` child contradiction → excluded from v1, flagged as a ruling narrowing. (V1, D1)
2. Child topology, lineage, environment, reaping, Agents-view and Resume-button gaps → topology section. (V7, D2)
3. Child permission deadlock → fail-closed auto-cancel. (V3, D3)
4. Report settlement and outcome mapping → capture algorithm and mapping table. (V4, D3)
5. Unenforceable turn ceiling → deadline and observed-activity caps. (V5, D4)
6. Cancel escalation, child residency, cold-resume honesty → lifetime section. (V6, D3)
7. Hub/server wiring and memory-root binding → wiring section. (V7, D6)
8. Catalog inaccuracies (`urls_list`, `addedBy`, delegate names, `request_id`, native-only sub-contracts, phantom refusals) → catalog section. (V8, D5, D10)
9. Security: injection vector named, confinement made honest, frontmatter + delete audit attribution, child `McpServers: []`, live-prompt gating. (V9, D7)
10. Budget: spine preserved and counted, surfaces and delegation re-estimated, hub wiring added, fixtures moved to tests, trims named. (V10, D8)
11. Qualification matrix aligned with `acp-harnesses.md`; evidence bar extended (stored-packet equality, races, lease, cross-harness run, UI round-trips, grant-vs-secret). (V11, D9)
12. Full predecessor pipeline carried explicitly. (V12, D11)
13. Opt-in config schema named; degradation boundary stated. (V13, D11)
14. Source-map corrections (spine paths, notes/urls owners, RPC names, contracts path). (V14)

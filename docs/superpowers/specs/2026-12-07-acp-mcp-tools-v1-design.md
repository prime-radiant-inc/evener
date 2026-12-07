# An ACP harness can use Evener's surfaces: notes, links, tasks, memory, and delegates

## Decision and user experience

Give an opted-in ACP conversation one session-supplied stdio MCP server, named **evener**, exposing the surfaces a native Evener session already owns: the session whiteboards, the session link list, the session task list, project and personal memory, and general delegation. A hosted agent such as Codex calls `notes_read`, `urls_add`, `task_list`, `memory_search` or `delegate_start` the same way the native harness's model does, with the same names and the same contracts.

Delegation is general: any ACP session can start a hosted child on any registered harness with an arbitrary task brief. Reviewing the parent's work is one preset brief, not a special mode. The parent gets a stable child identity and a receipt per run, reads the child's settled report, sends exactly one follow-up per child run, or stops it. Jesse can inspect every child from the parent's Agents view, and the child transcript is a first-class hosted thread.

The host operator opts in per profile. The vendor owns its parent conversation; Evener owns the child threads, the session surfaces, the admission decisions and every report. A disconnected tool client returns after a child finishes and reads the same report without a second run.

### Alternatives

| Approach | What it buys | What it costs or loses |
|---|---|---|
| **Worker-owned surfaces and hosted ACP children, exposed over stdio MCP** (recommended) | Real child lineage and durable reports through the merged bridge; the exact native tool contracts; local enforcement; independent hub reconnect. The vendor needs ordinary MCP only. | Requires the helper relay, per-binding authorization, and normalization of child budgets across harnesses. |
| Native reviewer child per the approved 2026-12-02 design | The reviewer machinery is already converged, planned and partially built; attempt-level metering is native. | The child is always a native reviewer: it cannot run on Claude, Codex or any foreign harness, and the native inference boundary must be funded per operator profile. Superseded by the general-delegation ruling; its control machinery (keyed admission, grants, run receipts, lease, stop fence) is carried over unchanged. |
| MCP-driven regular hub sessions | Reuses session creation with little new code. | Sibling ownership; report settlement, subtree stop and host routing invented twice; hub-level authority adjacent to a vendor. Rejected for the same reason as 2026-12-02. |
| The vendor's own delegation | Zero Evener work. | No portable report, follow-up or stop handle; no lineage in the session tree. Rejected. |

Out of scope for v1: cross-host children, recursive delegation (a child cannot start a child), a general agent-control API over MCP, vendor-subagent import, synchronous parent wake, new client UI beyond the existing Agents view, and any tool the native harness does not already have.

## Path of one delegated run

```mermaid
sequenceDiagram
    participant P as Hosted parent harness
    participant H as Thread-bound stdio MCP helper
    participant W as Detached ACP worker
    participant C as Hosted child thread (any harness)
    P->>H: delegate_start(harness, name, brief, request_id)
    H->>W: relay over the binding grant
    W->>W: Durable keyed admission: child + run receipt before launch
    W->>C: session/new with the brief; child runs on its own harness
    W-->>P: Child and run receipt (via helper)
    C->>C: Settled final turn captured durably
    P->>H: delegate_read(run) after reconnect
    H->>W: Resolve this owner's recorded generation
    W-->>P: Same immutable report and transcript ref
```

**ACP boundary.** The worker supplies one server descriptor on `session/new` and on an explicitly supported `session/resume`, using the protocol's `mcpServers` field (present in the pinned SDK's session-setup types). The harness launches an absolute Evener helper executable and speaks MCP on its stdin/stdout. The helper relays bounded, typed calls over a private Unix socket to its issuing worker. It never calls the hub API, never shells out, never opens a listener, and never receives the hub bearer, provider credentials or a second app-server identity. The helper is disposable and stateless. These are the 2026-12-02 helper rules, carried over verbatim: grant minted per live binding, passed only in the descriptor environment, bound to thread, host, boot and policy, owner derived by the worker, invalidated on failed setup, replacement or shutdown.

## Tool catalog

Names mirror the native tools exactly; a model that knows Evener needs no new vocabulary. The one addition is `urls_list`, because a model must see the links that already exist before adding one; the native model receives them in session context, which an ACP parent does not have.

| Group | Tools | Contract deltas from native |
|---|---|---|
| Notes | `notes_read`, `notes_agent_set` | Reads both whiteboards. Writes the agent note only; the human whiteboard stays human-owned, exactly as for the native model. |
| Links | `urls_list`, `urls_add`, `urls_remove` | `addedBy` records the parent session. Same label rules as the native tool. |
| Tasks | `task_list` | Bare call views; `add` and `update` steer the same session task list the hub renders. |
| Memory | `memory_read`, `memory_write`, `memory_edit`, `memory_search`, `memory_delete` | Both scopes, project and personal, read and write (Jesse's v1 ruling). Same state root, page format and scope resolution as the native tools. |
| Delegation | `delegate_start`, `delegate_send`, `delegate_read`, `delegate_stop` | Generalized per below. |

Every tool response is bounded. Errors are typed and never echo vendor diagnostics. Mutation tools take `request_id` and behave idempotently under retry, per the 2026-12-02 keyed-admission contract: lookup of an accepted `(operation, key, canonical parameters)` precedes capacity and lifecycle checks; a replay returns its original receipt; a conflicting reuse is refused.

## General delegation

The 2026-12-02 design's four operations, their receipts, lease, stop fence, mailbox settlement and crash recovery carry over unchanged in shape. What changes:

* **Child backend.** A child is a hosted ACP thread on a registered harness, chosen by `delegate_start`'s `harness` argument from the profile's allowlist. The child gets a real session under the parent's root through the merged bridge: same launch admission, journals, turn lifecycle, settle semantics and saved-history rules as any hosted thread. The reviewer design's native child loop, its reviewer policy and its per-profile `reviewer_model` are dropped from v1; a reviewer is `delegate_start` with the review brief preset and any harness.
* **Report.** The child's settled final-turn content, captured at settle exactly as the bridge already records it, addressed by `(child, run)`. The report is immutable once settled. The 2026-12-02 bounded-preview and cursor rules apply to oversized reports.
* **Budgets.** A foreign-harness child spends its own configured authentication (a Codex child uses the Codex login, and so on); Evener's ceilings are therefore turn- and time-shaped, not provider-attempt-shaped: one initial run plus one follow-up per child, a per-run turn ceiling, a per-run deadline (two minutes is the reviewer precedent), a concurrent-child ceiling of two and a lifetime ceiling of four children per parent, plus the existing launch admission for every child. A child on the native Evener harness additionally charges provider attempts under its profile's own limits. Ceilings are fixed per profile and validated before admission; a route that cannot honor its ceiling is ineligible.
* **Slots.** Children are individually identified, not slot-replaced: a stopped child stays stopped, a settled report stays readable, and a new child is a new child. The reviewer design's one-lifetime-reviewer rule does not survive generalization; the concurrent and lifetime ceilings above take its place.
* **Workspace.** The child's workspace is the parent's workspace root. Confinement follows the child harness's own launch policy; the operator's profile may not relax it, and a child configuration that would escape the parent's workspace is refused at admission.

## Who opts in, and what memory exposure means

**Default off.** The descriptor is supplied only when the profile opts in, per the 2026-12-02 pinning rules: policy resolved at thread creation, resume refreshes the binding, a root created without a grant never receives one, and an invalid setting disables new delegation only.

**Memory is a trust decision already made: full read/write on both scopes.** A foreign harness session can read Jesse's personal knowledge base and write to it. The model provider behind the harness receives whatever it reads, like any tool content. This is accepted for v1 because the opt-in is per profile and the surfaces are the same ones the native harness trusts; the design carries no additional restriction. The evidence bar below must still prove that a memory write carries the acting session's identity in the transcript, so a foreign write is attributable after the fact.

## Qualification and cost

| Side | Evidence bar |
|---|---|
| MCP caller (parent harness) | Codex ACP 2.12.1 first (upstream stdio MCP invocation test as the pin); OpenCode 1.19.6 and Claude Agent ACP 0.113.0 next; Pi 0.0.35 stores but does not forward session servers on this pin, so Pi is unsupported as a caller and its text sessions are untouched; Antigravity behind sign-in. |
| Child harness | Every registered harness a profile may name: a real child launch, a settled report, a follow-up and a stop per harness, plus hub-restart recovery. |
| Surfaces | Every tool called at least once through a real ACP subprocess and helper with scripted providers: the four read tools, each mutation under its retry key, and typed refusals for the bounded cases (unknown note, bad label, stale task, missing memory page, over-ceiling child). |

No live accounts are charged for qualification beyond the existing per-harness scripted and loopback routes; any live route stays opt-in per the standing $5-qualification precedent if one is ever needed.

## Complexity and budget against the 3,500-line ceiling

Rough production-Go targets (tests and docs excluded from the ceiling, per the 2026-12-02 counting rules):

| Area | Target lines |
|---|---|
| Helper executable, MCP server loop, typed relay | 450 |
| Per-binding grant lifecycle and descriptor plumbing (new + resume) | 250 |
| Notes, links, tasks, memory tool implementations against session state and memory roots | 700 |
| Delegation: keyed admission, child launch through the bridge, report settlement, lease and stop fence | 1,100 |
| Budgets, ceilings, typed refusals, bounds | 250 |
| Qualification harness and fixtures (production code only) | 150 |
| **Total** | **2,900** (600 reserve under the 3,500 ceiling) |

The 2026-12-02 reviewer rebuild plan's staging discipline (red-first per target, measured totals at every boundary, stop early with the shortfall) applies. The finished R2 owner-read slice (02cad911de: worker-owned private Unix read service, per-binding grant, stateless relay) is rebased and reused as the helper spine; it is not reimplemented.

## Evidence required before calling this built

1. **Real caller.** Through a real ACP subprocess and spawned helper with scripted providers: every tool called and answered; each mutation replayed under its key; disconnect after a delegate run and before the reply, reconnect, and read the byte-identical report twice.
2. **Delegation lifecycle.** Start, follow-up, stop, deadline expiry, ceiling refusal and crash recovery across journal/process boundaries; no ambiguous run repeats; stopped children stay stopped; reports stay readable after parent `end_turn`, helper disconnect and hub restart. A real installed Codex adapter completes one full delegated run end to end.
3. **Boundaries.** Grant scope (no cross-thread or cross-binding use), no credential in argv, environment, output or journal; workspace confinement per child policy; memory writes attributed to the acting session; disabled, invalid and changed profile settings tested on new and resume.
4. **No regression.** Plain ACP hosting, including Pi, unchanged; native parents still receive deliveries exactly once; no previously started thread gains tools merely because it is restored.

## Source map for reviewers

* Bridge and worker: `cmd/evener/serve_acp.go`, `internal/acpclient/session.go` (descriptor site), `internal/acpprofile/profile.go`.
* Helper spine: the R2 slice at 02cad911de (`internal/reviewmcp`: `reviewer_read_service.go`, `relay.go`, `stdio.go`).
* Surfaces: `agent/session_memory.go` (memory tools, state root), `agent/session_tool_registry.go` (notes, urls), `agent/session_tools_task.go` (`task_list`), `agent/schema` (whiteboards), `appwire/protocol.go` (`notes/*/set`, `evener/tasks/list`).
* Delegate control machinery: the 2026-12-02 design (`docs/superpowers/specs/2026-12-02-acp-owned-reviewer-design.md` on `feat/acp-owned-reviewers`) and its approved rebuild plan; `agent/internal/delegatestore` (journal), `agent/delegate_tree_controller.go`, `agent/subagent-runtime-contracts.md`.
* Precedent: `docs/product/acp-harnesses.md` (operator matrix), `docs/product/session-activity.md` (activity ownership), `docs/subagent-runtime-contracts.md`.

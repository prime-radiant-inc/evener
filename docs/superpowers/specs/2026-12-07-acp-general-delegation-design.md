# An ACP harness can delegate: hosted children on any allowlisted foreign harness

Deliverable 2 of 2. **Draft status:** this design converges and is reviewed against deliverable 1's landed base (`2026-12-07-acp-mcp-surfaces-design.md`); nothing here is authorized for implementation yet. Jesse's standing rulings: the same review pipeline as the predecessor project; a hard ceiling of 2,500 added production Go lines for this deliverable; delegation is GENERAL — any ACP session spawns a hosted child on an allowlisted foreign ACP harness with an arbitrary task brief, reviewing being one preset. Native `evener` is not a child harness (flagged narrowing of the "any registered harness" wording: it needs the hub provider-handoff subsystem the predecessor plan budgeted separately).

## Decision and user experience

An opted-in ACP session calls `delegate_start(harness, name, brief, request_id)` and gets a stable child identity and a run receipt. Children are real hosted threads: they appear in the parent's Agents view (never as rail rows — the hub tree counts subagents in the tally and lists them nowhere else), with human Stop, and their transcripts open through the Agents view with live status while running. The parent reads the child's settled report, sends exactly one follow-up while the child can still take it, or stops it.

Out of scope: native `evener` children, cross-host children, recursive delegation (children always get `McpServers: []`), vendor-subagent import, synchronous parent wake, child approval UI.

## Topology

* **Children are in-process `acpclient.Session` instances owned by the parent's detached worker.** No second `evener serve` process per child.
* **Lineage.** Child `SessionMeta` carries `IsSubagent: true`, `ParentSessionID` = the parent's ACP root, and `JobTreeRootSessionID` = the parent's root (the field retained activity ancestry actually resolves through), so Agents-view ancestry and the subagent tally are correct.
* **Environment.** The hub builds the parent worker's environment from the clean host `PATH` plus the union of the parent profile's and the allowlisted child profiles' declared env entries — never from a `PATH` already polluted with the parent's private `binDir` or `CODEX_PATH` — so each harness's `NewCommand` injects only its own binaries and declared secrets. The parent vendor's environment stays separately filtered and unchanged.
* **Reaping.** Each child records its own vendor-group claim; the hub's departed-session reap and the parent's restart recovery reap child groups exactly as parent groups are reaped today.
* **Visibility.** The parent worker's server registers a minimal `appDescendants` projection (child rows with live status and transcript reads), because the Agents view is the only entry point for children and a running child must not read as a cold `notLoaded` snapshot. Child archives carry read-only `savedACPCapabilities` with `ResumeRequired: false`, and `thread/resume` (and Manager's resume action) is refused outright for an `IsSubagent` ACP archive: children resume through `delegate_send`, never as standalone daemons.
* **Child admission.** The worker runs the hub's launch admission: `admitACPLaunch` parity against host/repo/project `launch.toml` (a child is refused when any layer mandates a native sandbox, since the bridge provides none), `acpinstall.LaunchBlocked` for managed installs, child `cwd` = the parent's canonical workspace root, empty `AdditionalDirectories`. A foreign child runs as the host OS user with no Evener-enforced sandbox — the same posture as every ACP thread, stated, not hidden.

## The four tools

The 2026-12-02 contracts, unchanged: keyed admission with durable journal, lookup of an accepted `(operation, key, canonical parameters)` before capacity and lifecycle checks, replay returns the original receipt, conflicting reuse refused; typed refusals; bounded outputs; runs addressed by opaque owner-scoped receipts.

* `delegate_start(harness, name, brief, request_id)` → `{child_id, run, thread_ref}` after durable admission. `name` is display text. `brief` is the only parent-authored context, 16 KiB cap. Reviewing is one preset brief.
* `delegate_send(child_id, after_run, brief, request_id)` → one follow-up in the same child, only after that run settled, only while the child can still take it (below).
* `delegate_read(run?, wait_ms?, cursor?)` → the run's state and, when settled, its immutable report. Without a run: the caller's bounded manifest of children and receipts. Timeout means pending.
* `delegate_stop(child_id, after_run, request_id)` → durably stop this owned subtree only if `after_run` is current; replaying a successful stop never targets a later run.

## Report capture, outcomes, delivery

* **Capture.** The report is the child prompt's trailing assistant text after the last tool-call round — all assistant text in the prompt when there is no trailing segment — assembled from the observed `AgentMessageChunk` stream at settle. Two bounds: the **stored packet** is capped at 256 KiB with an explicit truncation flag; each `delegate_read` **page** is capped at 32 KiB with an opaque run-bound cursor, so oversized packets reassemble byte-for-byte up to the stored ceiling. No structured result is claimed for foreign harnesses; the report is text.
* **Outcome mapping, conformant to `delegatestore.validateOutcome`.** `end_turn` → `completed`. `max_tokens` and `max_turn_requests` → `failed` with typed reasons `acp_max_tokens` / `acp_max_turn_requests` (never `exhausted`: ACP responses carry no exhaustion limit, budget enum or native reason string, and the store's validation rejects an `exhausted` event without them). `refusal` → `failed` (refusal). Authentication-required → `failed` (auth). Abrupt exit or item-limit overflow → `failed` (unavailable), the uncertainty recorded, never upgraded. Deadline cancel, observed-activity breach and parent-interrupt cancel → `cancelled` with reasons `acp_deadline`, `observed_activity_limit`, `parent_interrupt`. Stop fence → `stopped`. Every row states its `resumable` value. `TerminalPrepared` precedes `RunFinished`; the finish carries the matching `Disposition`/`PacketKind`; the mailbox delivery is retired with `EventDelegateDeliveryAcknowledged` when the report is durably addressable.
* **Permissions.** Child `session/request_permission` never blocks on a human: the worker auto-cancels immediately and records a bounded observation in the child's transcript. The root permission surface stays root-only. Children needing tool execution run in non-interactive harness modes the operator configures.
* **Lifetime.** Parent turn interrupt and run deadline send `child.Cancel` with the existing 5-second grace first, escalating to `child.Close` only on refusal; an escalated close on a harness without `sessionCapabilities.resume` closes that child's resumability honestly. The child subprocess stays resident while the parent worker is up. After a worker restart or child exit, `delegate_send` is admitted only when the child harness advertises `sessionCapabilities.resume`; otherwise the typed `not_resumable` refusal, reports staying readable. Stopped children stay stopped; reports stay readable after parent `end_turn`, helper disconnect and hub restart.

## Who can spend

A foreign child spends its own harness authentication (a Codex child uses the Codex login). Evener's ceilings are the ones the worker can enforce: the two-minute wall-clock deadline per run, one initial prompt plus one follow-up per child, two concurrent children, four lifetime children per parent, and an observed tool-call cap of 64 per prompt enforced by worker-side cancel (counted cumulatively from `acpUpdates`, not just in-flight calls; breach → `cancelled`, `observed_activity_limit`). Internal vendor model turns are bounded by the deadline and observed caps, not model-turn counts — ACP has no turn-limit field, and no harness is declared ineligible for lacking one. A harness is ineligible when the worker cannot enforce the deadline or observe activity on it. The owner: a small standalone ACP-child controller writing `delegatestore` directly, not a refactor of the 94-reference native `delegateTreeController`; the native tree is untouched.

## Complexity and budget against the 2,500-line ceiling

Gross added production Go lines, measured at every boundary, on top of deliverable 1's landed base:

| Area | Target lines |
|---|---|
| Owner controller: keyed admission journal, child supervision, lease and cancel escalation, stop fence | 900 |
| Report capture, outcome mapping, delivery and mailbox retirement | 450 |
| Child topology: lineage fields, env union, per-child vendor claims, admission, `McpServers: []` | 400 |
| Server wiring: appDescendants projection, delegate-list and stop handlers, subagent tally, child archive capability and resume refusal | 350 |
| The four MCP tools, budgets and typed refusals | 300 |
| **Total** | **2,400** |

No spine lines are budgeted here: the worker-side private Unix-socket service is owned and generalized by deliverable 1 (`reviewer_read_service.go` at 02cad911de, 88 lines, measured), and this deliverable registers its delegate operations on that same dispatcher. Qualification fixtures are `*_test.go` and count zero. Stop early with the measured shortfall if estimates move past the ceiling.

## Qualification and evidence

| Side | Bar |
|---|---|
| Caller | As deliverable 1 (Codex first; others unqualified until a real delegated call succeeds). |
| Child harness | The four loopback harnesses (OpenCode, Pi, Claude, Codex): one real child launch, one settled report, one follow-up, one stop, and hub-restart recovery each. Antigravity unqualified as a child without a loopback route or an explicit live-account opt-in. |

Evidence before "built": a real installed Codex adapter completes one delegated run end to end, plus one cross-harness run (a Codex parent with a Claude or OpenCode child); disconnect-after-settle reads the byte-identical report and equals the stored packet, with single-child and single-prompt dispatch counts; >32 KiB reports page through the cursor and invalid cursors are refused; child `request_permission` auto-cancels with its observation recorded; a SIGKILLed parent worker leaves child vendor groups that the reap removes; conflicting `request_id` reuse refused, equal-key races and stop-vs-send at the commit fence, the parent interrupt lease cancelling only the active turn's run; generation-1 reports immutable after a generation-2 follow-up; `not_resumable` after worker restart without `sessionCapabilities.resume`; revoked or invalid opt-in keeps `delegate_read`, `delegate_stop` and human Stop available while refusing new starts and sends — through the revoked-policy binding deliverable 1 already supplies on resume, which refuses every surface tool and keeps the delegation read/stop operations callable; `McpServers: []` proven on children; grant distinct from secrets in every leak check; observed-activity cap breach cancels with its reason; plain ACP hosting including Pi unchanged; native parents receive deliveries exactly once.

## Source map for reviewers

* Bridge: `cmd/evener/serve_acp.go`, `cmd/evener/serve_acp_worker.go`, `cmd/evener/serve_acp_updates.go`, `cmd/evener/serve_acp_permissions.go`, `internal/acpclient/session.go`, `internal/acpbridge/store.go`, `internal/acpbridge/vendor_group.go`.
* Delegate machinery: `agent/internal/delegatestore/` (`validateOutcome`, disposition, delivery), `docs/subagent-runtime-contracts.md`, the 2026-12-02 design (`aa8a23ac3f`) and its plan (`5599075a48`).
* Hub: `cmd/evener-hub/app_threadread.go`, `cmd/evener-hub/acp_archive.go`, `cmd/evener-hub/app_threadlifecycle.go`, `cmd/evener-hub/job_reap.go`, `cmd/evener-hub/internal/hubcore/tree.go` (subagents have no rows), `server/appwire_read_handlers.go`.
* Spine: `recovered/acp-r2-owner-read` at 02cad911de.

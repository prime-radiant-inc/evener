# Job control

Use this reference when an agent needs to launch, observe or stop asynchronous
work. For shell scripting, start with [Automation](../automation.md). For client
requests, start with [Integrations](../integrations.md): model-facing tools and
AppWire methods are different interfaces.

Unless a section says otherwise, the wake and delivery rules here
describe persistent native sessions. A [hosted ACP child](acp-children.md)
has no automatic wake. If a shell job remains pending, the child
should give the parent its ID and status. A [later child run](../../cmd/evener/serve_acp_delegates.go)
can receive queued notices at prompt start.

## Choose a lifetime

| Need | Choose | Completion and cleanup |
| --- | --- | --- |
| A short shell command | Foreground shell mode | Waits inline, but long work can promote to a managed job. Inspect the returned status and exit code. |
| Work while the agent continues | Background shell mode | Returns a `job_...` ID. Completion normally notifies the owner. Session close stops managed processes. |
| A service that must survive the session | Detached shell mode, where the environment supports it | Returns a PID, not a managed job. The caller owns logs and shutdown. No job notifications or Evener stop control. A sandboxed session with a wrapper cannot detach: use a session-owned background job there, and expect the process to stop with the session. |
| Another agent's conversation | `delegate` | Returns a stable `dlg_...` ID. A completed run leaves the delegate idle and available for another message. |

Keep the job ID and finish independent work. A persistent native
session can yield quietly for completion. In a [one-shot
run](#one-shot-runs), watch any job you still need. A delegated ACP
child has no automatic wake. It should collect results before its
turn ends. Check [detached launch](#detached-launch) before promising
a service that will outlive the run.

A `shell` command that does
nothing but sleep (`sleep N`, `sleep N && echo ...`, a bare loop whose body is
only sleep) is refused before it runs, with a park-prefixed error (the same `evener did not execute this call:` prefix the breaker uses). Anything Evener does
not recognise as sleep-only, such as `sleep 2 && curl ...` or
`until curl ...; do sleep 1; done`, runs. Use `job_status` or `job_list` once to orient
yourself when necessary, not in a polling loop. A status read is not delivery of
a delegate's result. Read retained shell bytes with `job:<job_id>` and delegate
history with its session `transcript_ref`.

A normal background completion wakes the owning native session through a runtime notification entry.
Replay detection uses those steering entries, including older entries with no
kind or source metadata. Notification-shaped text in assistant replies, user
input, tool output, human or parent steering, or another known steering kind
does not acknowledge a pending completion. Such text remains conversation
content; the real completion still reaches the model. Only the runtime frame's
opening attributes identify its job and event; output excerpts cannot acknowledge
another job or change the event type. Watch and watch-send frames do not
acknowledge shell completion. If delivery marking must retry after the runtime
completion entry was recorded, that retry does not inject it again.

A completion that finishes while a notification turn is already running reaches
the model at that turn's next round boundary: the next model request carries it,
and the turn does not hold it until the turn ends. An ordinary turn instead
yields at the boundary so the drain runs a notification turn. Each completion is
delivered and recorded once.

A completion counts as delivered once the model client hands the provider a
request built from a transcript holding its runtime entry, not when the entry is
written. A provider error after that point also settles it, because the turn
fails visibly. A turn that ends before any request is sent (stopped, out of
rounds, refused by local context admission, or failing any other check on the
way) leaves the completion owed. That includes a Stop before the turn's
first request, because job notifications are not the user's to stop. The session
wakes again, and the next turn's request carries the entry already in the
transcript, or the compaction summary that folded it, without writing it a
second time. A completion gets one such retry: if the next turn also ends without
a request, the completion settles with that turn's failure visible, and its entry
stays in the transcript for whatever request comes next. Only turns that run
count; a wake that stands down before its turn starts (for example, while the
turn cannot be named) spends nothing, and the completion stays owed under the
paced retry. A restart loses the
in-memory owed state, so after one the recorded entry settles the completion as
described above.

Watch and watch-send frames settle when the notification turn writes them,
before its model call. They have no replay detection, so a restart during the
call would otherwise render the same frame twice. A turn that ends before its
request leaves the written frame in the transcript, and the next request
carries it.

```mermaid
flowchart LR
  Start[Launch managed work] --> ID[Retain typed identity]
  ID --> Work[Do independent work]
  Work --> Notice[Receive completion]
  Notice --> Check[Inspect outcome and evidence]
```

Stopping uses `job_stop(job_id=...)`. A delegate stop includes its subtree;
shell child stopping is controlled separately. A stop request and terminal
settlement are different observations: use a bounded wait when you need to know
that stopping finished. Never substitute a shell job ID for a delegate ID.

Watches observe a source or a timer; they do not make output retention infinite.
Watch frames can coalesce while the receiver is busy. Clear timers you no longer
need, and read retained evidence when a frame alone cannot answer the question.
Keep application-owned logs outside session scratch and temp when a detached process must
outlive the session (where the environment supports detaching; a session-owned
background job cannot outlive it).

### Manager observation evidence

A Manager's session history, snapshot, and live history updates expose recorded
`communicate` messages with `observation` metadata. `endTurn` and `endReason`
describe the recorded request, not proof that the request ended the run.
Read `terminalAccepted` for the verdict. The matching terminal tool
result can establish it. If the reply awaits a Stop hook, check the
execution's completion evidence. Accepted tool-free prose carries its
own verdict. A missing verdict means unknown. `causalKnown` is true for newly
recorded messages even when their causal chain is empty. An older unstamped
message has `causalKnown: false`: it remains readable without invented ancestry.
When present, `causal` uses the original bounded watch keys and chain, including
its truncation marker. Recover a missed update by reading the recorded session
instead of guessing from the last live notification.

In a [Manager session](../automation.md#manager-sessions), call
`job_watch(operation="create", hub={"ref": "local:<workspace>", "events":
["communicate"], "completion": true})` to watch the target's recorded observations
through the Manager's own hub. `status`, `question`, `approval`, and `communicate`
are supported event selectors; omit `events` to watch only completion.
A [completion watch](../../agent/job_watch_hub.go) needs known causal
provenance, `terminalAccepted: true`, `endTurn: true`, and an empty
reason or `done`. An accepted final reply can qualify even with unrelated
work running. Requests for an answer and historical `waiting_on_work` or
`needs_response` records don't count. A quiet wait supplies no such
message. See [session replies](../product/session-replies.md).

An active or question-pending watch
binds the authoritative active turn and retains it across reconnect, even when
later work is active. A fresh idle watch may catch up with the latest recorded
completed work across a daemon restart, but never skip later unfinished work
to accept an older done. The serving generation scopes the subscription, not
the original historical execution.
Questions, waits, rejected terminal calls, and idle state do not complete it.
For a completed watch, the terminal send and the watch's clear are persisted
together, then the completion wake token is queued, and only then does the live
watch read ended. A Manager that sees it ended therefore finds the completion
frame already pending, and the separate terminal flush entry keeps the wake
resolvable until it is delivered.

An accepted answer records the question execution it resolves. Completion also
follows those recorded links across successive questions, whether the answer
comes from a human or a Manager. It never follows unrelated later work or
infers a link from an older record that lacks one. For a different terminal
execution, the watch asks the history reader for a single-cut verdict;
it keeps no continuation graph or terminal backlog. Each subscription's
[`watch.HubHistory`](../../agent/internal/supervision/watch/continuation.go)
keeps the last observed snapshot across rebinds. A `watch.Continuation`
retries the same candidate against a private copy. If the cut goes stale,
it refreshes that copy and immediately asks again without advancing the
subscription past queued snapshots. Each read has a two-second budget. The
[hub watch coordinator](../../agent/job_watch_hub.go) suspends the watch for
two seconds before each transient retry, with at most five consecutive failed
calls. An operation timeout while the watch remains alive, transport
unavailability, index contention or rebuilding, and an unclassified internal
read error can recover without re-registration. The watch keeps its ID and
pending-send identities and emits one interruption notice for that episode.
Clearing, replacing or canceling the subscription stops its recovery.

Missing required evidence, wrong requested turns, incompatible ref, instance
or generation, and history truncation end observation immediately. A
same-target history discontinuity — a new epoch or incarnation for the same
ref, instance and generation — re-anchors the observation when it arrives as
the fresh cut a re-read serves. The re-anchor replays the rebuilt history's
latest window and pages further back to the oldest position the pre-rebuild
held window sampled, so recorded evidence older than the latest page still
reaches the watcher. One surfacing mid-read — while a continuing gap is still
paging, or against a held cut a live continuation verdict still needs —
re-reads the authoritative latest cut and re-anchors; the continuation verdict
is re-asked against that cut rather than discarding its candidate. Permanent
request refusals and typed history failures also end it; none is a negative
verdict. Exhausted retries end the watch with one durable end notice and
re-registration guidance, never inferred completion. Index
traversal checks cancellation between reads; existing catch-up and OS I/O may
still finish after the caller stops waiting, so the operation budget is not a
hard wall-clock bound on underlying I/O.

The watch keeps its ID and pending notices through a connection interruption.
A stream end suspends the watch quietly while recovery is in progress: it
checks the Manager caller's ref and instance before resubscribing, and a
rebind that succeeds inside the outage budget delivers no interruption
notice. The notice belongs to a loss the Manager must act on, not to a blip
that recovers by itself; delivered up front it reads as an incident on a
healthy lane. A restored connection retains the watch
only when the target also has the same ref, instance and generation. Recovery
is bounded by one outage budget rather than a retry count, whether the
binding cannot answer state reads or its rebind attempts keep failing with
retryable errors: a recovery that rebinds within the budget retains the
watch, and only an outage that outlasts it counts as exhausted
connection recovery. A replaced caller or
target, an unsupported observation, exhausted connection recovery, or a
subscription that ended on a healthy connection ends the
watch durably with re-registration guidance, and that durable end is the one
notice a genuine loss delivers. A runtime restart likewise
ends continuing hub watches and sends a re-registration notice, including
watches that had already reported events. Reconnect never revives an ended watch.
Unstamped replay entries remain readable in history and generate a replay-gap
notice instead of an automatic event trigger. Human session consumers keep
their own relay subscriptions, and watch notices never answer human questions.

Local and remote Manager watches use the hub's shared, connection-owned
subscription path. Use a canonical `HOST:WORKSPACE_ID` ref for a remote target.
Resync re-reads the authoritative snapshot even for completion-only watches,
while the notification drain continues, and a stream that keeps draining owes no
interruption notice for it: the notice belongs to observation loss, not to the
re-read that follows it. The re-read rebuilds recorded evidence only. Status
events are stream signals, not recorded history, so a watch waiting on status
events can miss the ones that fired during the relay gap, and the re-read
carries no separate sign of them. That is the chosen rule, not a defect to
repair with replay: status-event delivery converges on the latest frame, and
Evener has no per-event at-least-once mode for status events, because
duplicates and out-of-order replays read worse than a skipped intermediate
state. Each Manager and human client keeps
its own subscription lifetime. Remote question/answer/completion is qualified;
sandbox approval caused by a live remote prompt remains unexercised end to end.
Manager schemas come from session configuration and remain present during a
transport outage, even when a call cannot reach its target.

## Summary

Evener exposes one unified list/status/control view over two typed resource
families. A **shell job** is asynchronous process work owned by a session and
identified by `job_...`. A **delegate** is a durable child conversation owned by
the root delegate-tree controller and identified by `dlg_...`. They share
orientation tools without sharing lifecycle authority or identity.

The [session activity APIs](../product/session-activity.md) expose scoped, paged
reads of delegates, shell jobs and receiver-owned watches for clients. They
project the authorities in this document; they do not start, stop, resume or
acknowledge work. Navigation carries compact summaries, while activity details
come from those session reads.

Two public resource types are in scope:

- **`shell`**: a background-capable invocation of the existing shell/bash command tool.
- **`delegate`**: a stable subagent resource with one child conversation and
  private run generations. It has no activation JobRecord or public `job_id`.

The default model-facing posture is:

> Shell `mode="foreground"` (default) waits inline; a long command may promote
> to a session-owned `job_...`. `mode="background"` launches that shell job
> immediately. `mode="detached"`, where the environment can disown a process,
> disowns it and returns only its PID; a sandboxed session with a wrapper has
> no such mode and uses a session-owned background job instead.
> `delegate` creates one durable `dlg_...` and returns after its metadata and
> initial input are durable; creation has no `max_wait_ms`. Rely on typed
> notifications plus one-off `job_status(job_id=...)` / `job_list` orientation.
> Read shell bytes with `job:<job_id>` and delegate history with its session
> `transcript_ref`. Do not poll.

Shell start registration records background evidence for explicit background
launches and foreground promotion before acknowledging the handoff. That evidence
survives terminal outcomes, forwarding and journal reconstruction. Retained inline
foreground output and a foreground runtime limit do not establish background
eligibility. Detached processes have no managed job record. Older unmarked
records retain their diagnostic history and output without claiming background
execution.

The shipped model intentionally does **not** expose:

- `job_kill`
- `job_ack`
- `wait_job`
- `close_agent`
- external `agent_id`

Stopping is handled by `job_stop(job_id=...)`. Retention is policy-based, not
model-acknowledgement-based. Waiting, when needed, is bounded —
`max_wait_ms` on `delegate_send` / `job_stop`, or `mode` on shell — not a
separate wait tool. Reads never wait.

## Model-facing guidance requirements

This reference contract is not itself the runtime system prompt, but the following guidance **must** be reflected in the tool descriptions and in Evener's `Background work` system-prompt section. These bullets are normative for model-facing documentation because they shape whether agents use jobs correctly:

- Shell commands run in `mode="foreground"` by default and return inline output for quick commands. Set `mode="background"` to launch-and-return as a session-owned job; foreground commands that exceed the session-default wait are promoted to durable background jobs and return a `job_id`. Set `mode="detached"` only to immediately disown a process that does not need Evener job visibility, output, notification, or stop control; it returns only a PID. A sandboxed environment with a wrapper cannot disown a process: the native direct schema omits `mode="detached"`, so use `mode="background"` there and accept the session-scoped lifetime.
- Delegate creation returns after one stable `delegate_id` and its initial input
  are durable. It does not accept `max_wait_ms` and does not expose a run handle.
- Use `delegate` to start a new delegate conversation: `prompt` is the brief
  and `task_list` seeds its task list, one item per step. The delegate's first
  turn carries the whole seeded plan — each step's title, status, effort, and
  prompt — and names the step to work first. That step is the first
  in-progress task, which is a step the role's own workflow contributes when
  the role has one before its `parent_tasks` slot; otherwise it is the first
  seeded step. A later step's instructions often decide what an earlier step
  must build, so write each step's prompt as if every worker can read it.
  A root non-interactive session started from a named agent's workflow receives
  the same announcement, since that workflow has the same cross-step property.
  Sessions start clean
  by default; use `fork_context=true` only when the assignment requires the
  parent's full context and history. It returns `dlg_...`,
  child/session transcript metadata, status, and resumability—never `job_...`.
- Use `delegate_send(to=<delegate_id>)` to steer your running delegate
  or start another run of an idle, resumable one. To reach your own
  parent, use the result tool. Send updates with `send_and_continue`.
  Use `log_quietly_and_end_turn` with a short note to wait for work you
  can drain. See [session replies](../product/session-replies.md) for the
  separate free-form answer request available to a persistent root.
  `delegate_send` rejects `caller`, `job_id`, `transcript_ref`, and
  unsupported runtime aliases.
- Send an update only when the parent needs to know something or act.
  Check the delivery status. `delivered` reached the parent transcript,
  `queued` awaits delivery, and `not_delivered` leaves the message in
  your transcript alone. An inline delegate can send progress directly
  to its cell. To send the report itself, call
  `communicate` (`next="send_and_end_turn"`).
- Ask the observer to send the watch ID after registration succeeds.
  Wait for that report before starting the action it should observe.
- After starting a background job, continue useful work or respond to the user. Do not immediately wait, poll `job_list`, or loop on `job_status`.
- Evener injects typed terminal attention: `<job-notification>` for owner shell
  jobs and `<delegate-notification delegate_id="dlg_..." kind="report">` for direct delegates.
  Your delegates handle their own children's attention.
- Use `job_watch` when a condition should notify the watcher. `source` is typed:
  `self`, granted `parent`, a native `dlg_...`, or a visible shell `job_...`.
  Delivery is implicit to the creating session. Use output/progress triggers for
  shell sources and event filters for session/delegate sources.
- Use `job_status(job_id=...)` for metadata-only orientation. A shell target
  reports process/job fields and `job:<job_id>`; a delegate target reports the
  stable aggregate and child session `transcript_ref` without terminal packet
  contents or notification acknowledgement.
- Use the delegate's session `transcript_ref` for its full conversation. A
  `job:` ref is shell output only.
- Use `job_stop` only when the intent is to cancel or stop work. It does not delete output/history and it does not acknowledge results.
- Use `job_list` to recover or inspect job inventory, not to wait for completion. Branch primarily on `status`; treat `reason` as diagnostic detail except for documented operational cases such as `runtime_lost`, `run_timeout`, and `stop_pending`.

Tool descriptions should avoid these phrases because they train bad behavior:

- A shell job ID accepts output and progress watches. Describe
  `job.notification` as an event on a session source. Distinguish
  these watches from the owner's automatic completion notice.
- Describe a job output read as a snapshot. It creates no
  subscription. Explain which session can expect a notice.
- Do not describe `job_stop` as cleanup. Say: “Request cancellation/stop; retained history/output remains.”
- Do not say `delegate` resumes an old agent. Say: “Start a fresh stable delegate conversation.”
- Do not say `delegate_send` has a separate idle-policy knob. Say: “Send a follow-up message to a delegate_id; running delegates receive it live, while idle delegates start their next private run through the same call when resumable.”
- Do not say `job_watch` sends arbitrary unbounded transcript context. Say: “Deliver bounded frame/excerpt metadata when the watch condition is met.”
- Do not say a `job:` transcript ref reads a delegate. Say: “`job:` reads shell
  output; use the stable delegate's session `transcript_ref` for its conversation.”

## Choosing a wait primitive

Several tools can wait, but they wait on different things. Pick by intent, and do not poll.

| Intent | Use |
| --- | --- |
| Run a command and use its output | `shell` — foreground; promoted to a background job if it exceeds the session timeout |
| Launch a long command without waiting | `shell(mode="background")` — returns a `job_id` immediately |
| Disown a command that must outlive this session, where the environment supports detached mode | `shell(mode="detached")` — returns only a PID; no job tools apply. A sandboxed environment with a wrapper refuses it, so use `shell(mode="background")` there |
| Start a delegate | `delegate(...)` — returns its durable `dlg_...` immediately; completion is notification-driven |
| Learn when a backgrounded job finishes | the automatic terminal notification — nothing to call |
| Learn when a job's output contains X | `job_watch(operation="create", source=<job_id>, output_match=X)` to be notified |
| Re-observe progress on a long job | `job_watch(operation="create", source=<job_id>, progress_interval_ms=N)` (returns a non-error terminal catch-up if the concrete shell job already finished) |
| Wake yourself later | `job_watch(operation="create", after_seconds=N)` or `repeat_seconds=N`, with a `note`; source defaults to `self` (persistent sessions only; refused in one-shot CLI runs where the process exits with the turn) |
| Resume an idle delegate and wait for its answer | `delegate_send(to=<delegate_id>, content=..., max_wait_ms=N)` |
| Steer a running delegate | `delegate_send(to=<delegate_id>, content=...)` with `max_wait_ms` unset or `0` — returns on delivery; a positive `max_wait_ms` on a still-running delegate is refused as `target_busy`, while one that finishes before admission is started and the wait is honored |

There is no "steer a running delegate and wait for its next reply" primitive: a
live steer with `max_wait_ms` unset or `0` returns on delivery, and a positive
value is refused as `target_busy`. Let the run finish and read the delegate's
session `transcript_ref`, or resume its next run with
`delegate_send(to=<delegate_id>, content=..., max_wait_ms=N)` once it is idle.

Terminal targets differ by watch type: an `output_match`-only `job_watch` performs a one-shot catch-up scan of retained output on an already-terminal owned concrete shell job, and a pure `progress_interval_ms` `job_watch` returns a non-error terminal catch-up (`watching=false`, `terminal_catchup=true`, `fired=false`, terminal `status`, `reason`, and `transcript_ref`) without installing a live watch or emitting a progress tick. `events`, `every`, mixed trigger shapes (such as `output_match` with `progress_interval_ms`), finalizing jobs, and forbidden nested-owned targets still reject a terminal target with `target_terminal`. Use transcript reads for retained terminal output evidence.

## Vocabulary

| Term | Meaning |
| --- | --- |
| Session | A durable Evener conversation with transcript state. |
| Shell job | One asynchronous process unit owned by a session. |
| `job_id` | Durable opaque shell identity (`job_...`). Use it for shell reads, control, watches, and notifications. |
| Delegate | One stable child conversation with private run generations. |
| `delegate_id` | Durable delegate control identity (`dlg_...`). Use it for send/status/stop/watch. |
| `watch_id` | Durable opaque identifier for one watch configuration. Use it for `job_watch` inspect/clear. |
| Parent session | The session containing the job or turn that caused another session/job to exist. |
| Owner session | The session whose runtime/job manager owns the job. |
| Visible session | A session that may list/control the job because the job was forwarded, e.g. parent visibility into nested jobs. |
| Parent job | A shell job that caused another shell job, when shell ancestry exists. |
| Parent delegate | The `dlg_...` that owns a delegate-created shell job. |
| Delegate session | The child Evener session owned by a stable delegate. |
| Transcript ref | A safe reference to an Evener session transcript, e.g. `local:<sessionID>`. |
| Notification | Metadata injected into a visible session to tell the agent that a job reached a lifecycle/progress event. |
| Output | Bounded textual/log content associated with a job. |

A delegate's runs are private controller generations, not jobs. Each `delegate`
invocation creates a new child conversation and one stable `dlg_...` resource.
`delegate_send` steers its open generation or starts the next generation when
idle/resumable. Observer sidecars use `communicate` (`next="send_and_end_turn"`) as the callback.

For shell work, `owner_session_id` names the process-owning session. A nested
shell may have shell-to-shell `parent_job_id`; a delegate-owned shell carries
`parent_delegate_id=dlg_...`. `parent_job_id` never encodes delegate lineage.

Clients may present shell jobs and delegates in one `items` collection, but must
branch on `type` and `id`; only shell rows carry `job_id`.

## Design principles

1. **One view, typed authorities.** Shell work uses JobRecords; delegates use one stable aggregate fold. They share list/status/stop entry points, not lifecycle storage.
2. **Handles are purpose-specific.** `job_id` identifies a shell job;
   `delegate_id` identifies a stable delegate; `watch_id` identifies a watch.
   Session IDs and transcript refs identify transcripts, not control targets.
3. **Defaults match common use.** Shell work is foreground by default with promotion on timeout. Delegate creation durably starts independent work and returns its stable identity without a creation wait knob.
4. **Notifications replace waiting.** The parent should not poll or block just to discover completion.
5. **Output reads are non-consuming.** Reading job output never acknowledges, consumes, hides, or deletes a result.
6. **No model-facing ack.** Retention is automatic and policy-based.
7. **No model-facing kill.** `job_stop` is the single model-facing stop primitive; forceful cleanup is an implementation detail when needed.
8. **Provider-free restart.** Shell runtime loss is reconciled from shell evidence; stable delegates are folded/rearmed without constructing a Session or calling a provider.
9. **Nested shell jobs are supported; nested delegation is allowance-gated.** Subagents may start shell jobs. A subagent may itself delegate only while its `delegation_allowance` is non-zero. By default a delegate is granted one level below its creator, so it can delegate in turn until the chain reaches a leaf; a creator that passes `delegation_allowance: 0` makes a leaf, and an observer sidecar created that way must not delegate. See the delegation-allowance amendment below.
10. **Delegate creation and follow-up are separate.** `delegate` starts a new delegate conversation; `delegate_send` follows up on an existing `delegate_id`.
11. **Watches are watcher-owned.** `job_watch` defines conditions over a source's output/events/progress; when a condition is met it delivers a bounded notification/frame to the watcher that created the watch.
12. **Observers are composed, not special.** An observer is a delegate granted `watch_parent:true`, a child-created `job_watch(operation="create", source="parent")`, and an observer result through `communicate` (`next="send_and_end_turn"`).
13. **Transcript tools stay separate.** `job:` is shell output; delegate child transcripts remain readable through session refs.

### Delegation allowance (recursive delegation)

A child receives one less than its parent's allowance by default.
At allowance two or higher, the [live schema](../../agent/session_tool_definitions.go)
offers an optional integer `delegation_allowance`. Set it to `0`
to create a leaf. At allowance one the only legal grant is zero,
so the schema omits the parameter.

**The grant rule.** A session may grant a child a `delegation_allowance` strictly less than its own allowance, so the chain always shortens and allowance 0 is a leaf. A grant `>=` the granter's own allowance is rejected with `invalid_request: delegation_allowance must be less than your own allowance (<A>); valid grants: <range>`, where `<A>` is the granter's allowance and `<range>` enumerates the grantable values (`0` at allowance 1, otherwise `0..<A-1>`). A session's own allowance is persisted in the delegate restore descriptor, so it survives restore. `job_list` reports `delegation_allowance` only when some legal grant lets the child delegate — that is, when the default grant `max(0, own-1)` is positive; lower values are omitted, so absence does not distinguish allowance 0 from 1.

**Read the current role summary.** The `agent_type` description in
`delegate` summarizes the capabilities of a child started with the
default allowance and no isolation. It reflects registered tools and
the current verdict on CLI-only MCP tools. The frozen
`<available_agents>` block carries descriptions and default tasks.
Check [the child tool policy](subagent-runtime-contracts.md#effective-capability-policy)
for the difference between a role request, the ceiling recorded at
creation, and the child's actual registry.

**Check the allowance and the role.** A child with allowance zero
cannot delegate, manage worktrees, or browse `model_list`. A session
at allowance one can still offer `delegate` but can create only
these leaf children. A positive grant permits the child to delegate
if its role and tool policy allow it. An explicit tool list must
include `delegate` for that to work. Each grant must be smaller than
the grantor's own allowance.

A leaf can still watch its own jobs. Each watch source checks access.
For example, `job_watch(operation="create", source="parent")`
requires `watch_parent:true` at creation.

**Depth is the operator's knob.** A root session's allowance equals `MaxSubagentDepth` (default 2). Under defaults the root's allowance is 2, so its delegates receive allowance 1 by default and may delegate once more; their delegates are leaves. An operator caps the whole tree by lowering `MaxSubagentDepth` (1 makes every delegate a leaf), and a creator caps one branch by passing a smaller `delegation_allowance` or `0`.

## Job identity and visibility

Evener mints globally unique-enough `job_...` values for shell jobs and stable
`dlg_...` values for delegates. Each identity is used unchanged across its
typed list, status, watch, stop, notification, and transcript surfaces.

The model-facing API must not expose two competing job handles such as `owner_job_id` and `parent_visible_job_id`. If an implementation internally maps child-owned IDs into parent-visible records, that mapping must be durable and invisible to the model-facing tools. The only accepted job handle is the parent-visible `job_id` returned or listed by Evener.

Job-control tools accept purpose-specific handles, not `transcript_ref`.
`delegate_send` accepts `dlg_...`; `job_status` and `job_stop` accept typed
`job_id` values (`job_...` or `dlg_...`); `job_watch(operation="create")`
accepts `self`, granted `parent`, `job_...`, or `dlg_...`; inspect/clear accepts
`watch_id`. Transcript tools accept refs, with `job:<job_id>` reserved for shell
output.

## Status and reason model

Shell rows use `running`, `completed`, `failed`, `command_exited_nonzero`,
`command_killed`, `cancelled`, or `stopped` as
their lifecycle status. A stable delegate's current `status` is only `running`
or `idle`; its prior generation is summarized separately in `last_outcome` with
`completed`, `failed`, `exhausted`, `cancelled`, or `stopped`.

| Value | Surface | Meaning | Normative reasons | Owner attention |
| --- | --- | --- | --- | --- |
| `running` | shell or delegate status | A shell has a live or believed-live process, or a delegate is running, settling, or stopping. Stop cleanup can outlast the run. | `stop_pending`, `foreground_timeout` for shell | progress/match as configured |
| `idle` | delegate status | Delegate phase is `idle` or `closed`. Check `resumable` separately. | See `last_outcome` | none by lifecycle alone |
| `completed` | shell status or delegate `last_outcome` | Work ended normally. | `exit_zero` for shell, `attention_consumed_without_report` for quiet delegate completion. Empty delegate reasons are omitted. | Shell notification if armed. A delegate can queue a report, return it inline, or finish quietly without one. |
| `failed` | shell status or delegate `last_outcome` | For a shell, the job system's own machinery failed (launch, supervision, reaping, finalization); for a delegate `last_outcome`, the delegate's run itself failed. | `start_failed`, `wait_failed`, `finalize_failed`, `forward_failed`, `missing_terminal`, `terminal_error`, `runtime_lost` as applicable | typed terminal attention |
| `command_exited_nonzero` | shell status | The supervised command exited nonzero. The job machinery launched, supervised, and reaped it fine — the COMMAND is what failed. | `exit_nonzero` | typed terminal attention |
| `command_killed` | shell status | The supervised command died on a signal. | `killed_by_signal: SIGNAL` | typed terminal attention |
| `exhausted` | delegate `last_outcome` | A delegate generation reached its turn, tool-round, or server-continuation budget. | `turn_budget_exhausted`, `tool_round_budget_exhausted`, `server_continuation_budget_exhausted` | delegate terminal packet |
| `cancelled` | shell status or delegate `last_outcome` | Evener confirmed a shell stop or the delegate run was cancelled. | `stopped_by_parent` for a shell, `cancelled` for a cancelled delegate | typed terminal attention |
| `stopped` | shell status or delegate `last_outcome` | A shell ended without a confirmed result or the parent stopped a delegate run. | `runtime_lost`, `cancelled`, or `run_timeout` for a shell, `stopped_by_parent` for a delegate | typed terminal attention |

The attention column describes queued delivery. An inline result
returned to a waiter, such as `delegate_send` within `max_wait_ms`,
causes no separate wake. A foreground shell that returns inline
also needs no completion notice.

Validation, lookup, and routing errors are synchronous tool errors and create
neither a shell JobRecord nor a delegate generation. Canonical codes include
`invalid_request`, `permission_required`, `target_not_found`,
`target_not_messageable`, `target_terminal`, `target_busy`,
`target_not_watchable`, and `not_controllable`.

`status` is the primary machine branch field. `reason` is optional diagnostic
metadata. Branch first on shell status or delegate status/last outcome, then
consult `reason` for documented operational cases such as `runtime_lost`,
`run_timeout`, and `stop_pending`.
Keep this portable vocabulary small; other diagnostics belong in free-text
`diagnostic` or `error` fields.

A confirmed shell stop reads `cancelled/stopped_by_parent`. An
interrupted subtree stop takes precedence over a racing delegate
report. The delegate run reads `stopped/stopped_by_parent` even
after restart. Outside a pending stop, a lost shell reads
`stopped/runtime_lost` and a lost open delegate run without a prepared
packet reads `failed/runtime_lost`. The control error `not_controllable`
is synchronous.

The following diagram is the shell lifecycle; delegate lifecycle is the
two-state `running`/`idle` model above.

```mermaid
stateDiagram-v2
    [*] --> running: job_started
    running --> completed: success / exit 0
    running --> command_exited_nonzero: exit nonzero
    running --> command_killed: killed_by_signal
    running --> failed: error / denied
    running --> cancelled: job_stop confirmed
    running --> stopped: runtime_lost / cancelled / run_timeout
    completed --> [*]
    command_exited_nonzero --> [*]
    command_killed --> [*]
    failed --> [*]
    cancelled --> [*]
    stopped --> [*]
```

## Model-facing tools

**Jump to:** [Shell](#existing-shellbash-tool) · [`delegate`](#delegate) · [`delegate_send`](#delegate_send) · [`job_watch`](#job_watch) · [`job_status`](#job_status) · [`job_list`](#job_list) · [`job_stop`](#job_stop).

### Existing shell/bash tool

The existing shell/bash tool becomes job-capable. It is the shell job creation surface; there is no separate `shell_job` tool.

Canonical foreground shape for ordinary commands:

```json
{
  "command": "make test",
  "description": "run tests"
}
```

A streaming shell waits in the foreground by default. The usual
wait is two minutes. If the command still runs, Evener can return
a managed job ID and continue collecting output. Use `background`
to get that ID without the wait. Both paths need the same
[one-shot handling](#one-shot-runs).

Launch-and-return (immediate background) shape:

```json
{
  "command": "npm test",
  "mode": "background",
  "description": "run the test suite"
}
```

A background command owes the job journal its start record. The command does not
run while the journal still holds a refused record that the disk will not give
back. When the record fails after the process started, as on a full disk, Evener
stops the process. Either way the result is `failed` with reason `start_failed`,
names no job, and its `output` gives the reason; for a command that had started,
it also says that what the command did stands. The next background command tries
the journal again.

The direct shell schema offers no per-command timeout. [Argument
repair](../../agent/internal/toolexec/prepare.go) can drop an undeclared
`max_runtime_ms`. Use `tools.shell({command: "go test ./...", timeout_ms: 900000})`
inside `run_code` if the session offers that route and you need a
15-minute process limit. Check the cell deadline too.

The following defaults apply to a direct streaming shell. Nested
calls with a runtime override follow [separate rules](#shell-results).

- `mode="foreground"` (the default): the call runs the command in the foreground and waits up to the session command timeout (120s in stock provider profiles) for it to finish.
- A foreground shell command that completes within that wait returns inline output and is ephemeral by default: no durable `job_id` is required and it does not appear in `job_list`.
- A foreground shell command still running at the session command timeout is promoted to a durable background job: Evener returns the current bounded output/status with a `job_id`, and the normal terminal notification remains armed for the eventual terminal state.
- `mode="background"`: Evener starts the command and returns a `job_id` immediately without waiting. The terminal notification fires when it finishes.
- `mode="detached"` requires an environment that can disown the process.
  See [detached launch](#detached-launch) for the result and limits.
- Direct streaming shell jobs normally have no process deadline
  of their own. Session shutdown and explicit cancellation can still
  stop them. [Silence reminders](#quiet-shell-jobs)
  leave the process running.
- A direct foreground command that returns its final output inline
  normally needs no separate notice. A kept result inside `run_code`
  can arm a notice because the outer reply may omit the job handle.
  See [settlement](../../agent/session_tool_round.go).
- Check `status` and `reason`. In a streaming shell, `foreground_timeout`
  means the wait expired and the command moved to the background.
  A runtime limit can instead stop the command with `run_timeout`.
- To learn when a launch-and-return command reaches a state (e.g. a server printing "ready"), use `job_watch(operation="create", source=<job_id>, output_match=...)` and continue from the notification — an output-match watch catch-up-scans a job's retained output even if it already finished.

Foreground-wait bounds:

- The foreground wait is the session command timeout (`DefaultCommandTimeoutMS`, 120000 by default), clamped to `MaxCommandTimeoutMS`. Shell has no per-call wait parameter; `mode` selects foreground (wait, then promote), session-owned background, or immediate detached return where the environment supports detaching.
- These values belong to the internal [session Config](../../agent/session_config.go) (`default_command_timeout_ms` and `max_command_timeout_ms`), not job-watch policy or per-call wait arguments. The streaming runner clamps a positive wait to 1–600 seconds. These settings have no CLI flags.

The internal handler accepts `max_runtime_ms` for compatibility.
The following bounds apply at that layer.

- `max_runtime_ms` is the process-killing deadline and must be distinct from the foreground wait (the session command timeout), which only bounds how long the call waits before promoting to background.
- Positive `max_runtime_ms` values below `1000` are raised to `1000` ms. The parser applies no upper clamp; `MaxCommandTimeoutMS` clamps the foreground wait, not this runtime limit.
- Negative values are rejected before launch.
- A non-streaming execution environment cannot promote or background a command. Its buffered foreground path uses the session command timeout as a process deadline, shortened by a positive `max_runtime_ms` when smaller. Detached execution bypasses the job runtime timer.

#### Shell results

A direct managed shell renders text with a footer. For retained output,
[jobview](../../agent/internal/jobview/output_digest.go) builds the compact
digest and the bounded one-turn preview. The
[shell result](../../agent/internal/shelltool/result.go) supplies the transcript
reference. [State.Format](../../agent/internal/shelltool/format.go) adds the footer.
The JSON below
shows [`TOOL_CALL_END` state](../../agent/events/payloads.go)
for a streaming shell. The first example finishes in the foreground.

```json
{
  "type": "shell",
  "mode": "foreground",
  "status": "completed",
  "reason": "exit_zero",
  "timed_out": false,
  "exit_code": 0,
  "output": "bounded output text",
  "truncated": false,
  "total_bytes": 19,
  "output_status": "all_retained"
}
```

An explicit background command can return before any output.

```json
{
  "job_id": "job_...",
  "type": "shell",
  "mode": "background",
  "status": "running",
  "reason": null,
  "timed_out": false
}
```

A foreground command can return while still running.

```json
{
  "job_id": "job_...",
  "type": "shell",
  "mode": "background",
  "status": "running",
  "reason": "foreground_timeout",
  "timed_out": true,
  "wait_elapsed_ms": 120000,
  "output": "bounded output text",
  "truncated": false,
  "total_bytes": 19,
  "output_status": "all_retained"
}
```

`wait_elapsed_ms` measures the foreground wait before promotion.
In this tool state, `timed_out` signals promotion. Check the reason
for `run_timeout` to identify a process deadline.

Inside `run_code`, [`tools.shell`](../../agent/internal/shelltool/result.go)
returns a separate value for managed commands. Inspect `status`,
`mode`, `output`, `total_bytes`, `truncated`, and `timed_out`.
Look for `exit_code` when available and `job_id` with `transcript_ref`
for a retained job. This value omits `reason`, `wait_elapsed_ms`,
and `output_status`. Here `timed_out` can also indicate a process
deadline. Check whether the status is still `running`.

A positive nested `timeout_ms` sets a process deadline. With this
override a streaming foreground command can wait past 600 seconds.
The [runner](../../agent/internal/supervision/job/process.go) skips the promotion timer.
[Nested shell arguments](../../agent/internal/shelltool/nested.go) accept
integer limits through 1,800,000 ms and uses the smaller positive
limit if a compatibility `max_runtime_ms` also reaches it. The
outer cell or caller can still end the wait early.

Shell sandbox denials are final for that call: they do not open an approval card
or create an `awaiting_permission` job. The current escalation allowlist covers
only `read_file`, `write_file`, and `edit_file`, where a one-file grant can permit
a retry. Shell/kernel denials cannot use that grant. Inspect the denial and
[sandbox policy](../sandboxing.md) rather than waiting for a shell approval event.

#### Detached launch

Choose `mode` once. Omit it for foreground execution. To leave an
authorized service running, use `detached` only where the tool
offers it. The following example assumes an installed service,
an existing writable log directory, and absolute paths.

```json
{"command":"exec /opt/example/bin/server >>/var/log/example/server.log 2>&1","mode":"detached"}
```

```json
{"type":"shell","mode":"detached","status":"started","pid":12345}
```

The PID identifies the launched process. Even a failed command can
produce this result if the shell started. Verify readiness separately.
Keep the command in the foreground inside its new session. A second
fork can leave the PID pointing at an exited launcher. Check process
identity before stopping a service outside Evener, since the OS can
reuse a PID. Job tools accept no PID. There is no job ID, output ref,
completion notice, restart policy, or adoption by a later session.
Host shutdown or a container's cleanup policy can still end it.

[Local execution](../../agent/execenv/local_exec.go) requires Linux
or macOS and no sandbox wrapper. It checks the working directory and
cancellation before launch. It starts a new OS session, connects all
three standard streams to the null device, and omits
`EVENER_SCRATCH_DIR`. If Evener owns a temporary directory, the
child gets that `TMPDIR`. Session cleanup [leaves
it](../../agent/execenv/local_scratch.go) for a later sweep.
Otherwise the child can inherit `TMPDIR`. Keep durable files outside
both scratch and temporary storage. Detached launches bypass managed
runtime deadlines. A nested `tools.shell` request with a positive
`timeout_ms` rejects detached mode.

The launcher waits in a goroutine to reap the process. Its completion
channel lets the [end-turn warning](../../agent/jobs.go)
list live PIDs without guessing from a recycled number. The process
stays outside both the managed job table and environment cleanup.

The native direct tool uses `shelltool.DetachSupported`. It omits detached
mode if the environment has no capability reporter.

- [Session definitions](../../agent/session_tool_definitions.go)
  narrow the profile and registry fallback at construction and on an
  [environment swap](../../agent/session_env_swap.go). Read `s.env`
  directly while holding `s.mu`. A delegate uses its own environment.
- [Prompt data](../../agent/session_prompts.go), the [code mode
  summary](../../agent/internal/codemode/runtime.go), and drain guidance
  use that capability too. The system template omits the instruction
  when unavailable. `tools.describe("shell")` can still list `detached`
  because the nested parameters come from the full registry schema.
  The [ACP Full host](../../cmd/evener/serve_acp_full.go) also
  exports [registry definitions](../../agent/tools_only.go) for
  the tools it serves. Either route can list a mode the sandbox
  wrapper will refuse.
- [Call diagnostics](../../agent/internal/shelltool/handler.go) narrow the
  mode choices for repair. The registry still validates the full
  enum. A valid request that reaches a wrapped local environment
  fails with `ErrDetachUnsupported` before process creation.

Exercise both directions of a swap with
`TestShellModeDetachedFollowsEnvironment`. Check the prompt input
with `TestPromptDataDetachCapability` and process survival with
[the CLI test](../../cmd/evener/run_detached_test.go).

#### One-shot runs

After successful input, the [CLI](../../cmd/evener/run.go) asks
[`DrainJobTree`](../../agent/session_jobtree_drain.go) to finish
work before closing. Under the job manager lock,
[`job.Drain`](../../agent/internal/supervision/job/drain.go) counts live shells
and durable owner notices together so a completion cannot slip through when
its process leaves the live run registry. The manager releases its lock before
checking whether delegate attention covers that exact terminal generation.
Check queued notices, pending watch sends, delegate attention and active
children throughout the live tree. A forwarded record alone cannot keep an
ancestor waiting. Skip stopped or abandoned branches.

[`children.Drain`](../../agent/internal/supervision/children/drain.go) waits two
grace windows before giving up on a stalled delegate run. The first starts
at the recorded Stop request. Without a Stop, it starts when the parent
drains after a final answer, and productive work restarts it. A quiet yield
leaves that clock off. Delivering a notification turn restarts the second
window. Each session tracks windows for its direct children. Entering or
leaving a drain clears those windows across the live subtree, so overlapping
drains can reset each other's windows. A decision to stop waiting persists
across drains but applies only to that run, never its successor.

The drain can batch completions into an `EntryNotification` turn.
Its nonempty result can replace the earlier answer. Scan again for
work that turn started. A native delegate can likewise replace a
report during its drain. A turn without a new report normally keeps
the existing one. At drain entry after a final answer, Evener
[discards queued watch frames](../../agent/session_jobtree_drain.go)
with a warning. It keeps unseen completions. A durable watch send
can still reach a later turn.

When the only remaining work consists of this session's live
background shells, Evener checks for an [armed watch](../../agent/watch_send.go)
on each job. Explicit background commands and foreground commands
that crossed the wait limit both count. A progress tick leaves the
watch eligible. A condition match or a cleared watch ends that
protection unless another eligible watch remains.

1. Recheck the unwatched set to let completions arrive first.
2. Ask the agent to stop unneeded work, watch a finite job, or stop
   and relaunch a requested service detached where supported.
3. Warn once more if the same set remains. If the agent leaves it
   unresolved, warn and return. Close stops remaining managed jobs,
   including any watched jobs still running.

These prompts use turns as the limit. A failed housekeeping call
counts. Its text alone cannot replace the answer, though a turn
that also receives a completion can supply the result. A genuinely
running job does not trip the separate two-minute stall watchdog.
The caller's deadline still applies. A fatal initial error skips
the drain. Cancellation and errors still lead to session cleanup.
A persistent server has no one-shot escalation.

Test [delivery and follow-up work](../../cmd/evener/run_drain_test.go),
[unwatched jobs](../../agent/session_jobtree_drain_liveness_test.go),
and [fatal errors](../../cmd/evener/run_drain_error_test.go) with
scripted providers and the real session tree.

#### Quiet shell jobs

[One timer per job manager](../../agent/jobs.go)
covers live shells. The manager tracks when the goal parked in
[`job.GoalHold`](../../agent/internal/supervision/job/reminder.go).
Each run's `job.Reminders` tracks its own silence and goal check-ins.
To avoid waking an idle agent for every long
build, Evener measures silence from the latest output or, until
the first byte, launch. The first reminder falls due after 55
minutes. The second falls due 55 minutes after the first fires.
That interval leaves five minutes inside a nominal one-hour prompt
cache window. The second notice names jobs at the limit. No further
silence reminders apply until fresh output resets the count. A
heartbeat can hide a stall. Buffering can make healthy work look
quiet. Evener leaves the decision to stop to the agent or operator.

[Output](../../agent/jobs.go) advances the timestamp without moving
the timer for every chunk. After a reminder, output also clears the
silence count and reconciles deadlines. A new earlier deadline can
pull the timer forward. On firing, recheck live jobs and schedule
the earliest remaining deadline. An active goal waiting on a
background shell can also prompt up to two check-ins even if output
continues. Silence reminders can count toward that limit. Ordinary
output preserves this count. Output after both silence reminders
resets both counts. [Goal supervision](#job_watch) also accounts
for watches and jobs in the process of stopping.

A firing groups due jobs in a `watch` frame with no job ID,
`reason="long_running_jobs"`, and a fresh delivery ID. A newer
frame replaces an undelivered reminder, keeping earlier jobs still
due. Revalidation drops obsolete entries. An idle native session
can wake, and an active one can see the reminder at its next
request. A stable delegate without a lease defers the reminder to
durable attention. Retries keep its identity. Restart loses the
timer and ends lost jobs as `runtime_lost`. It can still recover
that pending attention. A live job blocks [idle retirement](../../agent/session_retirement.go)
even after the last reminder.

Use [fake-clock tests](../../agent/job_notify_consume_test.go)
to check reset, cap, replacement, and goal wakes. Check the
[client parser](../../appwire-client/typescript/steeringNotifications.ts)
before changing the frame.

### `delegate`

`delegate` starts a new stable delegate resource and child conversation. It
does not resume or steer an existing delegate. Follow-up uses `delegate_send`
with the returned `delegate_id`. To start an observer sidecar, set
`watch_parent:true`; the child can then observe its immediate parent with
`job_watch(operation="create", source="parent")` and report through `communicate` (`next="send_and_end_turn"`).

Delegates start with a **clean session** by default. Put the relevant facts,
decisions, and excerpts in the assignment whenever that gives the child enough
context. Use `fork_context:true` only for work that requires the parent's **full
context and conversation history**. The option requires the same model and
provider, including the model selected by an agent role.

A fork takes a fixed copy of the recorded conversation before the unfinished
tool round. Completed tool exchanges and images remain available; compaction
summaries determine the working context just as they do in the parent, while
the earlier conversation remains in the child's transcript. Later parent
messages are not added to that snapshot. Resuming the delegate uses its own
saved transcript.

The child keeps its own assignment, role, tools, sandbox, and delegation
allowance. Parent usage, pending deliveries, client mutation IDs, and server
continuation handles are not adopted. The assignment must still state what
the child owns, how to verify the result, and what to report back.

Canonical background shape:

```json
{
  "prompt": "Investigate the failing parser test and report findings.",
  "agent_type": "explorer",
  "model": "openai/gpt-5.5",
  "reasoning_effort": "high"
}
```

Full target shape (no `max_wait_ms`):

```json
{
  "prompt": "Investigate the failing parser test and report findings.",
  "task_list": [
    {"title": "Reproduce", "prompt": "Run the parser test suite and capture the failing case verbatim."},
    {"title": "Report", "prompt": "Report the failing input, the stack, and the smallest change that would fix it.", "type": "research"}
  ],
  "agent_type": "explorer",
  "model": "openai/gpt-5.5",
  "reasoning_effort": "high",
  "watch_parent": false,
  "fork_context": false,
  "result_schema": {
    "type": "object",
    "properties": {
      "summary": {"type": "string"},
      "files": {"type": "array", "items": {"type": "string"}}
    },
    "required": ["summary"]
  }
}
```

Defaults:

- Each `delegate` call creates one new `dlg_...` resource and child session.
- Creation returns after the descriptor and initial input are durable. It does
  not wait for a model result and rejects `max_wait_ms`.
- `delegate` does not accept `target`, `mode`, `job_id`, `delegate_id`, or `transcript_ref` for continuation.
- `watch_parent:true` grants only the created child permission to observe the immediate parent with `job_watch(operation="create", source="parent")`. It is not transitive and does not grant `delegate`.
- Delegates have no model-facing `max_runtime_ms`. Use explicit stop control when cancellation is needed.
- `result_schema`, when supplied, is a JSON Schema-like contract for terminal
  packets from the initial and resumed runs. Validation, explicit JSON null,
  and structured-result failure reasons survive in the stable aggregate and
  client projections.
- Delegate interaction is turn-based. A delegate that needs more input should
  finish with a request for that input; the parent follows up with
  `delegate_send`. Mid-turn interactive input/awaiting-input notifications are
  not guaranteed. A generation whose `last_outcome.status="completed"` ended
  normally; that does not by itself assert task success. Inspect its canonical
  terminal packet or conversation for the task-specific result.
- An observer that installs watches reports readiness through its terminal packet;
  the stable watch remains active and later frames resume the same `dlg_...`.

Model choices come from a snapshot that a session able to delegate captures once
at startup, listing the configured providers within fixed time and size bounds.
A complete snapshot that fits is listed in the `model` parameter's description;
otherwise the read-only `model_list` tool pages it. The first page's `status`
maps each captured provider to `success`, `empty-success` (the provider
listed no models), `failure`, `timeout`, or `limited` (capture bounds
dropped some models), so a failed listing stays distinct from an empty one
and healthy providers' choices remain listed. Continuation pages omit
`status`, so keep the first page's statuses while paging. Paging never lists a
provider again: a `failure` or `timeout` entry keeps that status for the rest
of the session. A resumed session captures a new snapshot.

The snapshot helps you choose a model. A usable role preference wins
even when the caller supplies `model`. If the role inherits or its
preference fails, Evener tries the caller's explicit choice, then
uses the parent when the caller omitted `model`. An explicit choice
can trigger a fresh listing. A membership error stops creation, but
a listing failure alone can leave the explicit choice in force.
The child also inherits `model_fallbacks`. Check
[delegate model selection](subagent-runtime-contracts.md#choosing-a-delegate-model)
before sending work that must stay with one provider.

Create return shape:

```json
{
  "delegate_id": "dlg_...",
  "child_session_id": "01JCHILD...",
  "type": "delegate",
  "status": "running",
  "resumable": true,
  "transcript_ref": "local:01JCHILD...",
  "model": "openai/gpt-5.5"
}
```

`delegate_id` is the only control identity. `child_session_id` is diagnostic
lineage, and `transcript_ref` is the read handle. A start failure after stable
identity mint returns that same identity plus status/reason/error; it never
creates a fallback activation JobRecord.

### `delegate_send`

`delegate_send` sends a message to one of your durable child delegate conversations by `delegate_id`. It reaches only your own delegates: a delegate reaches its parent with `communicate` (`next="send_and_continue"` for an update, `next="send_and_end_turn"` for its report), and `to="caller"` is rejected with an error that says so, at the root as well as in a delegate.

Target shape:

```json
{
  "to": "dlg_prior_or_running_delegate",
  "content": "Check whether the serializer has the same issue.",
  "max_wait_ms": 120000
}
```

Core target resolution:

| Target | Meaning |
| --- | --- |
| `dlg_...` | A durable delegate conversation owned by this session. |

`delegate_send` rejects `caller` with an error that points at `communicate`. It rejects `job_id` handles because they identify shell work, not
delegates. It also rejects `transcript_ref` handles and unsupported runtime or
legacy aliases such as `main` or `watched`.

Semantics:

- If `to` identifies a running delegate and `max_wait_ms` is unset or `0`,
  Evener injects the message into that exact generation. The return `action` is
  `steered`. A delegate already being driven or otherwise busy is refused
  `target_busy`. The injected steering turn has source `parent`, and the
  delegate's model reads
  it after the line `Message from your parent agent:`; clients label it "From
  parent". A message that starts an idle delegate opens its next generation as
  user input, as the original brief does.
- If `to` identifies an idle/resumable delegate, Evener starts its next private
  generation in the same child conversation. The return `action` is `started`.
- If `to` is a `job_id`, `transcript_ref`, unknown/unauthorized delegate,
  non-resumable delegate, or unsupported legacy alias, the call fails
  synchronously without minting another identity or JobRecord.
- One delegate has at most one open run. Admission, steering, stop, and terminal
  settlement are serialized by the stable controller aggregate.
- Target state is resolved atomically at delivery time. A race between terminal/running state and the tool call is resolved by the observed state at delivery.
- `max_wait_ms` unset (or `0`) on an idle start returns after admission. A
  positive value waits for that newly started generation's terminal packet up
  to the bounded wait. A live steer returns on delivery with `max_wait_ms` unset
  or `0`; a positive value on a still-running delegate is refused as
  `target_busy`, while a delegate that becomes idle before admission is started
  and the wait is honored. Live `delegate_send` results do not include
  `wait_ignored_reason`; the field was removed from live results and is only
  recognized when rendering historical transcripts.
- `max_wait_ms` applies to concrete delegate targets.

Watch-origin observer completion uses `communicate` (`next="send_and_end_turn"`). A delegate sends a non-terminal update without ending its turn with `communicate` (`next="send_and_continue"`); an update does not replace the observer callback or final result.

```mermaid
stateDiagram-v2
    [*] --> ValidateTarget: delegate_send(to)
    ValidateTarget --> Error: unknown / unauthorized / wrong handle
    ValidateTarget --> TargetRunning: delegate running
    ValidateTarget --> TargetIdle: delegate idle
    TargetRunning --> MessageSameRun: inject guidance
    TargetIdle --> NewRunSameDelegate: resumable
    TargetIdle --> Error: not_resumable / session_busy
    MessageSameRun --> [*]
    NewRunSameDelegate --> [*]
    Error --> [*]
```

Return shape when messaging a running target:

```json
{
  "delegate_id": "dlg_...",
  "type": "delegate",
  "status": "running",
  "reason": null,
  "running_in_background": true,
  "timed_out": false,
  "action": "steered"
}
```

A live steer carries no `transcript_ref` — the steer branch never resolves
one, and the field is omitted rather than sent empty
(`agent/delegate_send.go#delegateRuntime.send`,
`agent/internal/supervision/delegatetree/tool_format.go#DelegateSendResult`). `delegate_id` is the only
identity a steered result carries.

Return shape when starting an idle delegate's next run:

```json
{
  "delegate_id": "dlg_...",
  "type": "delegate",
  "status": "running",
  "reason": null,
  "running_in_background": true,
  "timed_out": false,
  "action": "started",
  "transcript_ref": "local:01JCHILD..."
}
```

Once a resumed generation is dispatched its `transcript_ref` is set and
stable for that generation, so `delegate_id` + `transcript_ref` together are
the result's identity whenever a `transcript_ref` is present at all.

`delegate_send` accepts a delegate ID owned by the caller. Other targets,
including shell `job_id` handles, return the bare tool error
`not_controllable: delegate`, with no result JSON or target ID in the error.

- Results identify the delegate with `delegate_id` and, once available,
  `transcript_ref`. They contain no job ID fields.
- Starting an idle delegate returns `action: "started"`. With a positive
  `max_wait_ms`, a reply received within the wait returns `action: "completed"`,
  `running_in_background: false`, `output`, and `structured_result`. If the wait
  expires first, the result keeps `action: "started"` and adds `timed_out: true`
  without reply content. Only the wait has ended; the delegate is still running.
- A reply collected by a positive wait is delivered whole while its complete
  formatted text — the report plus any `earlier_results` — fits 50,000
  characters (`delegateReportWholeMaxChars`). Past that budget the delivered
  text is the registry's tail cut, keeping the last 50,000 characters, and the
  complete reply is retained as an `artifact:<id>` capability the result names
  with its `read_transcript(transcript_ref=...)` recovery line; the earlier
  results lost to the cut are searchable there too. When retention is
  unavailable the result keeps the tail with a `retention_failed` marker
  instead, and the delegate's own session `transcript_ref` remains the recovery
  route. This bounds only the synchronous waited reply; asynchronous
  notifications keep their own bounds.
- `max_wait_ms` is silently capped at 60000 ms. Delegate creation accepts no
  wait argument and rejects it with
  `invalid_request: delegate creation does not accept max_wait_ms`.

### `job_watch`

`job_watch` creates, lists, inspects, or clears standing triggers. A watch is
owned by the session that creates it. Create names the observed `source`; when a
condition matches, Evener delivers a bounded notification/frame back to that
watcher. There is no model-facing `send` object.

Operations:

- `operation="create"` requires `source` for an ordinary watch.
  Timers default to `self`. Manager hub watches use `hub` instead.
- `operation="list"` takes no source or watch ID.
- `operation="inspect"` requires `watch_id`.
- `operation="clear"` requires `watch_id`.

Sources:

| Source | Meaning | Authorization |
| --- | --- | --- |
| `self` | This session's public events | Always allowed, subject to loop guards |
| `parent` | Immediate parent session's public events | Only inside a native child created with `delegate(watch_parent:true)` |
| `dlg_...` | A running direct native delegate's bounded public events | Allowed when the delegate is controllable by this session; binds its current generation and ends with it, recreate for the next run |
| `job_...` | A shell job's output or progress | Allowed when the job is owned by this session or a live descendant session |

A background shell normally notifies its owner when it finishes.
The [live job manager](../../agent/job_shell.go) can forward events to
make a job visible to an ancestor without waking it. Reading a transcript
creates no watch.

Ask the owner to relay results. For an ACP child, use its report
or [read retained output](#reading-job-output) by job ID. Only
[native delegate relationships](../../agent/watch_runtime.go)
support `parent` and `dlg_...` watches.

To observe shell completions on either session source, include
`job.notification` in `events`. Recheck your target after registration
and on every signal, even when the frame names another job.
The watch skips earlier events and [keys pending frames by
session](../../agent/watch_runtime.go). A later completion can
replace one you haven't received yet.

A [concrete shell source](../../agent/internal/supervision/watch/request.go) rejects
`events`. Use `output_match` or `progress_interval_ms` for that
job. A [Manager hub watch](#manager-observation-evidence)
observes the session's replies and state changes. A direct
delegate can return a report inline, queue one, or finish
quietly. See the [outcome table](#status-and-reason-model).

Output-match shape:

```json
{
  "operation": "create",
  "source": "job_...",
  "output_match": "(?i)(ready|blocked|needs input)"
}
```

Periodic-progress shape:

```json
{
  "operation": "create",
  "source": "job_...",
  "progress_interval_ms": 300000
}
```

Filtered parent observer shape:

```json
{
  "operation": "create",
  "source": "parent",
  "events": ["assistant.tool"],
  "event_filter": {
    "tool_name": "read_file",
    "status": "ok"
  }
}
```

Clear an existing watch:

```json
{
  "operation": "clear",
  "watch_id": "watch_..."
}
```

Trigger fields:

- `output_match` is level-triggered: it fires once at attach if the shell job's already-retained output contains a match, then again as appended output matches the regex. It requires a concrete `job_...` source; `output_match` on a session/delegate source fails `invalid_request`.
- `progress_interval_ms` fires periodically with bounded progress/excerpt metadata even if no match occurred. The first tick fires, as do ticks with new output or a stopping or finalizing target. A quiet tick advances the cadence without waking the model. The output baseline advances when a tick fires, even if its send still awaits delivery. This is a separate progress trigger, not an event-frame modifier. On a session source `progress_interval_ms` is refused; a timer uses `repeat_seconds` and fires regardless of output.
- `events` selects session event kinds to include in the watch frame. `events: ["*"]` means all visible event kinds allowed by caller permissions and filtering. The shipped vocabulary is `assistant.tool`, `communicate`, and `job.notification`. Plain assistant prose is an internal transcript/UI event and is not watchable through `job_watch`.
- `event_filter` narrows event watches before any delivery is recorded. In v1 it applies only to `events: ["assistant.tool"]` and supports exact `tool_name` plus `status` (`"ok"` or `"error"`). Non-matching events do not create a delivery, pending row, notification, or observer wake. Assistant-tool frames include the resulting `status` plus the original tool `arguments_json`, so an observer can usually decide from the delivered frame before using audit tools.
- `every` gates event delivery: `every: N` fires on each Nth occurrence of the watched event kind, for example `events: ["communicate"], every: 3` for every third result-tool message. `every: 1` is the semantic default and reads as unset, whatever `events` contains. `every > 1` is valid only when `events` names exactly one concrete kind; supplying it with zero, multiple, or wildcard (`"*"`) kinds fails `invalid_request`.
- Session event watches that set `events` use `event_filter` and optional `every` for precision. Combining session `events` with `progress_interval_ms` fails `invalid_request` because periodic progress is a different trigger mode.

For cross-session session sources such as `parent`, omitting trigger fields means
deliver all bounded public watch frames for that source. A stable delegate
source records its `dlg_...` identity and binds the exact current private
generation, so a later run cannot be mistaken for the watched one. For shell
jobs, create requires an output or progress trigger. For `self`,
choose session events or a timer.

Observer/sidecar pattern:

```text
1. Parent starts a child with delegate(watch_parent:true).
2. The child creates job_watch(operation="create", source="parent", ...).
3. Matching parent frames are delivered to that child.
4. The child sends updates with `communicate` (`next="send_and_continue"`) while it watches and reports its findings with `communicate` (`next="send_and_end_turn"`).
5. The parent treats that communicate as the observer callback and finishes from it.
```

Observer sidecars are composition, not a separate model-facing observer tool.
Use `delegate_send(to=<delegate_id>)` for parent-to-child follow-up and
`communicate` (`next="send_and_continue"`) for a non-terminal update to the parent.
An update makes no terminal claim. Stop can still accept an earlier reply
and end the turn before the observer installs its watch. Have the parent
wait for a readiness report with the registered `watch_id`. Send the
observer's final report with `next="send_and_end_turn"`.

A wait on a running job uses
`log_quietly_and_end_turn`. That note stays in the observer's history.

A [communicate frame](../../agent/internal/supervision/watch/frame.go) carries the message
excerpt, `end_turn`, and the truncation flag. Treat `end_turn` as the
sender's request. Only the Manager observation can tell you whether
the terminal message won. A successful quiet yield produces no
communicate frame. Both `assistant.tool` and `*` skip the successful
quiet result. The `assistant.tool` counter stays put. A failed tool
call can still match.

Practical observer guidance for agents:

- Start the observer with `watch_parent:true` when it needs to observe the parent.
- In the observer, call `job_watch(operation="create", source="parent")`
  for the default stream. Use `events` to select event kinds or
  `event_filter` with `events=["assistant.tool"]` to narrow tool events.
- The [delegate handle](../../agent/internal/supervision/delegatetree/delegate_tool.go) says
  nothing about watch readiness. Have the observer report `watch_id`
  after `job_watch` succeeds. Wait for that report before acting.
- Send an update with `communicate` (`next="send_and_continue"`) only when the parent needs to know something or act: it reaches the parent and may wake it.
- Report the observer result with `communicate` (`next="send_and_end_turn"`). That terminal communicate is the callback to the parent. The parent receives it as that observer delegate's ordinary terminal frame — a `<delegate-notification delegate_id="dlg_..." kind="report">` block carrying the result packet — which arms delegate attention and wakes the parent.
- Name the event, the fields to read, the action to take, and when
  to stop. A [tool frame](../../agent/internal/supervision/watch/frame.go) can include
  `call_id`, arguments, status, and an output or error excerpt.
  [Stable delivery](../../agent/watch_send.go) strips
  `delivery_id` lines. Look up delivery IDs with `evener doctor watches`
  on the source. See the [triage exercise](../../test/scenarios/sidecar-test-triage-shell-frame.md).
- A watch-origin observer delegate's terminal `communicate` (`next="send_and_end_turn"`) is delivered to the parent as that generation's owner notification; there is no separate observer-callback frame and no suppression of the owner notification. Other typed terminal notifications remain lifecycle confirmations, not additional watch frames. Clear long-lived session watches before continuing a free-form conversation when later acknowledgements should not themselves be observed.

Rules:

- A notification-armed shell job or a queued delegate packet supplies
  typed owner attention, subject to duplicate suppression. An inline
  result goes to its waiter. Neither delivery requires `job_watch`.
- An `armed` watch matches events. An `ended` watch cannot match again, but
  delivery of a frame already recorded in the journal can outlive the watch.
- For an already-terminal owned concrete shell job, two pure watch shapes support terminal catch-up instead of installing a live watch: an `output_match`-only `job_watch` (no `events`, `every`, or `progress_interval_ms`) performs a one-shot catch-up scan of retained output (the same windowed scan and window bound as a live watch's attach scan), returning `terminal_catchup=true`, `watching=false`, `fired=true` with a frame/notification on a match or `fired=false` on none, the terminal `status`/`reason`, and `transcript_ref`; a pure `progress_interval_ms` `job_watch` (no `output_match`, `events`, `every`, `event_filter`, or timer fields) returns a non-error terminal catch-up with `terminal_catchup=true`, `watching=false`, `fired=false`, the terminal `status`/`reason`, and `transcript_ref`, without emitting a progress tick. Finalizing jobs, forbidden nested-owned terminal jobs, and any other condition or mixed trigger shape on a terminal target still fail synchronously with `target_terminal`. Unknown or no-longer-retained concrete job targets still fail synchronously with `target_not_found`.
- `job_watch(operation="clear", watch_id=...)` does not stop the watched job. Clearing is by `watch_id`, is idempotent, and returns a no-op success (`watching:false`) when the watch is already inactive, unknown, or was auto-removed because the source reached terminal state. The caller never has to reconstruct the original source/condition identity.
- `job_watch` fails synchronously with `source_not_watchable` or `target_not_watchable` for sources the caller is not allowed to observe. A concrete descendant job can be watched by forwarding the watch install to the live owning descendant while keeping the ancestor as receiver. Parent, sibling, unrelated, closed, or non-live sources are not watchable unless explicitly granted.
- A watcher may observe the events it generates itself. A `self` source on a self-generated kind (`assistant.tool`, `communicate`, including via `["*"]`), delivering back to the same session, installs and returns `watching:true`; nothing is rejected at creation for being a potential feedback loop. The loop is bounded at runtime instead, by three mechanisms: a self-influenced frame is prefixed with a gradient notice telling the receiving turn how deep it stands in its own influence (`↳ this turn responded to your last message.`, sharpening to `↳ you're ~N exchanges deep responding to your own influence — consider disengaging.`); a send descending from too many delivered self-influenced priors is dropped as `runaway` instead of delivered, and a no-send fire descending from as many of the watch's own fires is dropped the same way: on either rail the first drop queues one runaway notice, which carries the triggering lineage and is not itself a fire, and every later fire descending from that stopped chain drops silently however long its lineage grows (the watch stays armed, and a fire from outside the chain delivers again); and while the receiver has not taken a send watch's frame, a newer frame for the same watched identity replaces it, so a watch that keeps firing at a busy receiver leaves one frame per identity rather than a backlog. Parent-source sidecars are cross-session and are not self-influenced by this rule at all.
- A shell watch ends when its job finishes. A delegate watch follows one run,
  including when `parent` names a delegate. Register a new watch for a later
  run. A root `parent` has no delegate run. Session-level watches last until
  their configured scope ends or the session closes.
- When a delegate run succeeds, fails or ends without a reply, a watch that
  delivered a frame or still owes one ends quietly. A final or coalesced
  frame counts. Otherwise the original receiver gets one
  watch-end notice identifying the watch, delegate and run. A filtered or
  suppressed event can leave the watch silent. Clearing or replacing the watch
  before the run ends cancels this promise.
- The notice follows the run's ordinary result to that receiver, even if the
  receiver is busy. It adds no callback or result. If a nested receiver's
  transcript is missing, restore defers delivery until it classifies the
  receiver. Only permanent closure lets it record the exact send as dropped.
- A structured terminal shell notification names `read_transcript(transcript_ref="job:<job_id>")`. Delegate attention names `delegate_id` and the child session transcript ref, never a job read. References do not widen list/status/stop/watch scope.
- `SessionMeta.ObservedBy` can retain historical observer IDs.
  Doctor reads them for `tree --observers`. Do not infer an active
  subscription or a right to watch from this list. The job reader
  needs neither a grant record nor an observer link.
- The watch journal preserves registration configuration, pending/coalesced send
  deliveries, acknowledgements, and end records. On job-manager restore, pending
  sends are recovered. Active registrations without a delegate run binding end
  with `runtime_lost`. Future observation and timer ticks require a new
  registration, including for saved repeating timers. Callback closures remain
  process-local.
  A send generation that has already spoken can omit an individual restart-end
  notice; its pending deliveries still follow the durable-send recovery path.
- Already-fired parent-watch frames are durable until delivered, replaced by a newer frame for the same durable key, evicted by watch cleanup, or dropped with a caller-visible diagnostic on hard/non-resumable failure. The durable key includes the `watch_id`, visible session, configured watch source/target, receiver identity, resolved watched identity, and watch generation.
- `job_watch(operation="clear", watch_id=...)` is the model-facing unwatch operation; there is no separate unwatch tool.

#### Registration and timers

Non-timer watches allow one active configuration per
`(watcher_session_id, source identity, receiver identity)`.
An identical create is idempotent. Changing the conditions for that same
identity replaces the existing watch and reports `replaced_existing=true`.

**Timers are additive:** every timer create adds an independent watch, even with
identical arguments. To replace a timer, clear its `watch_id` and create another.

The [job manager](../../agent/watch_runtime.go) guards each registration's
[`watch.Clock`](../../agent/internal/supervision/watch/clock.go) under its lock.
Condition deliveries never shift the cadence. If recording a one-shot's end
fails after it fires, the manager retries only the end. The timer cannot fire
again or keep the runtime resident.

A timer that a delegate armed for itself fires while the delegate rests, as often
as it would while the delegate runs. Until it has fired for the last time, was
cleared, or was ended by a Stop or by a failed run of the delegate, it counts as
work of the delegate, like a running background command, and keeps the delegate's
runtime resident (see
[Capacity and discovery requirements](#capacity-and-discovery-requirements)). A
run fails here when its error stops the delegate's automatic turns, such as a
provider refusal or used-up retries: no timer could wake the delegate then, and a
message still resumes it. A run that finished normally or ran out of budget
leaves its timers armed. The delegate still reads as idle and holds no running
slot. No other watch keeps a runtime: a resting delegate's own event watch can fire only when one of its
background commands ends, and the running command holds the runtime itself. A
watch another session receives does not hold the delegate it observes.

#### Output matching

- `output_match` is a Go/RE2 regular expression over the watched job's retained output
  at attach and then output appended while the watch is active.
- Matching uses the raw byte stream through a rolling 4096-byte window, not
  assembled lines. Output needs no newline, and chunk boundaries do not lose
  matches. A single match may be at most 4096 bytes; longer matches are not
  reported. The excerpt is the line where the match begins, capped at 4096 bytes
  and newline-free.
- Each occurrence fires once, even if its matched span changes as the window
  moves. A second token inside an already-reported open-ended match counts as
  part of that match, not a new occurrence. Prefer `READY` over `.*READY.*` when
  every occurrence matters.
- Regex matching is case-sensitive by default; use inline flags such as `(?i)` or
  `(?i:plugh)` for case-insensitive matching.
- Go/RE2 syntax is leftmost-first and excludes backreferences/lookaround. `.` does not
  match newline unless `(?s)` is used.
- Patterns use multiline mode: `^` and `$` anchor at newlines and at the scan
  window's edges. Thus `^ready$` can fire before `ready` has a newline, and `^`
  can match within a line longer than the window. Attach scans use a fixed
  stride; live scans follow writes. Their different edges can produce different
  anchored matches. Do not use `$` as proof that the output line is complete.
- CRLF output is handled by treating the `\r` of a `\r\n` pair as a line end, so `$`
  works on Windows-style output. RE2 defines `^` and `$` by the same byte, so on a CRLF
  stream a bare `^$` also sees one empty line per line ending, and a pattern matching a
  literal `\r\n` cannot match. Match line content, not line terminators.
- Invalid regexes fail synchronously at watch creation time.
- Preview-window eviction must not lose matches in output retained at attach
  or successfully appended while watching, including tokens across the attach
  boundary. The scan-window and regex limits above still apply.

#### Delivery and limits

- Event frames and output excerpts are bounded and filtered before notification or
  observer delivery. Implementations may apply redaction/scrubbing for cross-session or
  observer delivery, but this contract does not promise perfect secret detection;
  callers must not treat frames as guaranteed secret-free.
- Concrete jobs support `progress_interval_ms`, clamped to 1000–3600000.
  Omitted or zero means no periodic progress; negative values fail
  `invalid_request`. Session event watches use `events`/`event_filter`, not
  periodic progress.
- Timers use `self` with `after_seconds` (60–86400) or `repeat_seconds`
  (60–3600). Out-of-range values fail rather than clamp; zero or null means
  absent. Timers require a persistent session and are refused in one-shot CLI
  runs where the process exits with the turn. Each source job manager may hold
  at most eight live timers.
- Each source job manager may hold at most 32 live watches in total, including
  timers. Creating a new watch at that cap fails `invalid_request` with
  `too many watches (32 live); clear one first`. Reconfiguring an existing
  non-timer key does not grow the set. Receiver-visible watch lists can exceed
  32 because they also include watches held by descendant source managers;
  the cap applies separately to each manager.
- An optional `note` labels any watch and accompanies every fire.
- Integer arguments to `job_watch` (`every`, `progress_interval_ms`, `after_seconds`,
  `repeat_seconds`) must be integral JSON numbers; strings and fractional numbers fail
  `invalid_request` rather than being silently ignored.
- Match/event/progress notifications are batched/throttled. Multiple triggers may be
  coalesced. For parent-watch observer frames, coalescing is latest-frame-wins by
  durable key and must not turn a matched condition into silence: Evener either delivers
  the current pending frame, replaces it with a newer pending frame for the same key, or
  emits a caller-visible diagnostic for hard failure.
- Replacing a pending frame releases its claim on the receiver, so the old frame
  no longer holds up stopping the receiver or closing its tree. An in-flight
  delivery keeps its claim until it finishes. If replaced, it stands down without
  an error, unless the receiver already took the frame and only acknowledgement
  remains to retry.
- A watch has no lifetime delivery cap: it lives until its target ends or it is
  cleared, however many times it fires. What bounds a busy watch is its `every`
  setting (only each Nth matching event fires), the runaway guard (a fire
  descending from too many of the watch's own delivered fires is dropped as
  `runaway`, on both the send and the no-send rail), and folding while the
  receiver is busy: an undelivered
  send frame is replaced by a newer frame for the same watched identity (latest
  frame wins), and an undelivered repeat-timer tick absorbs later ticks of the
  same timer. A no-send watch's condition notifications and job progress ticks
  are not folded; each queues one. A quiet progress tick coalesces before
  queuing and counts no delivery. Owned background shell jobs hold an active goal as waiting
  on a future wake while their automatic reminder budget remains (or
  while stopping or finalizing). While a goal is parked on a background shell,
  the job timer also delivers bounded check-ins on the same 55-minute cadence
  even when ongoing output keeps resetting the silence clock, while non-goal
  sessions keep silence-only reminders. Once a shell exhausts its automatic
  reminder budget, a coalesced progress watch that has already fired over
  a quiet target does not hold the goal; the goal's continuation and its
  no-progress breaker run, and the next tick that carries output (or job exit)
  still wakes the session. A watch that has not fired its first tick, one
  whose target has new output since the last fire, and a target that is stopping or
  finalizing all still hold.
- Under the job manager lock, the
  [watch registry](../../agent/internal/supervision/watch/registry.go)
  owns active and detached watches without a lock of its own, and each watch's
  [`watch.Accounting`](../../agent/internal/supervision/watch/accounting.go)
  counts matches separately from deliveries. Only delivered conditions count
  toward the hourly backstop. A send frame counts once at settlement, even
  when it combines several matches. Past 60 condition deliveries in an hour, a
  `<system-notification>` gives the count and explains how to throttle the
  watch (`every`) or clear it. One frame reserves the notice and reuses its
  count on retry. Deliveries continue unchanged, with at most one notice per
  watch per hour. Periodic ticks count in `job_list`'s `deliveries`, but not
  toward the backstop.
- A caller-send frame is delivered to the model at most once. When the frame has
  reached the transcript but recording it delivered fails, the rail retries only
  the recording on its next pass; it does not render the frame again. A frame
  that never reached the transcript stays pending and is retried
  (at-least-once). A transcribed frame whose delivered record still fails after
  three retries is settled in memory only, so a journal that keeps refusing the
  record cannot keep the notification rail busy. The [watch ledger](../../agent/internal/supervision/watch/ledger.go)
  tracks transcribed frames in memory, so a restart after the transcript write and before
  a persisted delivered record can show that frame once more.
- Terminal notification ordering: flush any queued watch notification/frame for a
  concrete job, then deliver the terminal notification. Both are facts about the same
  completion, so they arrive in one notification turn, watch settlement first.
- If no watch condition is supplied (`output_match`, `events`, `progress_interval_ms`,
  `after_seconds`, or `repeat_seconds`) for `operation="create"`, the tool fails unless
  the source is a granted cross-session session source such as `parent`, where the
  default is the bounded public frame stream.

A new shell watch can return this result.

```json
{
  "watch_id": "watch_...",
  "source": "job_...",
  "watching": true,
  "output_match": "(?i)(ready|blocked|needs input)",
  "progress_interval_ms": 300000,
  "replaced_existing": false,
  "fired": false
}
```

`replaced_existing` and `fired` are always present, explicitly `false` when they did not happen — `fired` is `true` only for an attach scan or terminal catch-up that matched (§7.1).

The create result's one-line text names the trigger it installed: a job progress watch reads `progress_interval_ms 300000ms`, a timer reads `after 600s` or `every 300s`, and any watch's `note` follows as `note: ...`.

```mermaid
stateDiagram-v2
    [*] --> Unwatched
    Unwatched --> Watched: job_watch(operation=create, source, condition)
    Watched --> Watched: duplicate idempotent / replacement update
    Watched --> ConditionMet: output / event / progress trigger
    ConditionMet --> NotifyWatcher: deliver bounded frame/notification
    NotifyWatcher --> Watched: delivered/coalesced
    Watched --> Expired: concrete job terminal / scope ends
    Expired --> [*]
```

### `job_status`

Use `job_list` to find visible work. To inspect one resource,
pass its shell `job_...` or native delegate `dlg_...` ID as
`job_id`. For evidence, give the returned `transcript_ref` to
[`read_transcript`](../tools/transcripts.md). Neither operation
waits for the job to finish.

A running shell can return this [status](../../agent/internal/supervision/delegatetree/tool_format.go).

```json
{
  "id": "job_...",
  "job_id": "job_...",
  "type": "shell",
  "kind": "shell",
  "description": "Build the command",
  "status": "running",
  "phase": "process_running",
  "running_for_ms": 12000,
  "quiet_for_ms": 4000,
  "started_at": "2026-06-23T10:31:14Z",
  "last_event_at": "2026-06-23T10:31:22Z",
  "transcript_ref": "job:job_..."
}
```

- A shell's `description` falls back to the command, then the task.
  Treat it as private. Optional fields such as `exit_code` and
  `reason` can be absent. A terminal shell omits `phase` and
  replaces running and quiet times with `duration_ms`.
- Shell quiet time starts at the last observed activity or,
  without one, at launch. A reloaded terminal record can use
  `ended_at` for `last_event_at`. A delegate with an open run
  measures quiet time from its latest observed activity or run
  start. A long interval alone cannot establish a stall.
- A delegate returns `id` and `type`. Read its `phase`, `task`,
  `resumable`, and session `transcript_ref`. The `needs_attention`
  flag means the delegate has input it can process. It can be
  true even when `status` is `idle`. Check `last_outcome` for
  the latest settled run. A [quiet finish](../subagent-management/11-delegate-resource-model.md#one-exact-finalizer)
  can leave the parent with no new report.

[Repeated reads](../../agent/session_tool_registry.go) of a running target
can fail with `evener did not execute this call:`. Evener compares
status and phase. For a delegate it also compares the attention flag
and activity report count. Elapsed time makes no difference. A
notification for that job, a self-timer wake, or a changed comparison
allows a new read. A delegate attention report resets the comparison
for delegates. Finished work remains readable.

When the owner reads a shell's final status, [the tool
round](../../agent/session_tool_round.go) can consume the pending
completion notice. If a transcript writer is attached, Evener first
checks that it saved the result. A write failure can leave the notice
pending. An [ACP tool host](../../agent/tools_only.go) without a
writer skips that check. Reading a child's status as an ancestor does not
consume that child's notice. Reading delegate status leaves the
delegate's report alone.

If a lookup fails, check the ID against visible work in `job_list`.
A transcript reference alone cannot authorize a status read. With
no independent work left, yield quietly only if this session can
receive a wake. See [job watches](#job_watch).

A running delegate can return the following fields.

```json
{
  "id": "dlg_...",
  "type": "delegate",
  "status": "running",
  "phase": "running",
  "task": "Investigate parser failures",
  "agent_type": "explorer",
  "resumable": true,
  "needs_attention": false,
  "transcript_ref": "local:01JCHILD...",
  "run_started_at": "...",
  "latest_activity_at": "...",
  "running_for_ms": 12000,
  "quiet_for_ms": 4000
}
```

### Reading job output

Pass the full `job:job_…` ref to `read_transcript` to inspect a running
or finished shell job. Use the delegate's session `transcript_ref` for its
conversation. A `dlg_…` ID never goes after `job:`.

| Need | Arguments alongside `transcript_ref` | Result |
| --- | --- | --- |
| Check the command and its latest output | None | Markdown with status, reason and command when available, `total_bytes`, any `dropped_bytes`, and bounded output. Check `meta.truncated`. |
| Read retained bytes | `offset_bytes` | Up to 16 KiB. Decode `page.data` according to `page.encoding` (`utf8` or `base64`). Read the lifetime total from `page.total_bytes`. |
| Find earlier matches | `output_match` with optional `context_lines` and `offset_bytes` | Bounded RE2 search over lines. Check `total_bytes`, `search_complete`, and any `skipped_oversized_lines`. |

Use `continuation.offset_bytes` to fetch the next raw page or continue
an incomplete search with the same pattern and context. Stop searching
when `search_complete` is true. A running job can still supply a
continuation for an unfinished line. Save that offset until more bytes
arrive or the job ends. Repeating it immediately can return the same
offset.

Check `retained_start_bytes` and `job_status` (`running` or
`terminal`). Offsets count bytes since the job began. A field such as
`dropped_bytes: 8192` means the first 8 KiB are gone. Start a raw read at
8192 in that case. Rendering alone can also shorten a reply without
discarding any stored bytes. An explicit `format: "markdown"` leaves
all three operations unchanged. Omit other formats, `range`, and
`expand_turn` for jobs.

A read takes a snapshot. It neither acknowledges a notification nor
waits for data. The normal terminal notification tells the owner when
work finishes. Use `job_watch` with `output_match` to wake on a future
match when the caller can watch that job. A search of retained bytes
installs no watch.

#### Who can read a job

Treat the local account and its state home as a shared confidentiality
boundary. With the exact ID, a session can read retained output from
another local session, including a parent, sibling, or deeper descendant.
A structured `job.notification` watch frame carries status and byte
count. Its `read with:` line gives the reader the job ref. The frame
does not grant access. Clearing the watch ends future observation and
leaves the same local read policy in effect.

Keep discovery, supervision, and control separate. Reading an ancestor's
output does not make its job a valid target for `job_status`, `job_stop`,
or a live `job_watch`. Permission to watch the `parent` session covers
session events. It does not authorize an output subscription on each of
the parent's jobs. An ordinary local ref cannot address a remote store.

#### Resolve a local ref

1. [Validate the job ID](../../identifier/job.go). It has 39 characters
   made up of `job_`, the owner's 22-character session ID, an underscore,
   and a random 12-character base62 suffix. Keep the suffix visible when
   abbreviating jobs from one session. Use the complete ID for lookup.
   The parser rejects older shapes. It never searches for a replacement
   ID or migrates stored jobs.
2. [Find the owner's journal](../../agent/internal/jobview/local_lookup.go) at
   `<state-dir>/sessions/<owner>/jobs.jsonl`. Fold the journal and
   verify the exact ID and owner. A match in the current project wins.
   A forwarded event elsewhere cannot stand in for the owner's record.
3. On a miss in a standard project directory, inspect the same owner
   path in sibling projects, including legacy directory names. A flat
   state directory has no sibling search. Multiple sibling matches are
   ambiguous. The reader counts up to 256 directory entries, including
   the current project and entries it skips. One more entry yields
   `lookup_limit_exceeded` even with one candidate. A valid match can
   survive an unreadable sibling. With no match, the first such error
   takes precedence over a simple miss.
4. Derive `jobs/<job_id>.log` beside the journal. Ignore any absolute
   output path in the record. Check for a regular file, refuse symlink
   substitutions along the protected path, and validate the open file's
   identity. Keep the state root trusted. The file checks do not isolate
   processes running under the same account.

Before resolving the [retained log](../../agent/internal/jobview/retained.go),
the [transcript tool](../../agent/internal/transcripttool/job.go) asks the
[live owner](../../agent/session_tool_registry.go) to flush pending output
metadata. For a job in another process, the reader sees only the published
window. The journal reader
tolerates an incomplete last line without repairing it. For terminal
jobs, the published total must agree with `output_bytes`. A snapshot
read that reports a concurrent change reopens once. A second change can
give `output_changed_during_read`. Missing or pruned bytes can give
`output_unavailable`. An offset beyond the end is an invalid request.

When changing the reader, test current-project precedence, legacy
siblings, ambiguous and over-limit searches, a closed owner, and a
running writer. Exercise pruning and a repeated snapshot race. Pair
a successful foreign read with a control operation the reader cannot
perform. Keep the lookup on the exact owner path so the cost stays
independent of the number of sessions in each project.

### `job_list`

`job_list` returns one unified `items` view over shell JobRecords and stable
delegate aggregates, optionally filtered by status/type. For each job ID,
[jobview](../../agent/internal/jobview/selection.go) prefers the live record
before filtering. If the live record no longer matches, its stored copy stays
hidden. The tool applies the offset and limit once, after combining and
sorting shell and delegate rows.

[`job.Listing`](../../agent/internal/supervision/job/listing.go) snapshots
live jobs before selecting journal rows. If a running job started after
that snapshot, the listing refreshes its live fields after releasing the
store lock. A page read reports a journal error to its caller. Detailed
status can still show live jobs when the journal is unreadable.

Target shape:

```json
{
  "status": ["running", "idle", "completed", "failed", "command_exited_nonzero", "command_killed", "exhausted", "cancelled", "stopped"],
  "type": ["shell", "delegate"],
  "limit": 50,
  "include_nested": false
}
```

Rules:

- Default `include_nested=false`.
- Default `limit=50`; maximum `limit=100`. Omitted uses the default. Values above the maximum are clamped downward. Values `<=0` fail `invalid_request`.
- Results are sorted by latest activity descending, then by typed `id` ascending.
- Use `job_list` to recover known `job_...` / `dlg_...` identities and inspect
  durable state. Do not call it repeatedly to wait for completion.
- The owning session can list its own jobs.
- A parent session may list nested jobs owned by delegate child sessions only when those jobs have been forwarded into parent-visible durable job records.
- Delegate items come directly from the stable aggregate and contain
  `id=dlg_...`, descriptor/task/model/lineage fields, status/outcome/timing,
  resumability, exhaustion diagnostics, and child `transcript_ref`; they contain
  no activation job aliases. `delegate_send` uses the same resumability state.
- Shell items contain both `id` and `job_id=job_...`, process/output metadata,
  and typed `parent_delegate_id` when a delegate owns the shell.

The model-facing text uses single-line previews of names and descriptions (or
the shell command when no description is present). Each preview is at most 200
Unicode code points, including its omission indicator. Whitespace is collapsed
only after taking that bounded prefix. The renderer shrinks previews further to
fit the registered character budget, normally 20,000, while keeping selected
identities, ordering, pagination, fixed metadata and watch information intact.
It does not change the structured `items`, stored descriptors or full briefs.
Use the existing detail and transcript reads for complete evidence, subject to
their own output limits.

If the fixed content alone exceeds the character budget, the renderer omits
previews and leaves truncation and full-output recovery to the tool registry.
Line-limit overrides still apply. A nonpositive registered character limit
removes the page cap, but keeps the 200-code-point preview bound; configuration
overrides accept only positive limits. The registry's repeat-call guidance is
appended after output limiting and can exceed the page budget.

Good inventory example:

```json
{
  "status": ["running"],
  "limit": 20
}
```

Bad polling anti-example:

```text
Bad: job_list -> job_list -> job_list waiting for a job to finish.
```

Return shape:

```json
{
  "items": [
    {
      "id": "dlg_...",
      "type": "delegate",
      "status": "running",
      "description": "Investigate parser test",
      "owner_session_id": "01JPARENT...",
      "transcript_ref": "local:01JCHILD...",
      "resumable": true,
      "started_at": "...",
      "last_activity": "..."
    }
  ],
  "count": 1,
  "watches": [
    {
      "id": "watch_1",
      "source": "job_...",
      "condition": "output_match: ready",
      "deliveries": 0,
      "created_at": "..."
    }
  ],
  "recent_watches": [
    {
      "id": "watch_0",
      "source": "job_...",
      "condition": "output_match: ready",
      "deliveries": 2,
      "end_reason": "auto_removed_terminal",
      "ended_at": "..."
    }
  ],
  "delegation_allowance": 2
}
```

Rows are lean for scanning: inapplicable fields are omitted,
`visible_to_session_id` stays internal, and `owner_session_id` matters mostly in
tree walks. Detail comes from `job_status(job_id=...)`, then the typed transcript
ref (`job:` for shell, session ref for delegate).

- `delegation_allowance` reports the calling session's current recursive-delegation budget: the largest value it may grant a child is one less (see Delegation allowance). It is reported exactly when some legal grant lets the child delegate — the default grant `max(0, own-1)` is positive — and omitted otherwise (a leaf with no `delegate` tool, or a budget that can only grant `0`, a no-op knob), so an agent sees a meaningful budget without re-reading its system prompt and the field's presence matches the roster and the delegate schema.
- `watches` enumerates the session's currently active watch configurations (the same set `job_watch` installs), so an agent can re-orient on what it is already watching without re-deriving it. Each entry carries a stable `id` (preserved across an idempotent re-configure; a replacement gets a fresh `id`), the public `source`, a one-line `condition` summary of the watch's trigger (`output_match: <regex>`, `progress_interval_ms`, `after_seconds: N` or `repeat_seconds: N`, or `events` with an optional `every N`, plus a `note:` part for any watch that carries one; `inspect` and `list` render the note through that summary, which bounds the note at the same 2,048 characters storage keeps, so a stored note always shows in full), `deliveries` (model-facing deliveries so far), and `created_at`. Receiver-owned watches are visible to the receiver, not to the descendant manager that physically observes the source. Drain-only residue from already-terminal watched jobs is not listed. `watches` rides with the result when non-empty (omitted from the lean scan when there are none); it is not subject to the job list's size bounding.
- `recent_watches` is a bounded, latest-first ring of watches that have left the active set, so a watch that fired and then disappeared stays legible (it is not a watch vanishing into ambiguity). Each entry carries the same `id`/`source`/`condition`/`deliveries` plus `end_reason` — `auto_removed_terminal` (the watched shell job or delegate run ended), `cleared` (`job_watch(operation="clear", watch_id=...)`), `replaced` (a different configuration superseded it), `fired` (a one-shot timer retired by its only fire), `budget_exhausted` (it hit the per-watch delivery budget), or `job_manager_closed` (the owning job manager shut down — session teardown — while the watch was still installed) — and `ended_at`. `runtime_lost` is a durable end reason too, written at restart for unrestored watches without a delegate run binding, but it never reaches this ring. Combined with `deliveries`, this distinguishes a watch that fired before it was removed from one that never fired, and both from a watch that was never installed (absent from both lists). Receiver-owned history is visible to the receiver, not the physical source owner. It is omitted from the lean scan when empty. The ring is a debugging aid, not a durable audit log; cleared and completed watches in `jobs.jsonl` rehydrate into the bounded ring across session restore (`runtime_lost` excluded).

`description` is optional display metadata. For shell jobs it comes from the shell tool's `description` argument. Delegate descriptions derive from the stable descriptor/task; `description` is omitted when identical to `task` (when omitted, `job_list` label preview falls back to `task`).

`last_activity` is the most recent parent-observable activity timestamp. A
running delegate that is working silently stays at its run start until it emits
fresh activity, which is the signal the quiet watchdog acts on. A per-action
"current action" field is intentionally absent.

`total_bytes` is the job's lifetime output byte count: the live so-far count for a running job, the final count once terminal. It carries the same name in the shell result and in a `job:` transcript read's `- total_bytes:` line, so the count is identical across every surface.

`command` is shell-only and omitted for delegates.

`exit_code` is the process's own exit status only for a job that exited on its own (`completed`/`command_exited_nonzero`). A `command_killed`, `cancelled`, `stopped`, or `run_timeout` job was signalled rather than exiting cleanly, so it has no real exit status: `exit_code` is `-1` (a sentinel, not a shell code). Interpret a job that did not exit on its own from its `status` + `reason`, never from `exit_code`.

`job_list` returns a collection. Status/stop operate on one typed `job_id` (`job_...` or `dlg_...`). Both shell and delegate `job_status` results provide consistent top-level `id` and `type` fields (alongside legacy `job_id` and `kind` on shell targets), plus observable `phase` on delegates.

### `job_stop`

`job_stop` requests cancellation of a shell job or stable delegate by typed
`job_id`. Use it only when the desired outcome is to stop work; it does not
acknowledge results, delete history, or free retained output.

Target shape:

```json
{
  "job_id": "job_... or dlg_...",
  "max_wait_ms": 5000,
  "include_children": false
}
```

Semantics:

- `max_wait_ms` unset (or `0`): the call returns promptly after the stop request is signalled, with whatever status the stop has reached. With a positive `max_wait_ms`, the tool performs one bounded wait of up to that many ms for the stop to finalize.
- `max_wait_ms` is the caller-visible wait budget after Evener sends the stop request. It is not a runtime limit and does not delete the job if it expires. A positive `max_wait_ms` is clamped to 1000–60000 ms. Zero or omission means return promptly; negative values fail `invalid_request`.
- For shell jobs, signal the process/process group where supported.
- For a delegate, fence the whole stable subtree, cancel its active run and
  descendant model/shell work, and preserve an accepted notification already
  pending at stop across restart: it is neither re-armed as a new stop nor
  dropped. Stop-bound attention and covered shell notifications that cannot
  commit below the stop fence are discarded, as are queued deliveries that
  cannot commit below it. This is distinct from the persistent client Stop
  hold, which parks execution until the client accepts a new start.
- A delegate stop also ends every timer the stopped delegates armed for
  themselves, at rest or running, including one that a tool call still in flight
  arms behind the stop, in a run or in a notification turn. So does the stop of
  an agent by the `run_code` script that started it, and the end of a script for
  each agent it did not await, unless the agent has since started a newer run.
  An agent that was awaited and settled keeps its timers when the script ends.
  The user's Stop of one delegate ends that delegate's own timers and leaves
  those of its descendants. `job_stop` lists surviving watches that deliver to
  the stopped subtree, including watches on an unbound root `parent`. Stop
  discards frames already queued for that subtree. The root `parent` watch
  stays armed for new events after stop completes.
- `job_watch(operation="clear", watch_id=...)` ends just the watch.
  For a run-bound watch, stopping only the source stops matching immediately.
  After stop completes, the receiver keeps any pending frame or gets the usual
  notice on silence, naming the stop. If stop covers the receiver, it clears
  the watch and discards pending delivery without waking the stopped subtree,
  even if the source keeps running.
- If graceful stop needs internal forceful cleanup after timeout, that is an implementation detail of `job_stop`; there is no separate model-facing `job_kill`.
- Implementations may continue escalation asynchronously after returning `running/stop_pending`; terminal notification remains armed and must report the eventual final state. If an implementation completes escalation before returning, it must still stay within the caller-visible wait budget or return `running/stop_pending`.
- `job_stop` must actually signal/abort the runtime before finalizing as stopped/cancelled.
- Stopping does not delete output, transcript, or durable job records.
- Stopping does not require or imply acknowledgement.
- If a shell job already completed before stop lands, return its actual terminal status.
- If shell stop is confirmed, terminal status is `cancelled` with reason `stopped_by_parent`.
- If no live shell handle remains and cancellation cannot be confirmed, terminal status is `stopped` with reason `runtime_lost`.
- If a shell is still running after timeout, status remains `running` with reason `stop_pending`, and a later terminal notification remains guaranteed.
- A shell return classifies the result in `outcome`: `cancelled_by_request` (the stop cancelled a live job), `already_terminal` (the job had already finished before the stop), `completed_during_stop` (the job finished on its own as the stop landed), or `stop_requested` (still finalizing, e.g. reason `stop_pending`). `previous_status` reports the status the job held immediately before the stop signal, so a race between completion and cancellation is unambiguous.
- A stable delegate stop records its admission-time lifecycle and preserves that classification across same-target retries and provider-free restart. Incomplete at `max_wait_ms` returns current `status="running"`, `reason="stop_pending"`, and `outcome="stop_requested"`. Completed stop returns current `status="idle"`; admission while active returns `previous_status="running"` and `outcome="cancelled_by_request"`, while admission when already idle/no-work returns `previous_status="idle"` and `outcome="already_idle"`.
- `already_idle` is a result classification, not a fast path around the common durable stop request and completion fence.
- For a shell job, `job_stop` targets exactly the supplied `job_id` and is not recursive by default; pass `include_children=true` only when the user intends to cancel visible active nested jobs too.
- For a `dlg_...` target, recursive stop is inherent and `include_children`
  cannot weaken it. The controller fences one exact stable subtree, joins
  accepted starts/receipts, cancels descendants postorder, and records the
  durable subtree-stop completion before releasing retained worktree evidence.

Delegate stop (always cascades into the stable subtree):

```json
{
  "job_id": "dlg_coordinator"
}
```

Stopping a delegate cancels current private generations and descendant shell
jobs without inventing activation records. Already-terminal descendants are
harmless; Session Close still tears down resident sessions recursively.

Shell stop with `include_children`:

```json
{
  "job_id": "job_parent_shell",
  "include_children": true
}
```

For a shell job this also stops its visible active nested jobs.

Return shape:

```json
{
  "id": "dlg_...",
  "type": "delegate",
  "status": "idle",
  "reason": "stopped_by_parent",
  "previous_status": "running",
  "outcome": "cancelled_by_request",
  "requested_by": "root session sess_...",
  "resumable": true,
  "scratch_path": "/abs/path/to/scratch",
  "worktree": {"path": "/abs/path/to/worktree", "branch": "delegate/dlg_...", "head_sha": "...", "ahead_commits": 0, "dirty": false}
}
```

`requested_by`, `resumable`, `not_resumable_reason`, `scratch_path`, and
`worktree` are cancellation provenance for an externally stopped delegate
(kata tpb0): who requested the stop, whether this exact delegate resource can
still be resumed (the same classification `job_status` reports), and whatever
partial scratch/worktree evidence its run loop had already gathered before
being cancelled. The scratch directory at `scratch_path` stays after the
delegate finishes; it is deleted when the root session is archived or deleted.
All are omitted for a
shell `job_stop`. `requested_by` is
reported on every delegate stop, including one that has not completed yet;
`resumable`, `not_resumable_reason`, `scratch_path`, and `worktree` are read
from the settled delegate and are omitted until the stop completes
(`status`/`outcome` still `running`/`stop_requested`). `job_stop` never infers
or performs a retry/resume itself — the parent decides what to do with this
evidence.

```mermaid
stateDiagram-v2
    [*] --> StopRequested: job_stop
    StopRequested --> AlreadyTerminal: job already terminal
    StopRequested --> Signalled: signal/cancel delivered
    Signalled --> Cancelled: runtime confirms stop
    Signalled --> RunningPending: timeout, escalation may continue async
    Signalled --> Stopped: live handle lost / unconfirmed
    AlreadyTerminal --> [*]
    Cancelled --> [*]
    RunningPending --> [*]
    Stopped --> [*]
```

## V1 tool availability

The v1 model-facing tool matrix is:

| Caller context | Available job tools | Notes |
| --- | --- | --- |
| Root session | shell, `delegate`, `job_watch`, `delegate_send`, `job_status`, `job_list`, `job_stop` | Root may create delegates and watches, and message its direct delegate conversations by `delegate_id`. |
| Delegate/subagent session | shell, `job_watch`, `delegate_send`, `job_status`, `job_list`, `job_stop` | Delegates may start shell jobs and watch their own jobs at any allowance. `delegate` is allowance-gated; `job_watch`'s cross-session sources authorize themselves, with the separate `watch_parent:true` grant exposing `job_watch(operation="create", source="parent")` to observer leaves. Concrete `delegate_id` targets are scoped to the session's **own direct delegates** at every level — a coordinator may message its own worker delegate by `delegate_id`, but not an arbitrary descendant's delegate (which fails `not_controllable`). |
| Root with someone to answer | `ask_user` | Interactive roots and fresh one-shot runs with `--ask-responder` can post [structured questions](../product/session-questions.md). An attached responder applies only to that process. Delegates cannot acquire the tool, even with a delegation allowance. |

Sessions with `read_transcript`, including leaf delegates, can
[read shell output](#reading-job-output) by exact job ID. A child
cannot recover a reader that its parent lacks. When narrowing a
delegate's tools, [check which tools remain](../../agent/subagents.go).

While a session is `awaiting` an `ask_user` reply, its autonomous job notifications are held rather than delivered, and drain at the turn boundary that follows the user's reply. When the reply's turn fails instead of completing, the session sends itself the held wake once more, so a notification turn still delivers them; a cancelled turn sends none, and neither does a reply that a hook kept from the model.

Tool availability is part of the model-facing contract. If an implementation narrows these permissions for policy reasons, it must make that visible in tool availability or tool descriptions rather than failing late with surprising generic errors.

See [subagent runtime contracts](subagent-runtime-contracts.md)
for the registry limits, lifecycle hooks, helper isolation, and lineage.

## Removed / intentionally absent tools

### No `wait_job`

There is no direct replacement for `wait_job`, and no read waits. Normal completion discovery comes from automatic terminal notifications. If a caller needs to be told about a condition rather than a completion, `job_watch` delivers it; nothing else blocks.

### No `job_ack`

There is no model-facing acknowledgement tool. It is unclear when the model should call it, and it creates unnecessary cognitive load.

Retention is policy-based:

- durable job metadata is retained at least as long as the owning session transcript;
- output bytes are capped per job;
- old output may be pruned under session/state retention policies;
- the durable job record outlives its output bytes: `job_status` and `job_list` still answer for a job whose output was pruned;
- never require model acknowledgement to make progress.

Notification delivery may have internal delivered/undelivered bookkeeping, but it is not a model tool.

### No `job_read_output`

Use [`read_transcript`](#reading-job-output). A job can appear in
`job_list` after its owner loses the output file. Conversely, you
can read a job from another local session by ID without finding it in
your own list. A single reader keeps the same byte offsets and search
rules for both owner and foreign reads.

### No `job_kill`

`job_stop` is the single model-facing stop primitive. If an implementation must escalate from graceful stop to forceful process cleanup, it does so inside `job_stop` according to documented timeout/escalation policy.

### No `close_agent` or `agent_id`

Delegates are controlled by their stable `dlg_...` ID. Their conversations are
read through `transcript_ref`. There is no activation-job handle, separate
`agent_id` namespace, or model-facing close operation for child sessions.

## Legacy Evener surface mapping

The stable resource model removes the former activation-specific control plane.
Replacement mapping:

| Legacy concept | Stable replacement | Semantic difference |
| --- | --- | --- |
| `spawn_agent(blocking=false)` | `delegate` | starts a new delegate conversation and returns its stable `delegate_id` |
| `spawn_agent(blocking=true)` | `delegate`, then await its automatic completion notification | creation has no inline-wait option |
| `resume_agent` / `send_input` | `delegate_send(to=<delegate_id>, content=...)` | steers if running; starts or resumes the delegate's next job automatically when idle; model-facing footer elides status when equal to action (e.g. `[delegate_id <id> · completed]`) |
| `wait` / `wait_job` | no direct replacement; wait for the automatic terminal notification | no read blocks; `job_watch` is the only way to be told about a condition |
| `cancel_agent` / `job_kill` | `job_stop(job_id=<delegate_id>)` | recursively stops current work while retaining the delegate resource |
| `close_agent` | none | retention automatic; transcript remains accessible |
| `subagent_output` | `read_transcript(transcript_ref=<delegate transcript_ref>)` | the conversation is the durable evidence |
| `list_agents` | `job_list(type=["delegate"])` | one row per stable delegate, never per generation |

## Durable job records

A durable job record exists for promoted shell jobs, including within-bound
completions whose output cannot ride inline per the complete-or-handle
invariant. Foreground shell commands that complete inline with output that fits
in the tool result are ephemeral and need not create durable job records.
Delegate generations never create job records. A shell job record contains:

```json
{
  "job_id": "job_...",
  "type": "shell",
  "status": "running|completed|command_exited_nonzero|command_killed|failed|cancelled|stopped",
  "reason": null,
  "description": "...",
  "command": "...",
  "parent_session_id": "01J...",
  "owner_session_id": "01J...",
  "visible_to_session_id": "01J...",
  "parent_job_id": "job_...",
  "parent_delegate_id": "dlg_...",
  "origin_turn_id": "...",
  "origin_tool_call_id": "...",
  "started_at": "...",
  "ended_at": "...",
  "exit_code": 0,
  "output_path": "...",
  "output_bytes": 0,
  "terminal_generation": null,
  "terminal_notification_state": "not_armed|pending|delivered|consumed"
}
```

When a direct shell call keeps a result that fits the foreground
wait, the tool reply reports completion. The job starts with its notice `not_armed`. In a
session with a transcript, Evener saves the reply before it records
`consumed`. Restore suppresses the notice once that record persists.
If Evener crashes between the two writes, restore can still arm the
notice and report completion twice.

A [nested shell](../../agent/job_shell.go) in `run_code` can arm a
notice even when it finishes within that wait. The outer reply can
omit the result. Only surfaced completions qualify for settlement.

`parent_job_id` links shell-to-shell work. `parent_delegate_id` names the stable
delegate that caused a shell job; a shell never points at a private delegate
generation. Fields that do not apply are omitted.

Retained output start offsets and detailed output availability may be stored with the output store rather than duplicated into the model-facing job record. The invariant is durable reconstruction, not that every storage-level field appears in `job_list`.

## Durable reconstruction invariants

Evener persists shell-job history as append-only session events. The contract is
that Evener can reconstruct:

- shell-job identity and type;
- parent/owner/visible session identity;
- typed parent shell-job or stable-delegate linkage;
- lifecycle status/reason;
- start/end times;
- shell exit code when meaningful;
- output byte count, internal/UI retained start offset, and output availability;
- terminal-notification dedupe and delivery state.

Non-normative event names that can satisfy this contract:

```text
job_started
job_output_delta       optional if output is independently stored
job_finished           canonical terminal event, including stopped/runtime_lost
job_notification_pending
job_notification_delivered
job_notification_consumed
```

The first canonical terminal durable record/event for a job defines `terminal_generation`. A duplicate reconstructed terminal write for the same job must not create a new `terminal_generation`. `runtime_lost` is the exception: it says that nobody saw the end, so an end that was seen replaces it, with its own generation and its own notification. Implementations may use a durable event ID, monotonic sequence, or equivalent stable identity, but the identity must be stable across restart and visible-session forwarding.

A journal has one writer at a time. The session that owns it holds its store
open, and recovery that has something to add for a delegate that is running
writes through that store, so the event numbers of a journal never repeat. A
subtree stop leaves the journals of running delegates outside the subtree alone.
A journal that holds repeated numbers still folds to the ends that were seen.

Stable delegate lifecycle, descriptor, lineage, resumability, transcript
reference, last outcome, and ordered owner delivery live in the root
`delegates.jsonl` journal. The stable controller folds that journal directly;
it never reconstructs a delegate through a job record. The same journal owns
each child delegate's pending-attention queue and its `NeedsAttention`
projection; receiver transcripts remain the rendered message history a request
presents and the durable rail for root and shell/watch attention. Startup does
not translate legacy activation rows: retired delegate job rows and
job-addressed watch rows stay in the job journal, are ignored, and the session
reports `legacy_delegate_state` as a warning.

`job_list` combines the stable delegate fold with durable shell-job state and
overlays in-memory state for currently running work.

## Output storage

[Job creation](../../agent/internal/supervision/job/output.go) checks the journal for an existing
ID and creates the output file exclusively. An existing record, log,
or output sidecar forces another draw. After eight collisions creation
fails. Preserve old bytes and records in tests for these cases.

A shell job keeps a window of up to 8 MiB. For a saved session the
[output store](../../agent/internal/jobstore/output.go) uses
`<state-dir>/sessions/<owner>/jobs/<job_id>.log` and its `.meta.json`
sidecar. Use the published bounds when reading. The size of the file
alone cannot tell you which bytes are visible. Sessions without durable
state use a [private process directory](../../agent/schema/session_layout.go).

A parent uses the same [job ref](#reading-job-output) to read a nested
shell's output. The bytes stay with the owner. Delegates have a session
transcript and a separate lifecycle journal.

## Notifications

Shell terminal notifications and direct-delegate terminal packets are automatic.
A model should not subscribe merely to learn that owned work finished. Shell
notifications are armed when a shell call returns before terminal state.
Delegate creation always returns after durable admission, so its generation's
terminal packet is delivered later unless an idle-starting `delegate_send`
waiter receives it inline. Steering an already-running delegate does not arm a
second packet. An observer's `communicate` (`next="send_and_end_turn"`) result arrives in its
ordinary owner report packet; there is no separate observer callback and no
suppression of that packet. See [observer guidance](#job_watch).

Shell notification example:

```xml
<job-notification job_id="job_..." event="completed" job_type="shell" status="completed" reason="exit_zero" output_bytes="12345">
Job job_... completed. Output is available through read_transcript(transcript_ref="job:job_...") if needed.
excerpt:
<2048-byte head>
[... 6201 bytes elided; inspect with read_transcript(transcript_ref="job:job_...", offset_bytes=2048) or output_match=... ...]
<4096-byte tail>
</job-notification>
```

Direct-delegate completion uses the stable identity and canonical bounded
terminal packet:

```xml
<delegate-notification delegate_id="dlg_..." name="..." kind="report">{packet JSON}</delegate-notification>
```

`kind="report"` marks the generation's terminal packet, whatever its outcome.
A mid-work update (`communicate` with `next="send_and_continue"`) is
`<delegate-notification delegate_id="dlg_..." name="..." kind="update">` with
the delegate's message as the body, escaping `&` first, then `<`. Clients
decode exactly `&lt;` and `&amp;` once, preserving literal sender text such as
`&lt;`; job output excerpts use the same body contract. Accepted breakage:
pre-`6adc500868` frames render `&quot;`/`&gt;` literally and their entity-escaped
JSON-envelope extraction fails. No migration or legacy fallback is applied.
The [notification codecs](../../agent/internal/sysmsg/notification.go) keep
the full entity set for attributes. `sysmsg.NotificationAttr` pairs with
the client's `decodeNotificationAttributeEntities`. Only bodies use the
two-entity pair, encoded by `sysmsg.EscapeNotificationBody`.
The `name` attribute appears
only for a named delegate. The quiet watchdog's frame carries neither `name` nor `kind`. A
delegate frame never carries `job_id` or `job_type="delegate"`. The full
conversation stays available through the delegate's `transcript_ref`. A
`delegate_send` reply that carries an update ahead of its result lists it in
`earlier_results` with `action: "update"` and the message as `output`.

A running delegate's `communicate` (`next="send_and_continue"`) is an update for its owner.
Evener records it in the delegate's journal and delivers it through the same
ordered queue and receiver-transcript attention as the terminal packet.

- An idle owner is woken, and its notification turn takes everything pending
  at once. A running owner sees the update at its next model boundary; an owner
  waiting on that delegate in `delegate_send(max_wait_ms)` gets it in the
  reply's `earlier_results`, ahead of the report. An owner awaiting an
  `ask_user` reply gets it after the reply.
- One delegate's updates arrive in the order sent, before that generation's
  report, and survive restart like any pending attention.
- The `communicate` result carries `delivery`: `delivered` (in the owner's
  transcript), `queued` (durable and waiting behind the owner's turn or an
  earlier delivery of the same delegate), or `not_delivered` with a `reason`
  (the update could not be recorded, the delegate is stopping or its report is
  being settled, its run is stale, or the session has no route to a parent
  agent). A parent that is gone usually shows `queued`, since the update is
  durable in the delegate's journal. A delegate parked in its finalization
  drain after its terminal `communicate` can still send updates; they reach
  the owner ahead of its report. Delivery never fails the call: the message is
  already in the delegate's transcript.
- Updates never feed Activity's `reportPreview`.
- A delegate parked in its finalization drain can run further turns: an
  update from a delegate it owns wakes it. A turn that ends with a terminal
  `communicate` gives a newer report, and the newer report is the one the
  parent receives and Activity previews; the earlier report stays in the
  delegate's transcript. A turn that ends without a terminal `communicate`,
  including one whose model returns bare text, leaves the earlier report
  standing as the delegate's completed report.
- The same holds for a one-shot `evener` run: while it drains background work,
  its answer is the root's latest terminal `communicate`. A drain turn driven
  by a completion that reports again replaces the answer. A drain turn that
  ends in bare text or an empty response leaves the earlier answer standing
  and the run succeeds. Background-job announcement turns keep their own rule:
  a report made on one does not replace the answer unless a completion
  arrives during that turn.
- A root's `communicate` (`next="send_and_continue"`) is unchanged: a checkpoint for its
  human partner.
- An interactive root session with a human partner also has a fourth
  `communicate` `next` mode, `send_and_await_answer`. It ends the turn and marks
  the session as waiting for a free-form human answer or action (keeping an
  active completion watch open until the partner's reply resolves it). It is
  refused in delegates and non-interactive sessions, and it does not accept
  `output`.

When a shell excerpt contains the complete output, the body says
`Complete output below.` instead of nudging a redundant read. Otherwise it
points to `job:<job_id>`.

Rules:

- Shell notifications carry concrete `job_id`, `job_type="shell"`, lifecycle
  event/status/reason, output bytes, and exit code when known. Shell outputs up
  to 6 KiB (`6144` bytes) are inlined in full; larger retained outputs stitch a
  2 KiB (`2048` byte) head and 4 KiB (`4096` byte) tail around an elision line
  pointing to `read_transcript` (`offset_bytes` / `output_match`) when
  `read_transcript` is callable (delegate notifications keep a bounded 8000-byte
  head excerpt). Watch notifications continue to use
  `event="watch"` and `job_type="watch"`, with typed source identity.
- Direct-delegate notifications carry `delegate_id` and the bounded canonical
  terminal packet folded in the stable aggregate. `job_status(dlg_...)` remains
  metadata-only and never consumes that packet.
- Attention renders only in its owner's turns. A parent drives an idle child so
  that child processes its own shell/watch attention; the parent renders only
  its own shells and direct delegates. There is no forwarded delegate JobRecord.
- A queued notification reaches its owner as attention. An inline
  result goes to its waiter without a separate wake. A delegate's
  report by itself puts nobody in **Needs you**. The session can
  await a person after `ask_user` or
  `communicate(next="send_and_await_answer", …)`.
- The terminal tool call can return `accepted` before the runtime prepares
  a durable packet. If the process dies in between, the run can end as
  `runtime_lost`. Only a journaled packet can reach the owner. See
  [acceptance and durability](../subagent-management/11-delegate-resource-model.md#acceptance-precedes-packet-durability).
- A coordinator can finish its turn and still wait for its own
  delegates. Before it reports, a nested update or report can
  [start another turn](../../agent/session_state.go) in the same run.
  After it reports, a nested update can still start a turn. A nested
  report waits for the run to end unless another turn presents it
  first. Once a settled model request presents the notification, it
  earns no further wake.
- Child-delegate pending attention is a durable queue in the delegate journal,
  keyed by exact private ID, and the queue is the only authority for what a
  child still owes: the queue and `NeedsAttention` move in the same `Apply`,
  and `NeedsAttention` counts only unheld rows. The rendered message is still
  appended and fsynced to the receiver transcript before the wake, and receiver
  transcripts remain the durable rail for root and shell/watch attention. A
  child-delegate generation is never consumed before it commits and launches:
  the row stays queued until a settled model request presents it, then one
  atomic `Apply` removes it and republishes `NeedsAttention`. Restart re-arms
  those IDs provider-free, and job-tree drain includes them until consumed or
  held.
- Live escalation saves and arms the same ID at the root before resolving
  the source row. [Restart repair](../subagent-management/11-delegate-resource-model.md#restart-and-lazy-restore)
  can transfer a closed delegate's work to a nearer ancestor.
- Stopping a turn can mark an accepted but unpresented row with
  `held_through` in the same `Apply` that recomputes `NeedsAttention`.
  A fresh committed wake or an explicit send can release the hold.
  [Subtree cleanup](../subagent-management/11-delegate-resource-model.md#completion)
  resolves every pending row for covered delegates, including held
  rows. It preserves the messages in the transcript.
- If the owner is mid-turn or awaiting an `ask_user` reply, attention waits for
  the next safe boundary. Wakes coalesce, but committed entries do not vanish.
- Attention a turn already showed the model is consumed with that turn. When a
  settled model request of a root turn, or of a delegate turn running in its
  generation, carried an attention entry, the turn's end resolves it: a child
  delegate's row is removed directly from the delegate journal, and a root turn
  appends the consumed marker to the root transcript, so the entry starts no
  further turn or attention generation. This holds whether the attention was
  armed before the turn began or during it. Attention appended after the turn's
  last request was built keeps its own wake. A failed root turn leaves
  attention pending. A leased child that presented a row consumes it
  even if a later step fails. See [attention drives](../subagent-management/11-delegate-resource-model.md#attention-drives).
- Delivery distinguishes same-run finalization from a post-idle successor
  wake: a child report already pending while the receiving run is still
  finalizing is processed within that run, while one arriving after the
  receiver rests idle gets its own successor-run wake. An accepted terminal
  communicate is not the completed-run boundary. A draining delegate
  coordinator is the exception: its pending terminal reports wait for an
  update that triggers a turn, as they do for any other wake source — a drain
  with no update leaves them for the next attention generation.
- A completion whose reminder a settled request already carried counts as
  observed even when writing its resolution later fails: the retry re-reads
  the transcript, finds the reminder already injected, and repairs the delivery
  record without writing the reminder again or presenting the completion to
  the model a second time — a wake that finds nothing else pending stands down
  with no model request. A presentation that failed before any settled request
  still owes its full retry.
- The code producing a completion owns the exact messages it produced through
  its delivery attempt: an in-flight delivery keeps its claim until it
  finishes, competing senders stand down for those messages, and the existing
  recovery paths take over after delivery failure. Unrelated messages and
  receivers stay independent; there is no global transport lock.
- Duplicate terminal attention is suppressed by its durable source identity.
- An attention-resolution wake with nothing to deliver — no new input, no
  pending steering, no deliverable notification, no pending attention — stands
  down without a model request; an empty notification turn is a true no-op.
- Watch wake-ups and observer frames are opt-in through `job_watch`.
- Evener supervises each running stable delegate with a built-in quiet watchdog.
  Ten minutes without parent-observable activity emits one owner attention keyed
  by `delegate_id`, and it repeats once per further ten-minute window while the
  delegate stays silent and running. Each frame names the silence measured
  from the last parent-observable activity, so a repeat reports the ongoing
  total — "quiet for 20m", then "quiet for 3h5m" — instead of re-stating the
  window as a fresh quiet event. Fresh activity resets the baseline, so a
  progressing delegate never fires. The watchdog only reports—it never steers,
  resumes, or stops the delegate.
- Notification delivery state is internal; there is no `job_ack`.
- The [end-turn warning](../../agent/internal/toolexec/communicate_result.go)
  can list running managed jobs, live detached processes, and direct
  delegates. A detached process takes priority in the explanation,
  even in a mixed list. Otherwise a listed shell gets guidance for
  the session lifetime. A delegate alone gets no shell guidance.

Shell terminal delivery keeps its existing durable pending/delivered/consumed
state and dedupe key. Stable delegate packet delivery is ordered in the
delegate aggregate, while the exact receiver-transcript ID prevents duplicate
model input if a crash lands between receiver commit and source acknowledgement.

All of these producers — shell completions, delegate packets, updates, watch
frames — share one delivery path. When the common path replaces a delivery,
wake, polling-wait or purge route, the displaced route is deleted rather than
kept in parallel; storage readers and execution/resource safety boundaries
survive as such, never as parallel notification policy.

A stable delegate stop persists its accepted notification with the stop
generation in the root journal, so a hub restart preserves it once: the stop is
neither re-armed as a new notification nor dropped. One stop event produces one
notification.

Sessions deliberately configured without persistence (an empty StateDir)
remain supported. Their job and notification state lives under the
Evener-owned temp base (`SessionWorkDir`), so notifications use the same
delivery path with session-local state. Persistence disabled by configuration
is distinct from a persistence failure: a session configured to persist must
never silently switch its failed disk writer for memory.

Healthy recovered delivery settles at restore rather than staying
transport-pending: a restore replays prepared delegate deliveries into the
receiver transcript before the session is returned to its caller, and a
watch's pending sends rehydrate from the journal and deliver on the next
drain. Restored delivery keeps exactly-once settlement — no duplicate model
input, no lost retired history — and an empty pending inventory alone is not
evidence of it.

```mermaid
stateDiagram-v2
    [*] --> Armed: asynchronous shell return or stable delegate generation
    [*] --> NotArmed: synchronous terminal return
    Armed --> Pending: terminal event observed + durable pending
    Pending --> Delivered: inject notification + durably mark delivered
    Delivered --> [*]
    NotArmed --> [*]
    Pending --> Pending: restart before delivery (replay pending)
    Delivered --> Delivered: duplicate suppressed
```

## Restart behavior

Shell jobs and delegate generations do not auto-resume after an Evener process
restart. Reconciliation is provider-free:

1. Fold the root stable-delegate journal and each shell store without creating a
   Session or model runtime.
2. Finalize a stable delegate's lost running generation as
   `failed/runtime_lost`, leaving the resource idle and resumable when its
   durable descriptor and transcript still permit restore.
   Reconcile run-bound watches only when the delegate journal proves the run
   ended or a later run superseded it. A missing runtime alone proves neither.
   Recovery finishes interrupted cleanup even if the source never runs again:
   it records any promised notice before clearing, reuses an existing notice,
   and retries pending delivery without rearming the watch or repeating a
   settled send. Historical registrations without the promise close silently
   and retain any pending frames. If the source has advanced, recovery drops
   an obsolete `runtime_lost` restart notice only after confirming it never
   reached the receiver. This exception excludes ordinary frames and promised
   run-end notices.
3. Finalize shell records still marked running as `stopped/runtime_lost` once, in
   the journal of the session that ran them, deepest delegate first.
   [`job.EndsRecordedByOwners`](../../agent/internal/supervision/job/recovery.go)
   recovers ends for forwarded copies from readable owner journals even if
   another owner journal is unreadable. When the root holds copies of
   a delegate that the delegate journal does not name, and that one's shell
   journal cannot be read, they stay as they are and the root warns once. The
   established terminal notification contract holds, except that a delegate whose
   generation step 2 finalized is not woken: its notices are written when its
   runtime is next restored.
4. Rebuild ordered delegate delivery and pending receiver-transcript attention
   by exact durable ID; acknowledge already-committed receiver entries and re-arm
   unresolved work.
5. Restore a child runtime lazily only when `delegate_send` or a selected pending
   attention drive requires it.

Notification example:

```xml
<job-notification job_id="job_..." event="stopped" job_type="shell" status="stopped" reason="runtime_lost">
Job job_... stopped. Output is available through read_transcript(transcript_ref="job:job_...") if needed.
</job-notification>
```

This is not command failure. It is supervision loss.

Restart loss is supervision loss, not shell command failure. A stable delegate
remains addressable by `dlg_...`; missing or pruned retained state makes it
non-resumable instead of triggering best-effort replay. Legacy delegate job
rows or job-addressed watch rows do not block startup: they are ignored, kept in
the journal, and reported once per session start as a `legacy_delegate_state`
warning. A retired delegate job that was still running ends as lost, as any job
that did not survive the restart does.

```mermaid
stateDiagram-v2
    [*] --> Fold: restore root state without provider
    Fold --> ShellLost: running shell record
    Fold --> DelegateLost: running stable generation
    Fold --> IdleDelegate: resumable stable resource
    ShellLost --> ShellStopped: stopped/runtime_lost
    DelegateLost --> DelegateIdle: failed/runtime_lost
    ShellStopped --> AttentionPending
    DelegateIdle --> AttentionPending
    AttentionPending --> AttentionConsumed: owner turn commits exact marker
    IdleDelegate --> [*]
    AttentionConsumed --> [*]
```

Graceful shutdown is the deliberate counterpart. Root close fences the stable
delegate tree, signals live runtimes and owned shells, waits for exact process
and durable-terminal receipts, closes children post-order, and only then closes
the delegate store. Work that cannot reach its durable terminal boundary is
left for the provider-free restart reconciliation above; teardown never treats
a released goroutine as proof of terminal persistence.

## Nested jobs

Delegates may start shell jobs. They may also create stable child delegates while
their `delegation_allowance` is non-zero, which is the default one level below the
creator; a creator passes `delegation_allowance: 0` to make a leaf, such as an
observer sidecar that must not delegate. Stable
delegate lineage stays in the delegate controller. Shell lineage is typed:
`parent_job_id` links shell-to-shell work and `parent_delegate_id` names the
stable delegate that launched a shell.

Rules:

- Every shell job has an owner session. Every delegate has one stable parent
  edge in the delegate tree.
- A nested shell records the typed shell job or stable delegate that caused it.
- Parent-visible job lists may include nested jobs when `include_nested=true`. This is the one-hop view: the parent's own store, which holds its owned jobs plus the records forwarded up one level from its direct children.
- `job_list(include_descendants=true)` walks live descendants. It
  reads each store separately and releases the lock before descending.
  The internal shell row records the owner and the depth of the store
  that supplied it. A live owner's record replaces forwarded copies.
  When the owner is gone, a copy can survive at an ancestor's depth.
  The walk never reopens a dead session's store. The text list shows
  positive depths and omits owner and parent IDs.
- Exact `job:<job_id>` reads use durable local-state lookup, including sibling
  project buckets where supported; the owner need not be live. See
  [job-output reads](#reading-job-output). This is broader than
  `job_list` enumeration and does not grant control over the job.
- For any parent-visible nested shell, the parent-visible `job_id` is its only
  job-control handle. A delegate is controlled only by its stable `dlg_...` ID.
- Job IDs must be globally unique enough that parent job tools do not need string namespacing or a separate owner/visible ID choice.
- Shell notifications, `job_list`, `job_status`, `job_watch`, `job_stop`, and
  `job:<job_id>` use the same shell ID. Stable delegate status, watch, stop, and
  `delegate_send` use `delegate_id`; its conversation uses `transcript_ref`.
- Shell jobs created by subagents are visible to the parent through forwarded durable job events.
- On restore, [`job.ChildJournal`](../../agent/internal/supervision/job/recovery.go)
  selects terminal generations the child owns for that parent, excluding
  `forward_failed` starts. The [job manager](../../agent/job_shell.go) forwards
  each start before its end outside the store lock and repairs pending notices
  separately. `job.AlreadyForwarded` checks the parent journal for `job_started`
  by job ID and for `job_finished` and `job_notification_pending` by job ID and
  terminal generation, so repeated restores never duplicate those events.
  The forwarded `job_started` carries
  the original `background` and `working_dir`, but not the job's process group
  identity: that stays in the owner's journal, so a crash reap or another
  branch's repair cannot signal a job whose owner is still live.
- Dedupe rule: the shell owner's durable record is authoritative over a
  forwarded copy. Stable delegates have no forwarded job copy; the controller
  fold is their sole lifecycle authority.
- Terminal attention is owner-scoped. A delegate renders its own shell and
  direct-child-delegate attention; an ancestor is not interrupted about a
  descendant's children. The ancestor retains on-demand descendant visibility.
  `job_watch` remains for extra output/event/progress frames and observers.
- Parent `job_stop` on a nested job routes to the owning session/runtime if live.
- If routing is unavailable after restart, Evener reports terminal `stopped/runtime_lost` according to restart reconciliation.
- If routing fails while the owner runtime is believed live, an active control attempt may fail or finalize according to the status matrix by failing synchronously with `not_controllable`.
- For a shell job, `job_stop` is not recursive by default; `job_stop(shell_job_id, include_children=true)` recursively stops visible active nested jobs.
- `job_stop(job_id=dlg_...)` always cascades into the stable delegate subtree;
  `include_children` has no effect. The controller fences that subtree before
  signalling runtimes, owned shells, watch/delivery work, and exact receipts.
  Delegates remain retained and resumable after the stop unless a separate
  durable disposal condition closed resumability.
- `job_stop` on a non-direct descendant — a grandchild-or-deeper job the caller neither owns nor reaches through a direct child it owns the job through — fails synchronously with `not_controllable`. The error names the owning descendant session and the caller's direct delegate that controls that subtree, guiding the caller to stop that direct delegate (which cascade-stops the subtree) rather than silently routing a control attempt the caller is not entitled to make.

### Verify a nested shell

[Exercise the parent and child](../../test/scenarios/job-nested-visibility.md)
in one process with saved state.

1. Start a delegate and have it send the ID of a running background
   shell job. Use `job_list(include_nested=true)` to find the same ID.
   Inspect `parent_delegate_id` in the forwarded `job_started` event.
2. Read the shell output by exact ref. Stop just the shell with
   `job_stop` using its ID. To stop the whole subtree instead, pass
   the direct delegate's `dlg_…` ID.
3. After the owner reports, read the retained output again. Verify the
   terminal status separately from the bytes. The child receives its
   shell notification. Its parent receives the delegate report.

## Observer and sidecar composition

Observer sidecars are a v1 Evener composition pattern. Claude Monitor covers only the basic stream-notification profile; Evener also supports sidecars that receive bounded event/output frames and report back through the normal result surface. Evener does not need a separate observer-comment command or a Sprout-style raw handle model. The shipped composition uses existing job primitives:

1. Start a sidecar with `delegate(watch_parent:true, ...)`; this creates a stable
   delegate with a durable, non-transitive parent-watch grant.
2. Inside that child, configure `job_watch(operation="create", source="parent", ...)`.
3. Evener delivers matching bounded event/output frames to the child that created the watch.
4. The sidecar responds with `communicate` (`next="send_and_end_turn"`) when it has useful commentary or advice.
5. The caller receives that generation's `<delegate-notification>` frame carrying the observer's result packet, is woken by it, and continues from it. Follow-up `job_list`, `job_status` or `job:` transcript reads are audit/diagnostic evidence after the callback, not the callback mechanism itself.

The three tools work together.

```text
delegate         create observer with watch_parent
job_watch        source-owned condition -> bounded frame to watcher
communicate      observer callback -> parent resumes from the result
```

Safety and behavior rules:

- Watch frames are bounded and filtered. Redaction may be applied for cross-session or observer delivery, but frames are not guaranteed secret-free.
- Observer/sidecar telemetry should be excluded from frames by default to avoid feedback loops.
- Observer advice is runtime-originated commentary, not user instruction.
- Observer failures should not fail the watched session; they produce diagnostics or warnings. A failed observer-frame delivery must surface as a caller-visible diagnostic notification rather than silently dropping the matched condition.
- Watch frames to busy sidecars are retried from durable latest-frame-wins pending state. Hard/non-resumable delivery failure drops the pending frame only after emitting a caller-visible diagnostic.
- Access control is source-resolution based: `parent` requires `delegate(watch_parent:true)`, concrete jobs must be owned by this session or a live descendant, and unrelated sessions are rejected.
- Broad unbounded transcript watches are not part of v1; watch a concrete `job_id`, `self`, or a granted `parent` session source.
- Same-watch feedback is causal, and it is classified rather than suppressed: watch-originated events carry provenance, so an event whose provenance already holds this watch's `(watch_id, generation)` is recognised as the watch's own echo. It still fires and still delivers — marked self-influenced, with the gradient notice on the frame — and the runaway fuse is what stops a runaway, on the send and the no-send rail alike. The classification is scoped to the current generation, so a re-arm reads as fresh, and a later top-level user input starts with fresh provenance.
- Causal lineage crosses the delegate hop. A delegate's update carries the lineage of the turn that posted it, plus an entry for the update itself, to its parent, and a stable watch frame carries its lineage to the receiving delegate: the turn adopts it when one of its settled model requests presents that attention (including an item that arrived mid-turn, and the trigger of a generation the attention started), so an event emitted in reply descends from that cause. The runaway guard therefore counts a delegate↔parent back-and-forth as one chain. This lineage is held in memory by the delegate controller and dropped when the attention is resolved, the frame is dropped, or the controller closes; after a restart it is gone and the receiver's provenance starts fresh.
- A watch whose receiver is another session never fires on that session's own event (an event it emitted itself), so it never wakes the watcher with its own echo. An event caused by the watcher's own message, such as a parent's reply to a delegate's update, still delivers in full and carries a `<system-notification>` saying so, with the number of the watcher's own messages in the exchange so far.
- An observer that needs the output of a job a frame named uses `read_transcript(transcript_ref="job:<job_id>")`, the call in the frame's trailing `read with:` line. Exact local job refs are resolved independently of observer metadata; the frame still carries the event payload (status, reason, exit code, output bytes), and readability does not widen transcript discovery, listing, or control access.

## Relationship to transcript tools

Transcript tools remain separate:

```text
find_session_transcripts
read_transcript
```

Use job tools for lifecycle and control. Use transcript tools to read evidence:
a stable delegate's `transcript_ref` names its conversation, while
`job:<job_id>` names retained shell output only. `job_list` and direct-delegate
notifications expose the delegate transcript reference when known.

Decision table:

| Need | Tool |
| --- | --- |
| Did the job finish? | Wait for automatic notification, or check `job_list` once when recovering state |
| Shell stdout/stderr | `read_transcript(transcript_ref="job:<job_id>")` |
| Delegate report, conversation, and tool history | `read_transcript(transcript_ref=<delegate transcript_ref>)` |
| Trigger observer/sidecar review | Parent: `delegate(watch_parent:true)`; observer: `job_watch(operation="create", source="parent", ...)`; callback: `communicate` (`next="send_and_end_turn"`) |
| Start a fresh delegate conversation | `delegate(...)` |
| Follow up on an existing delegate conversation | `delegate_send(to=<delegate_id>, content=...)` |
| Start an idle delegate's next turn | `delegate_send(to=<delegate_id>, content=...)` |

Canonical model-facing delegate conversation field is `transcript_ref`.
`child_session_id` is descriptive metadata, never a control identity, and there
is no delegate job ID to reconcile with either field.

## Anti-patterns

Tool descriptions and prompts should warn against:

- polling `job_list` for completion;
- using `job_watch` as a terminal completion subscription;
- re-reading a job's output in a loop to discover that it finished;
- expecting shell processes or delegate generations to auto-resume after
  process restart;
- using job output as a replacement for delegate transcripts;
- passing `transcript_ref` to job-control tools or using `delegate` to resume an
  existing conversation instead of `delegate_send(to=dlg_...)`;
- stopping a job when the intent is only to inspect output;
- stopping a job as cleanup or acknowledgement;
- assuming a nested job is hidden from the parent;
- expecting `job_stop` to delete durable history.

## V1 non-goals

V1 does not define multi-job barriers, any-of/all-of watches, or named job groups. Agents coordinate multiple background jobs through individual terminal notifications and `job_list` recovery. Fan-in/barrier coordination is the likely first future coordination extension if heavy parallel workflows need less manual state tracking, but it remains out of v1 until that surface is deliberately designed.

Nested delegation is allowance-gated: a delegate may create a child only while
its `delegation_allowance` is non-zero. The default grant is one level below the
creator, and `MaxSubagentDepth` bounds the whole tree. Shell jobs are not messageable;
long-running REPL stdin is outside this contract.

## Capacity and discovery requirements

Evener bounds concurrent delegate generations and observer/attention work across
the stable tree. Shell-process concurrency remains a separate standing gap; it
is not silently counted as delegate capacity.

**Tree-wide running-delegate cap.** Concurrent delegate generations share one
tree-wide counter. The root configures it with `--max-concurrent-delegates`
(`max_concurrent_delegate_turns`, wire `maxConcurrentDelegateTurns`), default
**50**. Starting reservation holds a slot before external construction, a
successful start transfers it to the running generation, and abort or terminal
finish releases it. An idle stable delegate holds no slot. Attention drives use
the separate drive budget below. At capacity:

- `delegate` or an idle-starting `delegate_send` fails synchronously with the
  established `tree_at_capacity` diagnostic; and
- an attention drive does not launch that pass, leaving its transcript IDs
  pending for a later boundary.

**Attention-drive budget.** A second tree-wide counter, cap 8, bounds concurrent
attention generations so notification maintenance cannot starve user fan-out.
A drive times out after 5 minutes and a still-pending child is re-driven at the
established paced boundary. `job_list` and status report spawn and drive
occupancy; the legacy word `jobs` in that diagnostic counts delegate-generation
holders, not public delegate JobRecords.

Restart rebuilds both counters from provider-free reconciliation; cold delegates
hold no running slot.

**Retained terminal runtimes.** `--max-retained-terminal` (config
`max_retained_terminal`) retains its public spelling, default **2048**, and
fail-loud behavior. It bounds resident quiescent terminal child-runtime
subtrees, not stable history. On delegate admission or cold restore, the
controller claims enough exact reclaimable idle subtrees, closes them
post-order, and clears only matching runtime pointers. Reclamation never
deletes or rewrites the stable aggregate, descriptor, transcript, outcome,
lineage, watches, delivery state, or resumability.

An idle-release timer can also release a quiescent delegate's resident subtree
before the capacity backstop is needed. Release checks generation and lifecycle
safety gates; a refused attempt can leave the runtime resident and retry later.
The timer is not a deadline guarantee. Releasing runtime memory preserves the
durable delegate and its resumability.

Neither release takes a subtree in which a delegate holds an armed timer of its
own. Capacity reclamation takes another resting subtree instead. If none is left,
the start is refused, and the refusal names what frees a place. Once the last
timer has ended, the next idle-release window or the next start that needs the
place takes the runtime.

**`job_list` windowing.** `job_list` paginates the newest-first listing with `limit` (default 50, max 100) and `offset` (default 0); a truncated or offset listing reports its window and the full filtered total (`showing 51-100 of 257 jobs.`) so a page size can never be mistaken for a system cap.

`delegate.agent_type` values must be discoverable by the model. This can be done through the tool description/system prompt, a future discovery tool, or a session context section. If no discovery tool exists, the `delegate` tool description must enumerate the valid agent types available in the current session.

`job_watch.events` event-kind values must be discoverable by the same mechanisms. If no discovery tool exists, the `job_watch` tool description or session context must enumerate the event kinds available in the current session, or document that agents should use `events:["*"]` plus filtering when targeted event names are unavailable.

## Shipped recursion and owner attention

The tree counter, `include_descendants`, owner-scoped attention, and recursive
stable stop are shipped. Recursion beyond direct delegates is on by default
within `MaxSubagentDepth`: each delegate is granted one level below its creator
unless the creator passes a smaller `delegation_allowance` or `0`.

A session renders only attention for work it owns. Parent-driven child turns
preserve that rule while retaining ancestor inspection through
`job_list(include_descendants=true)`. Direct delegate completion is the
parent's own stable-resource attention; descendant shells and delegates remain
their direct owner's attention.

### Why drive-down, not a flat session scheduler

Drive-down uses existing parent-owned lifecycle machinery: `serve.go` wakes the
root, and each parent starts one child's `EntryNotification` turn at a safe loop
boundary. The delegate store (`delegatestore`) owns each child delegate's
pending-attention queue and its `NeedsAttention` projection, updated in the same
journal `Apply` that queues or resolves a row; the receiver transcript remains
the rendered message history a request presents, not a second queue. This
preserves post-order close and exact drain joins; a cross-process child
requirement or demonstrated parent-cadence correctness failure would require a
separate scheduler design.

## Implementation notes that are not part of the contract

The implementation may choose specific package names, event encodings, output paths, batching windows, and retention limits. Those details belong in implementation specs unless they affect model-facing behavior.

The contract-level requirements are:

- stable `dlg_...` resources for delegate lifecycle and opaque `job_...` handles
  for shell work;
- foreground shell default with promotion to a durable background job on
  timeout; delegate creation returns after durable admission and has no
  `max_wait_ms`;
- typed automatic shell and direct-delegate terminal attention with durable
  no-loss/dedupe semantics;
- `job_watch` for source-owned condition-triggered notifications and v1 observer sidecar event/frame delivery;
- bounded shell-output inspection through the `job:<job_id>` transcript read
  and delegate conversation reads through `transcript_ref`;
- durable listing/history;
- clear stopped/runtime-lost restart behavior;
- observer/sidecar composition through `delegate(watch_parent:true)` + `job_watch(operation="create", source="parent")` + `communicate(next:"send_and_end_turn")`;
- nested shell jobs from subagents;
- no model-facing `wait`, `ack`, `kill`, `close_agent`, or `agent_id`.

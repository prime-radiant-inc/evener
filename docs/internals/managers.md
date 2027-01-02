# Manager sessions: protocol and revision mechanics

How Manager state, roster watches, question fences, completion watches and the hub binding work. For what users see, read [Automation](../automation.md#manager-sessions). The tool behaviour a Manager relies on is in the [Manager reference](../../internal/bundled/skills/operating-evener/references/managers.md).

## Manager property and projection

Anyone authorized to start a native Evener session can set **Manager** under
**Advanced** on the web or **Options** → **Agent** on iOS. The choices are
**Off** (the default), **All projects** and **This project only**.
The [AppWire](../appwire-protocol.md#manager-scope) start fields are optional:

| Role | `thread/start` | `evener serve` | Supervision through the session's own hub |
| --- | --- | --- | --- |
| Ordinary | Neither flag | Neither flag | No Manager authority |
| Global Manager | `manager: true` | `--manager` | All reachable projects, including both kinds of Manager |
| Project Manager | `manager: true`, `projectManager: true` | `--project-manager` | Ordinary sessions in the same Evener project, including on connected hosts |

The hub rejects `projectManager: true` without `manager: true` and rejects
Manager starts for ACP harnesses. The CLI also supports either flag with
`--acp-harness <id>` for an installed full-mode harness. One-shot runs have
no Manager mode.

The session saves both flags in its metadata. Resume, process restart and
Clear preserve them. Fresh roots, forks and delegates never inherit them.
A missing flag means false, so a Manager without a scope flag is Global.
The daemon reports `thread.evener.manager` and `thread.evener.projectManager`.
Navigation, saved index rows and live thread summaries carry the role even
when a saved detail read fails. The web and native clients show the role in
the session list and details. They cannot change it.

## Project admission

The [hub resolver](../../cmd/evener-hub/session_manager_project.go) compares
the bound caller and its targets in one [navigation snapshot](../product/session-activity.md#navigation-boundary).
It uses the shared recorded repository when available, otherwise the canonical
project key on its own host. It uses the owning hub's project information for
remote sessions. An identical path on another host does not suffice. A saved
session has no move operation, but an update to recorded origins can change
which checkouts the hub groups together. There is no saved list of grants.

Discovery filters live and saved sessions before paging. A direct reference,
a continuation or an earlier successful read grants no access by itself.
The hub checks each target of a control, including every mark in a batch and
every affected descendant of a recursive stop or deletion. It checks a
delegate's own project even when navigation hides the child. Before Clear,
shutdown or remote force stop can close a daemon, the hub checks every page
of the owner's delegate subtree. Local force stop checks the daemon's
ownership journal. Incomplete ownership blocks the action. Recovering a
Clear receipt or confirming an earlier shutdown does not close a daemon.
A job's journal and runner must both qualify.

Across Clear, the stable workspace ref locates the current holder. To read
retained history, the hub also checks the journal owner. Deleting the
workspace checks each retained holder's own role and project without making
stale session IDs addressable. When retrying a committed deletion, the hub
treats a holder as already removed only if it confirms the metadata is absent
and finds the deletion tombstone in the recorded state directory. If the hub
cannot confirm a role or project, it omits that target and refuses operations
on it. Confirmed targets remain usable.

Each operation still needs the tool and the target's ordinary capabilities.
Project scope limits supervision, not process access to files. Both scopes
use the hub's [scheduler](../product/scheduled-jobs.md#project-managers).
Ordinary [peer messages](../product/session-input.md#messages-from-other-sessions)
follow their own rules; a message to another Manager cannot answer its questions.

Only a native Global Manager can use `delegate` with `hub` to create an
independent top-level worker addressed by session ref. Without `hub`, ordinary
delegation creates an owned delegate addressed by `delegate_id` when allowed.
Either scope can use [same-project starts](../automation.md#sessions-that-start-sessions)
when enabled.

A full-mode ACP Manager can supervise existing sessions but has no `delegate`
tool to start independent workers. With [ACP delegation](../product/acp-harnesses.md#delegate-to-another-harness)
enabled, `delegate_start` creates an owned ACP child.

## Roster watch

A Project Manager sees only eligible sessions. The hub checks membership at
subscription and on reconnect. The runtime rechecks queued targets with the
hub before delivery. When grouping changes, the roster replaces the affected
Manager's view with a fresh scoped snapshot, even if empty. A session leaving
the project does not produce `disappeared`. Its individual watch pauses,
discards ineligible updates and resumes from current state when the hub can
confirm the target again. If the runtime alone sees a brief exclusion, it
reopens that subscription for a fresh snapshot. On recovery the watch delivers
a missed question once if it is still unanswered. Replaying the question does
not advance `every` a second time. The daemon stamps
`pendingQuestionId` from the same pending-set revision it supplies on
`thread/read`. Within a session instance and boot generation, a new revision
counts even if the turn stays the same. Other subscribers keep their own
observations.

When only some rows qualify at delivery, the roster sends those rows right
away and requests a fresh snapshot. It delivers still-current rows missed
by the first check without repeating unchanged rows the Manager already
received. If the hub withholds an update to a visible row and the worker
leaves the project, a replacement snapshot clears that row. A confirmed
deletion discards the pending row and leaves the roster running.

If the owner confirms deletion, even a paused individual watch ends. The
Manager receives a watch-end notice. Queued questions and completion details
for that target are discarded. A missing listing or an offline owner alone
does not end the watch.

The snapshot carries a waiting entry under the `idle` kind, and gaining or
spending a wake source raises no roster event, so a lane's current level is
observed on a fresh snapshot or in `job_list` discovery. A per-target watch
can also fire for the same change, so holding both can produce two wakes. A
roster watch create takes the ordinary `note` payload beside the hub object,
and that note rides every roster frame.

The broker confirms disappearance across two consecutive attention
publications. A genuine end is reported one attention tick later; a Clear
replacement retaining the same workspace ref is not reported as an end,
including when it leaves a one-tick gap. A changed session instance is reported
as `new`, locally or remotely, including on an ordinary reconnect after Clear.
An unpublished broker holds a subscriber's initial snapshot until its first
publication, so a reconnect before any published view compares that first view
with the prior baseline instead of announcing an empty roster. First
registration and resync recovery still deliver an explicit empty initial
snapshot when the Manager is the only top-level session. Unchanged ordinary
rebinds stay quiet.

The watch accumulates changes to different sessions while a notification is
pending and deduplicates revisions. After an interrupted stream or lost
revision, re-register for a fresh full snapshot rather than assuming the last
delta is complete. `job_list` discovery is a secondary read and may be
unavailable independently of the roster watch. See the
[roster design record](../superpowers/specs/2026-11-04-manager-roster-watch-design.md).

## Question fences

A question notice carries `pendingQuestion`, the session instance identity,
`askBootGeneration`, `askRevision`, `compositeList`, `compositeTotal`, and
`calllessCount`. The excerpt's call identity is `(turnId, callId)`, not call ID
alone. An append and a daemon restart can each deliver a new `needs_you` notice
while `askPending` and the attention level stay unchanged. Discovery also
carries `attentionLevel` and its published `attentionAsOf` observation, so lost
notices do not hide a waiting question. That observation can be older than the
row's current status.

Relay the evaluated answer through `delegate_send` with the observed
`expected_instance_id`, `expected_ask_revision`, and
`expected_ask_boot_generation`, alongside its existing mutation ID and input
mode. The ask pair is optional, but both fields must travel together; revision
zero is a real observation. The hub checks the target's `AskFence` capability
for start, queue and steer, reusing start's prepared row. Unfenced ordinary text
queue and steer keep their no-extra-read path.

The daemon compares the pair during admission. `ask-fence-mismatch` refuses the
answer without consuming questions; the same mutation ID replays that refusal.
Read the changed set and decide again before sending a new mutation. An
admitted reply resolves the captured set, leaving later appends pending through
consumption and restore. Clear still uses the separate instance precondition.

`listReason:"unavailable"` marks a truncated list without page support. A
fenced page or answer on an older daemon returns
`ask-fence-unsupported-on-daemon` before dispatch. Use bounded history reads to
locate full question content and the existing unfenced input path only with its
ordinary semantics; do not claim conditional protection that peer lacks. A
large old remote row can still exceed the Manager whole-read cap and return a
typed refusal instead of a partial answer.

A bounded roster segment can omit whole lane entries. Its `roster_dropped`
count, bounded dropped refs and `roster_recovery` instruction survive
coalescing. Project filtering subtracts excluded refs from the count.
The `unlisted` count still includes entries whose refs did not fit.
Read the named lanes with `job_status` and `read_transcript`. Discovery
helps recover the rest of a small fleet, but it is not a guarantee
that every lane in a large fleet fits one call. A truncation recovery marker is
separate from `roster_resync`, which still asks for watch re-registration.

## Discovery, task snapshots and history facts

Discovery is shallow: it lists source-qualified sessions and every configured
host, including an empty or offline host. It does not mark a session seen,
acknowledge a report, or reveal SSH paths, keys or host administration rows.
The response carries one `builtAt` moment for the whole snapshot. Each `Sources`
row says whether that source `answered`, was `attempted-failed`, was
`skipped-unattached`, or was `not-selected` by an explicit filter. Explicitly
naming multiple sources preserves fail-whole behavior: one named source's typed
failure fails the read rather than serving a partial list.

Locally probed roster rows report `probeState` as `fresh` or `retained`.
A fresh row can carry its running `activeTurnId` and
`activeTurnStartedAt`; a working row with no running subagent can also carry
`quietForMs`, measured at `builtAt`. A retained row keeps durable facts but
omits those volatile turn and activity facts. A crashed local lane remains in
discovery with `status.type: systemError`, `crashed: true`, and retained probe
state, but cannot receive a live read, model query, session-tool binding, or
route. Disk-index and read-only alias rows carry no fleet facts. Remote rows
keep the remote source's ordinary status, question and failure facts but omit
the local hub's active-turn, quiet, probe-state and crash fields.

Use `job_list` with `hub:{mode:"activity",ref,resource:"summary"}` for
counts/context, or `resource:"delegates"`, `"jobs"`, or `"watches"` with
`cursor` and `limit` for the corresponding bounded collection. The owner
and scope come from the existing activity methods, not navigation rows.
Activity follow-ups retain the selected resource, subtree or session scope,
and page limit, so a later page never silently narrows the read.

Use `job_list` with `hub:{mode:"tasks",ref,offset,limit,snapshot}` for the
complete task descriptions and prompts. Omit offset/snapshot on the first page;
its default limit is 50 and maximum is 200. Follow `nextOffset` with the
returned snapshot and original page limit. The token is the SHA-256 identity
of the complete ordered authoritative list, canonical ref and session instance,
not a clock or page counter. Changes anywhere in that list return
`snapshot_changed` instead of a mixed continuation; restart at offset zero.
`data:null` means task data is unavailable; `data:[]` means the authoritative
list is empty. An unknown or changing instance cannot mint a task token.
History results include `servedFrom`, `asOf` and the serving view's
`latestExecutionTurnId`. Saved fallback also names `live-read-empty` or
`live-read-failed`; it does not prove the running session has no newer work.
Compare the status read's `instanceId` and `activeTurnId` with the history
view's live `instanceId` and execution frontier before treating an answer as
current. Saved history has no live instance. An absent frontier, or an explicit
`servingFactsUnavailableReason`, means evidence is missing, not that history is current
or stale. `asOf` for saved history marks the file-stat coverage moment, not the
end of the read. See [serving facts](../product/history-content.md#serving-facts-and-status-comparison).

## Binding and transport

Session configuration supplies the Manager schemas and guidance independently
of transport availability. A disconnect leaves that tool surface intact;
individual calls may report unavailable while healthy ordinary work continues.
Calls made during runtime binding installation wait until replies can be routed.
Installation refusal or disconnect releases those calls as unavailable; caller
cancellation ends its wait without sending an operation.
Ending a Watch stops observations waiting to send. An observation already admitted
to the wire finishes within the existing write budget under the binding's lifetime,
so cancelling one Watch preserves the shared connection. Binding shutdown cancels
accepted writes; genuine write failures retire the connection.
The authenticated connection supplies caller identity. The hub reads the
daemon's Manager role and scope for watches and Manager operations. Tool
arguments cannot grant a role or select the caller's project. Private input
and approval requests carry the authenticated actor across the hub bridge;
queued and recorded input retain its ref and scope. Peer tools and ordinary
session spawning use their own grants.

## Completion watches

A completion watch follows the recorded question-to-answer relationship across
successive answers, including a watch attached while a question is pending.
Unrelated work cannot complete it. If the hub cannot confirm project membership
while reading an answer verdict or refreshing its history cut, the Project
Manager keeps the watch and reopens the stream from a fresh snapshot once the
target qualifies again. Other transient continuation failures retry the
original candidate under the same watch ID, preserving pending deliveries. The
existing subscription consumer uses two seconds per call, two seconds between
retries and at most five consecutive failed calls, with an interruption notice.
Clear, replacement or subscription cancellation stops recovery. Permanent
request/evidence failures and exhausted retries end the watch explicitly rather
than guessing. Cancellation checks between reads do not impose a hard wall-clock
bound on catch-up or underlying OS I/O; see
[completion evidence](job-control.md#manager-observation-evidence).

After a watch ends, the notification queue keeps its completion until the hub
can check both projects. A connected host can still have an incomplete listing:
a retained display row alone cannot confirm a project. The queue retries the
check, delivers the notice if the target qualifies, and discards it on confirmed
exclusion or deletion. Other roster entries with confirmed projects still flow.

Manager `job_watch` supports local and remote targets through the same shared
hub subscriptions as human clients. For an existing remote worker, attach
`job_watch(operation="create", hub={ref:"HOST:WORKSPACE_ID",events:["question"],completion:true})`
before sending input. Hub watch creates take the ordinary watch arguments that
apply to a session watch: `note` rides every delivery, and `every` throttles
observation fires where the hub object selects exactly one event kind.
Arguments that cannot apply to a session watch — job-output triggers, self
timers, assistant.tool filters — are refused with an error naming the
argument. Remote question/answer/completion and saved Manager
attribution are checked through real two-hub SSH acceptance, without a browser.
An idle completion watch anchors to the latest execution identity in the same
indexed history cut as its snapshot, not a later model-change or delivery turn;
an active turn takes precedence, and empty history supplies no anchor.
Clearing a Manager watch leaves human subscribers attached. Local no-browser
sandbox approval is qualified; approval caused by a live remote prompt remains
unexercised end to end.

An in-process owned child can also be watched by its canonical child ref. Its
list and read identify the child session, but `instanceId` names the current
serving root session and its boot generation is root-qualified. Root replacement
invalidates that observation identity. A completion-enabled watch observes child
`communicate` events: completion is certified by the accepted terminal
communicate itself — its recorded acceptance ending the delegate's turn — never
by a quiet yield (`next="log_quietly_and_end_turn"` or automatic bare-text quiet park). Watching a child does not
make it eligible for sandbox approval: approval remains root-only, and ordinary
delegated controls are unchanged.

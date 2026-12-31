# Manager sessions: protocol and revision mechanics

How Manager state, roster watches, question fences, completion watches and the hub binding work. For what users see, read [Automation](../automation.md#manager-sessions). The tool behaviour a Manager relies on is in the [Manager reference](../../internal/bundled/skills/operating-evener/references/managers.md).

## Manager property and projection

Anyone authorized to start a native Evener session can set `manager: true` in
the AppWire `thread/start` parameters. Manager is an immutable session
property: an existing session cannot gain or lose it.

Choose **Start as Manager** under **Advanced** on the web or **Options** on
iOS. The hub rejects `manager: true` for ACP launches.

From a shell, `evener serve --manager` starts a native Evener Manager. To use
an installed ACP harness configured for full mode, run
`evener serve --manager --acp-harness <id>`. A one-shot `evener` invocation
has no hub connection, so it has no Manager mode.

A Manager can observe and control local and remote sessions its hub can reach,
regardless of who started them. For a native Manager with the `delegate` tool,
`delegate` with `hub` creates an independent top-level worker addressed by
session ref. Without `hub`, ordinary delegation creates an owned delegate
addressed by `delegate_id` when allowed.

A full-mode ACP Manager can supervise existing sessions but has no `delegate`
tool to start independent workers. With [ACP delegation](../product/acp-harnesses.md#delegate-to-another-harness)
enabled, `delegate_start` creates an owned ACP child.

The session saves the bit in its metadata. Resume, process restart and Clear
preserve it. Fresh roots and forks do not inherit it; a new Manager requires an
explicit `manager: true` start. A missing bit means false, so existing sessions
remain ordinary without migration.

The daemon reports `thread.evener.manager`, and the hub reads that projection
rather than storing a separate preference. Web **Session Details** and native
**Session Info** show a read-only Manager indication. Navigation summaries
carry the same bit, so rail session rows mark a Manager with a Manager chip at
every list density, and the row hover card lists `Role: Manager` unless the
viewport is too short to show the role. Normal refresh preserves
loaded history pages when their source identity still matches, and preserves
unsent input. Reconnect may replace stale pages with the latest authoritative
window.

## Roster watch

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
coalescing. Read the named lanes with `job_status` and `read_transcript`;
discovery helps recover the rest of a small fleet, but it is not a guarantee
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
The authenticated connection supplies caller identity. The hub checks the
daemon's Manager projection for watches and all session operations except peer
listing and messaging. Those two operations require `peer_messaging` on the hub
instead. Tool arguments cannot grant Manager status or choose a different caller.

## Completion watches

A completion watch follows the recorded question-to-answer relationship across
successive answers, including a watch attached while a question is pending.
Unrelated work cannot complete it. A transient continuation read retries the
original candidate under the same watch ID, preserving pending deliveries. The
existing subscription consumer uses two seconds per call, two seconds between
retries and at most five consecutive failed calls, with an interruption notice.
Clear, replacement or subscription cancellation stops recovery. Permanent
request/evidence failures and exhausted retries end the watch explicitly rather
than guessing. Cancellation checks between reads do not impose a hard wall-clock
bound on catch-up or underlying OS I/O; see
[completion evidence](job-control.md#manager-observation-evidence).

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

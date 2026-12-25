# Lifecycles

The product has independent lifecycles, local protocols and projections. This
page maps shared declarations and important recovery owners; it is not an
exhaustive inventory of stateful code. Shared lifecycle vocabulary is declared
in [`appwire/lifecycle.go`](../../appwire/lifecycle.go); clients consume its
generated catalog rather than duplicate those declarations.

An agent can read the live registry with `evener doctor lifecycle --json`, or
with the `doctor_evener` tool and `command: "lifecycle"`. That command takes no
selector and reads no state root.

## How the layers fit

```mermaid
flowchart LR
    Authority[Durable records or local state] --> Owner[Owner guards and recovery]
    Owner --> Wire[Wire projection]
    Wire --> Client[Client display class]
    Registry[appwire lifecycle declarations] -.->|predicates where consumed| Owner
    Registry --> Catalog[Generated client catalog]
    Catalog --> Client
    Registry --> Doctor[doctor lifecycle]
```

The owner decides transitions, admission and recovery from its records and
current identity. A declaration describes vocabulary, edges and classification;
it does not install runtime guards. The [delegate fold](../../agent/internal/delegatestore/fold.go)
and [host-operation store](../../cmd/evener-hub/internal/hostops/store.go) consume
the declared edge predicate; other owners retain their own guards.

A projection describes evidence, not authority to change it. Wire facts such as
`terminal` and `resumable` must be read in their entity's scope. Clients consume
the generated TypeScript unions and `LIFECYCLE_MACHINES` for shared
classification; doctor reads the same declarations. Local protocols can remain
explicit in their owning code without entering the registry.

A state's **class** is one of `active` (work is in progress or owed),
`waiting` (waits on a person), `idle` (no work in progress and no completed run
in this state: resting, not started, or resumable), `settled` (a run finished,
or the entity is done and may be reopened), `failed` (something broke),
`neutral` (ended deliberately), or `ended` (no live entity to act on: closed,
removed, or not loaded). **Terminal** is a declared fact meaning no legal edge
leaves that state in the declared machine. Missing edges alone do not establish
terminality: observation-only and unknown states need not be terminal. Unknown
state names are not terminal. Class and terminality are independent: a failed
session observation rests (`threadStatus.systemError`) and is not terminal,
while a cancelled job is neutral and terminal.

## Registered machines

| Kind | Owner and durable authority | Projection and consumers |
| --- | --- | --- |
| `session` | [`agent.Session`](../../agent/session_state.go), `s.state` under the session mutex; restore re-derives it from history | Wire `ThreadStatus.type`; hub navigation, rail, web pane, phone session view |
| `threadStatus` | Observation, not an owner: the wire and navigation status vocabulary | `ThreadStatus`, `NormalizeState`, `attentionState`, `humanizeState` |
| `turn` | Transcript turns (`agent/schema`, `appwire.Turn`) written by the session | `TurnStatus`; web and phone transcript rows |
| `job` | [`agent/internal/jobstore`](../../agent/internal/jobstore) event log (`jobs.jsonl`) | `JobActivityJob`, `job_status`, `job_list`, activity counts and dots |
| `delegate` | [`agent/internal/delegatestore`](../../agent/internal/delegatestore) delegate journal, folded `Phase` | Wire `lifecycle`, `phase`, `status`, `resumable`; activity tree, sidebar, phone subagents |
| `delegateRun` | The in-memory subagent model ([`agent/subagents.go`](../../agent/subagents.go)) and the durable run outcome | `SubagentStatus`; legacy subagent results and diagnostics |
| `delegateOutcome` | `delegatestore.OutcomeStatus` in the delegate journal | Wire `outcome`; terminal delegate rows and reports |
| `watch` | [`jobstore`](../../agent/internal/jobstore) watch events plus the live `jobManager.watches` registry | `SessionWatchState`; activity watches, doctor watches |
| `task` | [`agent/task`](../../agent/task/task_store.go) task store | `TaskStatus`; task sheet and pane |
| `goal` | [`agent/internal/goal`](../../agent/internal/goal/goal.go) plus session meta | `GoalState.status`; status chip and `/goal status` |
| `hostOperation` | [`cmd/evener-hub/internal/hostops`](../../cmd/evener-hub/internal/hostops) operation store | `OperationState`; host operations page and `evener/host/operations` |
| `mutationProjection` | [`agent/session_client_mutation`](../../agent/session_client_mutation.go) journal | `MutationProjectionState`; transcript reconciliation |

### Session

States: `idle`, `active`, `awaiting`, `closed`. `closed` is terminal.
`idle -> active`, `idle -> awaiting`, and any open state may move to `closed`.
`active` returns to `idle` or `awaiting`; `awaiting` returns to `active` when
the human answers, or to `idle` when autonomous work takes over.

The daemon enters `awaiting` when an `ask_user` question is pending or when a
`communicate` call used `next="send_and_await_answer"` to stop for a free-form
answer or partner action. A final reply clears either pause and rests `idle`; a
quiet `log_quietly_and_end_turn` yield (or automatic bare-text quiet park)
keeps an awaiting-answer pause. `WireState` may raise a resting state to
`active` when the session owns work that can start its next turn without user
input, or owes an idle delegate news it can pass on now. What a Stop holds back
does not count, nor does news for a delegate whose
[failed run bars it](#delegate-run-and-outcome), nor a delegate that already
works: its own state shows that. A session stopped by a transcript it cannot
write stays at rest: its waiting work starts only once the stop ends.

### Thread status

Observed states, no owner transitions: `idle`, `active`, `awaiting`,
`warning`, `closed`, `notLoaded`, `systemError`, `restartRequired`. On navigation
surfaces, a pending question, an awaited answer (`awaitingAnswer`), or a pending
approval keeps its attention state; an `ask_user` question and a `communicate`
call with `next="send_and_await_answer"` are the producers of an `awaiting`
turn. Legacy or remote wire frames that report `awaiting` without a pending
question, an awaited answer, or an approval normalize to Idle rather than Needs
you. Clients normalize `closed` to `ended` and `systemError` to `errored`.
`idle` and `systemError` are resting; `systemError` is a failed rest, which is
why resting is a declared fact rather than a class comparison.

A thread is `active` with no running turn while its session compacts at a
client's request. See [requested compaction](#requested-compaction).

### Turn

States: `inProgress`, `completed`, `failed`, `interrupted`. The three latter
states are terminal in the declared span. Execution recovery can reclaim a
client-mutation turn under the same ID with a recorded reopen marker; the
[execution owner](../../agent/session_execution.go) retains that protocol rather
than applying the declared graph as a blanket journal-write guard.

A daemon that dies during a tool call leaves the turn and the call `inProgress`
in history. The hub
[starts the session again](message-recovery.md#a-session-that-crashed-with-messages-to-run)
when a message opened that turn or still waits. The next run of the session
settles the call there as `interrupted`, for every client and every later read.
A restore completes the turn it abandons; a turn that recovery reclaims records
its reopen, and either record ends every call the turn left unanswered, in
whichever round, however many rounds follow. The transcript
[index](../../internal/transcriptindex/build.go) and
[whole-file reader](../../internal/apptranscript/logical_turn.go) derive this
from the recorded entries, so older transcripts read the same way. A legacy
entry names no turn whose end would settle its calls, and a daemon that writes
such entries may still be running the last one. A legacy call without a result
reads `interrupted` once a later entry shows that the session moved on: an input
or a turn that ends the wait for results, not a marker or a delivery alone. The
last call of a conversation nothing was added to stays `inProgress`. A legacy
result recorded after all completes its own call, wherever it was recorded.

The [model](../../agent/history_repair.go) hears the same: its request answers
the call with an error saying that the output was never recorded and that the
call may not have finished. A reclaimed turn
[records that result](../../agent/session_execution_answered.go) behind its
reopen, once for each call its last round left without one, and a message
already delivered gets its delivery result instead. A final answer among them
does not count as the turn's accepted reply: the turn goes on, and only its
completion names that reply. The recorded result is
readable in the call's body and leaves the call `interrupted`. When other input
already follows the round, the result stays in the model's request alone, because
a result recorded there would no longer follow its call.

Until the session runs again, the browser, the shared native client and the
Swift iPhone client show the call as `interrupted`, the status its settlement
records. `callsAreCutOff`, in the [shared
client](../../appwire-client/typescript/transcriptHistory.ts) and in the [iPhone
client](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/OverlayDisplay.swift),
applies this only while the session is shut down and the read's
[serving facts](history-content.md#serving-facts-and-status-comparison) name no
fallback: a fallback read stands in for a daemon that did not answer, so its
open call stays open. This is a display rule. Neither the transcript nor the
client's held history changes, because versions, not statuses, decide which
copy of a row wins.

A turn whose final answer is recorded is over even if the daemon died before it
recorded the end. [Restore](../../agent/session_execution_answered.go) records
the missing tool results and a `completed` completion dated to the answer, and
does not call the model for that turn again. A call cut off beside the answer
then reads `failed`, with a result that says its outcome is unknown. If a later
turn already follows that answer, only the completion is recorded, because tool
results must stand right behind their calls. A message that only reported progress does not end the
turn, and neither does an answer a configured Stop hook had not yet decided on:
those turns are reclaimed. The hook's decision is saved only with the
completion, so an answer it had already allowed also runs again if the daemon
dies in the short gap between the two. A turn an accepted Stop
names ends `interrupted`, wherever between the Stop and the recorded end the
daemon died.

A turn that ended in a running daemon is over too, answered or not, whatever
the disk refuses to record about its end. Its message is settled in the
[mutation store](../../agent/session_client_mutation.go) at once, so nothing
runs it again when the disk takes writes, and the store saves that settlement
with its next write, a retry of its own, or at close. A stopped session admits
input only after the store holds it. A daemon that dies before any of them
settles the message on restore, from the recorded answer or completion.

A turn that only the disk cut short is not over, whatever began it: a message,
the notice of a job or a watch, a helper's news, a steer or an active goal. When
a [stopped session](../../agent/session_fail_closed.go) finds its disk taking
records again, it reads back what the transcript holds of the turn and settles it
as restore does: a recorded final answer finishes it, an accepted Stop ends it
`interrupted`, and any other turn is reclaimed and reopens. The output it had
recorded stays, every tool call has one result — the real one where the session
still had it, otherwise one that says the outcome is unknown — and no tool is run
again on the turn's behalf. A reply of the model that the disk refused is kept
with the stop, recorded before the turn goes on, and used instead of asking
again; a Stop, or a steer sent meanwhile, takes that use from it, and after a
crash the model is asked again. Tool rounds it had recorded, before a crash or a
stop, count against its round limit, and its message is not charged again. A
steer sent meanwhile joins the turn before the next model call; starts and queued
messages run behind it in the order they were accepted. A turn that a steer began
stays that person's input, whatever wake it goes on with. The turn of a goal that
was cleared or replaced meanwhile closes `interrupted` instead.

A turn that a notice or a steer began goes on after a restart too, because its
news counts as delivered from its first model request on, and nothing would ask
about it again. Restore reclaims it while it is the last turn, had not ended, and
no accepted Stop names it, whether the disk, a crash or the daemon's orderly
shutdown cut it short. One whose last round asked the person something or yielded
without a word was over, and closes. So does a turn of notices alone that ran
again three times in a row without finishing a round of calls: it runs ahead of
every accepted message, so one that ends its daemon each time would keep them
waiting. Its news stays in history for the next turn. A turn with a steer in it
has [the hub's
bound](message-recovery.md#a-session-that-crashed-with-messages-to-run), as a
message has. A helper's news stays owed until a turn that answered it has ended,
so a restart begins a new turn for it, and a restored goal [has no wake of its
own](friction.md#r07-restored-goals-without-a-wake).

A session keeps the bodies of older turns in its transcript alone, and [reads them
back](../../agent/history_stub.go) before it asks the model. While the disk
refuses that read with an I/O error, the turn waits where it is and reads again,
first after a quarter of a second and then up to every five seconds, until the
disk gives the bodies or a Stop ends the turn. Input accepted meanwhile waits
behind it as behind any running turn. After ten minutes without one good read the
turn ends with its error, and so does at once a turn whose transcript is damaged
or gone. A read that is refused behind the turn's recorded answer changes nothing
about the turn.

A model picked while a turn runs takes effect at that turn's end, and the
session metadata names it as soon as it is accepted. A daemon that ends first
restores the session on the picked model, and a turn that recovery reclaims
continues on it. The metadata carries only the fallbacks the picked model can
use. If the switch fails to apply, the metadata names the running model again.

### Job

States: `running`, `completed`, `command_exited_nonzero`, `command_killed`,
`failed`, `exhausted`, `cancelled`, `stopped`. A job is created `running` and
moves once to a terminal status. `stopped` with the reason `runtime_lost` says
that nobody saw the job end; an end that was seen replaces it.

Stopping a delegate ends the jobs at and below it, each with the outcome it had.
The jobs of every other delegate keep running, and a job whose process this
daemon still has is never `runtime_lost`.

A restart settles the delegates that were at work when the daemon died, and with
them their running jobs, at every depth. A job ends once, in the journal of the
session that ran it; the copy in the parent's journal takes that end over, at the
next restart if this one could not write it. A journal that cannot be read holds
up only the copies of its own jobs: the conversation warns once and works on, and
the copies end when the journal can be read again, in the running daemon or after
a restart. When the delegate is closed for good instead, nothing waits for its
journal and the copies end as `runtime_lost`. A delegate that was at work is not
woken for this, nor when its files can be read again. It learns what became of its jobs when somebody next writes to it
or other news wakes it. See [a delegate's lost
jobs](../../agent/delegate_lost_commands_test.go).

`completed` is the only success. `command_exited_nonzero`, `command_killed`,
`failed`, and `exhausted` roll up as failure. `cancelled` and `stopped` roll up
as neutral. The rollup is `JobOutcome`, shared by the activity tree and the
client.

A delegate activation job is the compatibility case: its record status has
historically carried the delegate's aggregate phase (`idle`, `settling`,
`stopping`, `closed`). The `job_list` status filter accepts both vocabularies
for that reason. New surfaces should read the delegate machine for those rows.

### Delegate

The durable aggregate phase has states `idle`, `running`, `settling`,
`stopping`, `closed`. `closed` is terminal. The fold permits
`idle -> running`, `running -> settling`, any open phase to `stopping`,
`stopping -> stopping` (a repeated stop request), and any phase except `closed`
to finish into `idle` or `closed`.

A delegate row on the wire carries several facts from this machine:

- `phase` is the durable aggregate phase above.
- `lifecycle` and `status` are the run-active projection: `running` while a
  run is open, otherwise `idle`.
- `outcome` is the last run's `delegateOutcome`.
- `terminal` means an outcome exists and no run is open.
- `resumable` means a new run may start.

A terminal row is read by its outcome, not by a stale phase. A delegate with
delivered input it has not consumed yet carries `needsAttention`; that means
the delegate owes itself a turn, not that a person is blocked. The shared
subagent dot still accepts the legacy phase-valued attention vocabulary from
older producers.

A delegate whose command journal, transcript, metadata or working directory
cannot be read is temporarily unavailable. This is not a phase and is not
saved: every start of the root looks at the files again. The root and the other
delegates restore and work; the unavailable delegate keeps its phase, files and
unfinished obligations, starts no run (nor do the delegates below it), and is
never reported as completed. Its unreadable file stays as it is. The agents
above it get a notification with the delegate and the reason, once for the same
damage however often the root starts. The running root retries with backoff, at
most a minute apart, returns the delegate to the work it owes once its files can
be read, and tells the same agents. A file that is missing during a retry decides
nothing; only a start closes a delegate for one. A refusal names the damage found
last. Only its files keep a delegate away: when something else goes wrong during the
return, such as a delegate that cannot be opened, the root warns, the delegate is
back, and its work is retried like that of any other delegate.

A stop aimed at an unavailable delegate is refused, because nobody can say yet
what it would settle. A stop of a delegate above it, and one already under way
when the root starts, complete: when the delegate returns, its commands and the
messages it got before that stop count as stopped, and it starts no run for
them.

### Delegate run and outcome

The run status is `running`, `completed`, `failed`, `exhausted`, `cancelled`,
`stopped`; everything but `running` is terminal. The terminal outcome uses the
same vocabulary without `running`.

`completed` rolls up as success; `failed` and `exhausted` as failure;
`cancelled` and `stopped` as neutral.

A start is recorded before the delegate is built, so one that then fails ends its
run `failed`. The owner gets that failure as the run's report, once; the error in
the call that started the delegate describes the start and does not replace the
report. Its owner waits for no run that never began, whether or not the disk
takes the failure. A stop that settles the run first ends it `stopped`, and the
owner's report says so.

An end the journal refuses is written once the journal takes writes again,
whoever owes it. Until then the run stays `running`, or stopping, and the daemon
retries with backoff: a finished run and a failed launch
[keep their outcome](../../agent/subagents.go), a failed start
[its failure](../../agent/delegate_create.go), and a stop
[goes on](../../agent/delegate_tree_stop.go) to its completion. A stop takes the
end of the runs it covers over from their own retries, and a close takes over
from both. A restart settles what a lost process left open.

A run that fails [bars its delegate](../../agent/delegate_run_bar.go) from the
runs the daemon starts by itself, so a failure does not repeat on its own. The
owner gets the failure as the run's report, news for the delegate stays owed to
it, and its owner rests meanwhile. The next message to the delegate ends the
bar, and so does a restart; the release of the idle runtime does not. When only
the disk ended the run, nobody has to resume anything: the daemon keeps the
runtime and tries the delegate's files with backoff, and once they take writes
the delegate runs for what it is owed, a report that the disk refused it
included. News that such a run already showed the model stays owed as well,
because what the model made of it was not recorded. When the disk keeps cutting
the runs short, they start further apart, up to a minute.

### Watch

States: `armed`, `ended`, `unknown`. `armed -> ended`; `ended` is terminal.
`unknown` is retained evidence that cannot establish liveness and has no
transitions. A watch record's `active` boolean and its `armed`/`ended`
projection state the same fact; do not introduce a third.

### Task

States: `open`, `in_progress`, `done`, `cancelled`. The task store accepts every
non-self transition; `done` and `cancelled` are settled but not terminal
because reopening clears `completed_at`. Only one task may be `in_progress`.
Writers from every session sharing the store serialize across processes, so an
ACP harness and its parent cannot interleave a read-modify-write.

### Goal

States: `active`, `complete`, `blocked`. `complete` and `blocked` are terminal.
`SetTerminal` only moves an `active` goal.

Setting, replacing or clearing the goal writes the session meta before the
request is answered and before the goal starts work, so a confirmed change
survives a daemon crash. When that write fails, the change applies to the
running session and a warning says that it was not saved, as for the session's
other settings.

### Goal admission

An eligible goal admission sends the full `goal.Render` reminder as a real
continuation record: a would-be stop with an eligible goal, a fresh drive,
or an objective whose delivered generation has changed. The one suppression
is narrow. At a scheduling cut in the same drain, a 30-round cap, an
observer yield or a pending notification, the worker labels the boundary as
more work, and an objective whose reminder is already delivered resumes
without a new copy: the next turn opens with the ordinary turn-start signal
and no second goal record, while the server re-samples the goal, queue, ask
and frontier facets so the live view stays current. The suppression expires
with its drain, and a due admission can also stand down without running, for
a cleared or blocked goal, parked dependents, or higher-priority input.

### Host operation

States: `pending`, `running`, `complete`, `failed`, `interrupted`,
`orphan-unverified`. `complete`, `failed`, and `interrupted` are terminal. The
store rejects every transition out of a terminal record.
`orphan-unverified -> interrupted` is legal; no other resolution is allowed.
A move absent from the declared graph is refused. The store also accepts a re-publish of
`pending`/`running` and entry into `orphan-unverified` from `pending`/`running`,
because those are durable historical facts.

The [web operation reader](../../cmd/evener-hub/frontend/src/stores/hostOps.ts)
uses `lifecycleStateIsTerminal("hostOperation", state)` for classification.
`operationNeedsRead` separately owns polling: an unread terminal seed still
owes its first read, `orphan-unverified` and unknown states keep polling, and a
`gone` record owes no read. See the [store transition tests](../../cmd/evener-hub/internal/hostops/sequence_test.go)
and [client polling tests](../../cmd/evener-hub/frontend/src/stores/hostOps.test.ts).

### Mutation projection

States: `pending`, `reflected`, `removed`. `removed` is terminal. A mutation
may be reflected or removed without ever passing through the other.

## Local protocols and projections outside the registry

These entries include locally explicit machines, composite protocols and pure
classifiers. A shared consumer can justify a shared declaration, but not every
protocol needs a registry entry. Keep transitions and recovery with the existing
owner; a presentation classifier is not another transaction owner.

| Protocol or projection | States or evidence | Owner or classifier |
| --- | --- | --- |
| Notification delivery (`jobstore.NotifyState`) | `not_armed`, `pending`, `delivered`, `consumed` | jobstore owner notification ledger |
| Persisted turn completion (`schema.TurnCompletionStatus`) | `completed`, `failed`, `interrupted` | execution turn record written by the session; the persisted subset of the turn machine |
| Task completion gate (`events.TaskCompletionState`) | `ready_for_final_output`, `waiting_for_blocking_delegates` | session goal/task completion decision |
| Transcript index turn window | `open`, `closed` (`Open` and `Started` markers) | [`internal/transcriptindex`](../../internal/transcriptindex), [`internal/apptranscript`](../../internal/apptranscript) |
| Client mutation operation | `inFlight`, `applied`, `rejected`, `terminal`; disposition `reserved`, `replayed`, `joined` | [`agent/session_client_mutation`](../../agent/session_client_mutation.go) |
| SSH connection | `disconnected`, `preflighting`, `deploying`, `restarting`, `attaching`, `attached`, `reconnecting` | [`cmd/evener-hub/internal/sshconn`](../../cmd/evener-hub/internal/sshconn) |
| Launch configuration trust classification | `absent`, `untrusted`, `trusted`, `changed`, `rejected` | [`launchconfig`](../../internal/launchconfig), classifies configuration and trust evidence |
| Session deletion | `deleting`, `deleted` | [`hubcore/deletion_store.go`](../../cmd/evener-hub/internal/hubcore/deletion_store.go) |
| Favorite authority classification | `complete`, `incomplete`, `ambiguous`; decision `valid`, `confirmed-invalid`, `dormant` | [`hubcore/favorite_authority.go`](../../cmd/evener-hub/internal/hubcore/favorite_authority.go), a pure read-time classifier that leaves stored decisions intact |
| Model availability | `success`, `empty-success`, `failure`, `timeout`, `limited` | [`agent/internal/modelavailability`](../../agent/internal/modelavailability) |
| API log settlement | `settled`, `unsettled`, `unknown_outside_range` | [`agent/apilog_read.go`](../../agent/apilog_read.go) |
| Thread clear journal | `reserved`, `applied` | [`server/thread_clear_journal.go`](../../server/thread_clear_journal.go) |
| Client connection | `idle`, `connecting`, `ready`, `reconnecting`, `closed` | [`appwire-client`](../../appwire-client/typescript/client.ts) |
| Provider sign-in (phone) | `idle`, `starting`, `device`, `browser`, `authorized`, `expired`, `error` | [`mobile-native/providerSignIn.ts`](../../mobile-native/src/providerSignIn.ts) |
| Provider credential editor (web) | `idle`, `saving`, `refreshing`, `checking`, `review`, `result`; push state `idle`, `pending`, outcome | [`ProviderConnection.tsx`](../../cmd/evener-hub/frontend/src/panes/settings/sections/credentials/ProviderConnection.tsx) |
| Plugin display classification (web) | `failed` (broken), `ended` (disabled), `idle` (installed and enabled) | [`PluginRow.tsx`](../../cmd/evener-hub/frontend/src/panes/plugins/PluginRow.tsx), not plugin installation or removal authority |
| MCP OAuth credential | Record state `ok`, `refresh_pending`, `reauth_required`; visible state `unsigned`, `signed_in`, `needs_auth`, `reauth_required`, `refreshing`; pending required scopes and denied scope sets | [`agent/mcpauth`](../../agent/mcpauth) token store and `TokenManager`; hub and CLI login services, daemon and probe readers |
| Workspace, pane lifetime, user interface reading demand | Client runtime records | [`shell/workspace.ts`](../../cmd/evener-hub/frontend/src/shell/workspace.ts), [`shell/paneLifetime.ts`](../../cmd/evener-hub/frontend/src/shell/paneLifetime.ts) |
| Composer outbox and pending send | Outbox `submitting`, `blockedUnknown`, `canceled`, `superseded`; pending turn also `accepted`, `claimed`, `held`; recovery `rejected`, `orphaned`, `editing` | Shared [`state/mutation`](../../appwire-client/typescript/state/mutation); web [IndexedDB storage](../../cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts) and [thread store](../../cmd/evener-hub/frontend/src/stores/threads.ts); native [SQLite-backed runtime](../../mobile-native/src/nativeMutationRuntime.ts) |

`superseded` retires dispatch of a predecessor, not its evidence: its identity
and attempt evidence remain available to settle a late receipt or refusal.
The [record types](../../appwire-client/typescript/state/mutation/records.ts)
separate local outbox state, accepted copies and recovery kind from the daemon's
mutation admission and transcript projection. `held` is input a session accepted
and [shut down before running](message-recovery.md#input-a-stopped-session-still-holds).

### Requested compaction

A compaction a client asks for (`thread/compact/start`) is work of the session,
not of the request. Once the daemon has begun it, it goes on when the client,
the hub or the line between them goes away, and it keeps the daemon from
retiring. It ends when it is done, when it fails, or with Stop, Clear or the
close of the session; one that is stopped leaves the history as it was.

A session has at most one, and every later request joins the one that runs. A
request is answered with the outcome when the compaction ends within 25 seconds
of that request's arrival. After that it is answered as accepted, which says
only that the compaction goes on: the answer comes before a client gives up on
its request, which it does after 30 seconds. A request whose client leaves is
dropped alone. A failure is published once as a session warning when any request
was answered as accepted or left before it; requests still waiting are answered
with it all the same. When every request was answered with the failure, there is
no warning. A compaction that Stop, Clear or the close ended publishes none.

While it runs, the thread is `active` for every client, which offers Stop.
A client does not call the compaction finished on an answer without an error,
and one that gets no answer within its request's time takes the request for
accepted and shows no failure: the status tells that the compaction runs and
when it is over. A refusal, or a connection lost before the answer, is shown.
Messages and Clear are taken all the same: a message starts its turn at once,
and the entries it adds stay behind the summary. Automatic compaction in such a
turn keeps its own rules: of two that finish, the later one folds again on what
the first left. A pending question refuses a new request (see
[session questions](session-questions.md#compaction-and-recovery)).

The [session](../../agent/session_compaction_request.go) owns the work, and the
[server](../../server/server.go) publishes the status.

### MCP OAuth

The credential record for one `(issuer, canonical endpoint)` is owned by
[`agent/mcpauth`](../../agent/mcpauth) on the host where the MCP server is
reached. Its record state is `ok`, `refresh_pending`, or `reauth_required`; the
visible state is `unsigned`, `signed_in`, `needs_auth`, `reauth_required`, or
`refreshing`, with grantable pending required scopes and generation-bound
denied scope sets reported separately. Status readers (`StatusForConfig`) filter
credentials by configured OAuth client and choose deterministically by newest
sign-in generation, then state rank (`ok` > `refresh_pending` >
`reauth_required`), then lexical issuer order, reporting an expired
non-refreshable `ok` record as `reauth_required`.

- Anonymous cold handshakes remain allowed on non-loopback HTTP/SSE endpoints;
  HTTPS-or-loopback enforcement applies when entering OAuth challenge/metadata
  handling or attaching a bearer token. Only HTTP 401 and step-up HTTP 403
  Bearer insufficient-scope challenges enter the auth state machine; plain or
  non-step-up 403 responses pass through unchanged without metadata discovery or
  `needs_auth` lockout.
- A cold 401 challenge attaches an unexpired `ok` record or refreshes an expired
  `ok` record before retrying, persisting fresh challenge metadata even when the
  authenticated retry succeeds. With no usable record it records the endpoint
  challenge under the per-endpoint challenge lock (merging/preserving existing
  scopes) and reports `needs_auth` without starting interactive sign-in.
  Interactive login sends one transport-appropriate anonymous probe (with
  configured non-`Authorization` static headers) when no live challenge exists,
  then falls back to well-known discovery. A completed login replaces the
  credential and clears pending scopes
  the new grant covers and any prior generation's denied scope sets.
- A 401 on a presented token checks for a newer unexpired `ok` record first and
  gets one bounded refresh under the per-record lock; an expired newer record is
  refreshed rather than reused directly, and a reused record rejected with 401
  still attempts one refresh rather than marking `reauth_required` without a
  refresh attempt. The record is written `refresh_pending` before the token
  request and returns to `ok` on success, retaining the previous refresh token
  when the response omits one. An ambiguous or rejected refresh, an interrupted
  `refresh_pending` rotation seen by the next lock holder, or a missing required
  refresh client secret becomes `reauth_required`. A probe timeout while a
  rotation is already dispatched returns `unreachable` without canceling the
  rotation or marking `reauth_required`. A lock-free status reader reports
  `refreshing` while a holder owns the lock.
- A 403 insufficient-scope challenge on a presented token records pending
  required scopes under the per-record lock without invalidating the granted
  token or dropping same-sign-in cross-process token rotations; a cold anonymous
  403 records only the challenge required scopes and never modifies an
  unpresented stored token. The refused call fails with a typed error carrying
  sanitized required scope names and is never retried automatically. When the
  refused scopes were already in that sign-in generation's requested scopes, the
  record keeps a denied scope set tied to the generation and surfaces it
  distinctly from grantable pending scopes; a new sign-in replaces both.
- A live refusal returns the typed auth error for that call and preserves
  existing tool registrations (including discovered tools whose connection hit a
  background refusal before registration). Call outcomes, scope updates,
  `reauth_required` marks, and cached-credential `DELETE` and non-`DELETE`
  requests are fenced to the active sign-in identity and generation so late
  responses or background SSE `GET` reconnects after logout or an account/issuer
  switch cannot transmit an old token, resurrect deleted challenges, or
  contaminate the replacement credential. `needs_auth` remains cached for the
  same credential fingerprint and clears after a successful call or a changed
  endpoint credential fingerprint that replaces the transport; replacing or
  failing to replace closes the old session, cancels its lifetime context,
  detaches its observer, and honors reconnect backoff after a failed replacement
  attempt. A standalone `GET` auth refusal during replacement fails replacement
  rather than swapping in a dead session. A 403 insufficient-scope refusal fails
  only that call; when the transport latched (legacy SSE or a terminally failed
  SDK session), the next call replaces the session even with the same token.
  Standalone streamable SSE `GET` response
  headers share the server setup deadline without capping healthy stream
  lifetimes and stop after one attempt on non-transient typed auth refusals.
  Round-boundary redial bypasses backoff when the endpoint's credential store
  changes, so a sign-in restores the server without restarting the session.

## Recovery and preservation ownership

Follow the retained work and its exact owner, not a status label alone. These
links identify source-owned recovery rules and focused preservation tests; they
do not imply every combination is covered or that every test is an end-to-end
check.

Whichever store first needs a directory in the state tree creates it with
[`fsatomic.MkdirAll`](../../execsupport/fsatomic/fsatomic.go), which puts the
names of the new directories on the disk with it. The transcript and the
journals do the same with the name of a new file. So a power cut cannot take
the first session of a new project, or a message accepted in it, along with a
directory that was new. A directory that is there costs no sync, so saves do
not pay for this.

| Family and authority | Recovery owner and preserved work | Preservation tests |
| --- | --- | --- |
| Execution spans — [`Session` execution bookkeeping and transcript](../../agent/session_execution.go) | Restore finishes an execution whose final answer is recorded and closes abandoned ones, each once, but leaves reclaimable pending work for its owner; a reclaimed execution records its reopen, which interrupts every call it left unanswered, and then the results its last round misses. Results the disk refused are recorded in their turn before any later entry. A completion the transcript refused stays owed by the [stopped session](../../agent/session_fail_closed.go), which records it before it admits input again; a client message's turn that the stop cut short stays owed instead and is reclaimed the same way as after a crash. | [Crash closure, answered turns, pending work and same-ID reopen](../../agent/session_execution_resume_test.go), [cut-off calls after a rerun and after a crash at any point in it](../../agent/session_restore_reopen_test.go), [owed completion](../../agent/session_fail_closed_test.go), [turns the disk cut short](../../agent/session_cut_turn_test.go), [refused results](../../agent/session_refused_results_test.go) |
| Session metadata — [metadata file](../../agent/schema/snapshot.go) | Every save reaches the disk before it replaces the file, and its directory entry with it, so a power cut leaves the last save or the one before it, whole. A save over a file that cannot be read is refused and leaves it as it is, and a running session warns and works on. A damaged file is not rebuilt from other records: they do not hold every choice it did, the sandbox among them. A session that no daemon holds open stays closed until its metadata file is restored. A settled delegate whose own file is missing or damaged can still be read, when its transcript is whole and the [delegate journal](../../agent/delegate_saved_meta.go) of its root names it: the hub then serves its history from memory, together with the rest of a truncated item, the images and the HTML displays recorded in that history, writes nothing, and does not run, resume or change the delegate. Lists and search leave it out, and the metadata file answers again as soon as it is back. | [Power loss and damaged files](../../agent/schema/snapshot_power_loss_test.go), [reading a delegate without its file](../../cmd/evener-hub/app_threadread_metaless_test.go), [what its history names](../../cmd/evener-hub/derived_entry_followup_test.go) |
| Task list — [saved list](../../agent/task/task_store.go) of the session that owns it | A save is on disk, with its directory entry, before the change counts as made. A list that cannot be decoded all the same is unknown, not empty: the task tool and the Tasks panel report the damage, and nothing changes the file until a person repairs or removes it. The session goes on without the list, but its daemon does not retire, and a delegate with a committed plan does not restore without its own. | [Power loss](../../agent/task/task_store_power_loss_test.go), [unreadable list](../../agent/task/task_store_publication_regression_test.go) |
| Questions — [captured answer evidence](../../agent/session_client_mutation_ask.go) | Session admission compares the ask boot/revision pair. Fenced consumption and restore resolve only captured calls and the captured legacy count, preserving later asks. Unfenced input, legacy records, accepted interrupt and close retain whole-set behavior. See [session questions](session-questions.md). | [Refusal, consumption and replay preservation](../../agent/session_ask_fence_consumption_test.go) |
| Mutation delivery — [session journal](../../agent/session_client_mutation.go) and [client dispatcher](../../appwire-client/typescript/state/mutation/dispatcher.ts) | The daemon owns admission receipts and puts each on disk, with its directory entry, before it answers; where the disk refuses to confirm the entry the receipt stands, and the next save confirms it; a command that ends without its effect holds no queued message: taking a message back stands, any other command lets go of its messages, and they run without waiting for its retry; web/native storage retains local intent and attempt identity. Reconciliation and transactional Stop epochs decide redispatch, not transport reconnection alone. | [Power loss](../../agent/session_client_mutation_persist_test.go), [response-loss recovery](../../server/appwire_mutation_recovery_test.go), [shared storage conformance](../../appwire-client/typescript/testing/mutationOutboxStorageConformance.ts) |
| Job and delegate attention — [job notification owner](../../agent/jobs.go), [delegate delivery](../../agent/delegate_delivery.go) and receiver transcript | Durable delivery acknowledgment is not attention consumption. Restore re-arms owned job notifications; persisted owner reads can consume them without consuming separate watch frames. Delegate attention survives compaction until presented and consumed. Attention a fork or aside copied with its source's history stays the source's to answer: restore never starts a turn for it in the copy, whose model reads it with the next turn the copy runs. Once the daemon is shutting down, news starts no run of a delegate; the close that follows settles it as it does for any session that ends. Attention for a delegate that cannot be restored [goes to the root conversation](../../agent/delegate_attention_escalation.go) under the same identity: at once when the settings no longer hold the delegate's account or switch its model off, since only a person can change that, and after repeated tries for any other failure. A delegate set aside because its files cannot be read keeps what it is owed until they can. The [delegate journal](../../agent/internal/delegatestore) owns the child-delegate pending-attention queue and its `NeedsAttention` projection in one `Apply`, while the receiver transcript remains the rendered message history; the journal also records which stopped-generation holds a newer wake released, so a restore neither presents a quieted row nor rebuilds a hold a release already ended. Idle-runtime restore preserves an unreleased hold, and daemon bootstrap can re-arm a pending row without a journaled release. A checkpoint beside a delegate transcript (`<transcript>.attention`) holds the lines that decide its attention, so a restore need not read the whole transcript; the transcript stays the authority, and a checkpoint that is missing, damaged or out of date is ignored. | [Job consumption](../../agent/job_notify_consume_test.go), [attention across compaction](../../agent/attention_survives_compaction_test.go), [news for an idle delegate](../../agent/delegate_owed_news_test.go), [attention in a copy](../../agent/fork_attention_test.go), [checkpoint fallback](../../agent/attention_checkpoint_test.go), [news during a shutdown](../../agent/delegate_attention_drive_test.go), [removed account](../../agent/delegate_removed_account_test.go) |
| Job and delegate journals — [`jobstore.Store`](../../agent/internal/jobstore/store.go) and [`delegatestore.Store`](../../agent/internal/delegatestore/store.go) | An append the disk refuses is taken back out of the file. When the disk refuses that too, the store remembers where the durable records end, and the next append or retirement check takes the append back before it goes on, so work resumes as soon as the disk does, without a restart. Until then each of these fails with the disk's error, and job reads answer from the durable records alone. The store cuts only the bytes its own append left, never another writer's records. The job journal also cuts zero bytes at its end, which a power cut can leave in place of an append; damage before a record stays as it is. | [Job journal](../../agent/internal/jobstore/store_refused_rollback_test.go), [zero bytes at the end](../../agent/internal/jobstore/zero_tail_test.go), [delegate journal](../../agent/internal/delegatestore/store_refused_rollback_test.go) |
| Watches — [durable sends and settlement retries](../../agent/watch_send_settlement.go) | The job manager retains unsettled delivery obligations independently of `armed`/`ended`. Failed clear persistence leaves the watch live and retryable; partial teardown retains unapplied frames. A send outlives the delegate run that made it: once saved it goes to its receiver, once and oldest first, whether the source rests or has begun another run. Only the current run starts new sends, and a stop over the source or the receiver holds delivery while it lasts. A send that has to wait fails no turn and holds no other send back; its source rests meanwhile and is woken when what held it is over. When a delegate returns whose files could not be read, the sends to it of delegates without a runtime are handed over from their journals. When that cannot be done at once, because the source is being released, a stop covers it or a write fails, it is done when the release or the stop ends, or with the next event that lets sends go. News for a delegate that has not run since a stop of it completed waits at its source, where each watch keeps only its latest frame, and the delegate's next run fetches it for its first request. It holds neither the retirement nor the end of the process, and that run fetches it in a later process too. A root its user stopped takes the news without a turn of its own and reads it with the next turn that somebody starts. After a restart the rule for delegates holds for the news that was saved before it, which stays at its source; news of work begun since then wakes the delegate, which reads both. A send its receiver has taken owes only its record, which waits for no receiver and holds no stop. News for a delegate that is closed for good goes to the root conversation, like the delegate's other attention, and the closure, also one by a run that used up the delegate's turns, sends on what had waited for the next run of that delegate or of one below it, and what a delegate below it still owed. What an ending session still owes a closed delegate stays saved, and the next start gives it to the root; the root's own send to it ends, and the root is told. | [Teardown persistence failures](../../agent/watch_teardown_persist_failure_test.go), [sends of an earlier run](../../agent/watch_send_older_run_test.go), [receivers that cannot take a send](../../agent/watch_send_receiver_away_test.go) |
| Unreadable delegate files — [root delegate controller](../../agent/delegate_storage.go) | Unreadable files set aside only their own delegate, and nothing rewrites them. Deliveries and watch frames for it stay pending at their source and go out when it returns, copies of its commands in the sessions above it get no end before it returns, a clean end of the root settles nothing on its behalf, and its worktree lane is kept. The agent above it is told that it is away and, once, that it is back: when it returns in the running daemon, which may start a turn of the conversation, or when that agent's session is next opened. | [Restore, end and return](../../agent/delegate_storage_test.go) |
| Residency — [`RetirementController`](../../agent/retirement.go) | Preparation may abort before commit. Committed retirement does not reopen admission on release failure and does not append terminal session evidence. | [Transcript preservation and release failure](../../agent/session_retirement_preservation_test.go) |
| Restart after a crash — [crash restarter](../../cmd/evener-hub/crash_restart.go) with its [tries](../../cmd/evener-hub/internal/hubcore/crashrestart.go) | A session whose daemon crashed with accepted input to run is started again through the ordinary resume, and never against a person's stop. A start that fails is tried on; a session whose daemons come up and die gets at most seven of them without progress. | [Restart and its limits](../../cmd/evener-hub/crash_restart_test.go), [one daemon for a restart and a message](../../cmd/evener-hub/app_crash_restart_test.go), [crash found at hub start](../../cmd/evener-hub/boot_resume_startup_unix_test.go) |
| Force Stop and resume — [hub `ResumeLocks`](../../cmd/evener-hub/internal/hubcore/resumelocks.go) and [pending-launch claim](../../cmd/evener-hub/internal/hubcore/pendinglaunch.go) | Persisted Stop intent survives hub recreation and signal failure. Replacement requires proof that the exact owner exited; automatic recovery cannot erase the explicit-resume obligation. A caller that disconnects mid-restore leaves the healthy child and its claim in place, so a reconnect resumes the same launch instead of starting over; the claim bounds that wait and reaps a child that never registers. | [Durable recovery requirement](../../cmd/evener-hub/app_recovery_persistence_test.go), [reconnect rejoins the restoring daemon](../../cmd/evener-hub/pending_launch_hub_test.go) |
| Connection callbacks — [connection store](../../appwire-client/typescript/state/connection/core.ts) | `onConnectionNotification` follows the current attachment. Unsubscribe plus generation/disposal checks retire captured callbacks, including A-to-B-to-A replacement, without blocking the new attachment. | [Captured notification fanout](../../appwire-client/typescript/state/connection/core.test.ts) |
| Subscription leases — [shared thread membership](../../appwire-client/typescript/threadSubscription.ts) | Last-holder release owns teardown. Reopened readers acquire without waiting for a departed request; late replies cannot publish stale metadata or tear down a successor's membership. | [Release, reacquisition and reconnect](../../appwire-client/typescript/threadSubscription.test.ts) |
| Older-history demand — [`HistoryPaging`](../../appwire-client/typescript/historyPaging.ts) | Active readers drive paced retries. Transient failures and inactive readers retain demand; one reader's cancellation does not cancel another's. History stores still own cursors and merging. | [Retained demand and return to reading](../../appwire-client/typescript/historyPaging.test.ts) |
| Composer work — [web source state](../../cmd/evener-hub/frontend/src/panes/session/composer/sourceState.ts) and [native draft document](../../mobile-native/src/draftDocument.ts) | Captured submissions do not clear newer edits. Automatic browser recovery restores only eligible work owned by that pane's seat; the transcript pending rows' explicit actions can reach other-owned rows. Native drafts checkpoint before transport and reconcile exact recovery sources. See [message recovery](message-recovery.md). | [Web submit preservation](../../cmd/evener-hub/frontend/src/panes/session/composer/Composer.submit.test.tsx), [own-seat restore](../../cmd/evener-hub/frontend/src/panes/session/composer/Composer.recovery.test.tsx), [native draft preservation](../../mobile-native/src/draftDocument.test.ts) |
| Host configuration publication — [host record store](../../cmd/evener-hub/app_host_record_store.go) | Staged records coordinate configuration publication and runtime replacement. Recovery keeps rollback evidence until the compensating file write is durable; operation completion is not connection readiness. | [Host mutation crash boundaries](../../cmd/evener-hub/app_host_crash_matrix_test.go) |
| Voice intake — [hub voice journal](../../cmd/evener-hub/internal/hubcore/voice_journal.go) | Intent is durable before an attempt; uncertain delivery requires original-instance reconciliation. Valid late receipts survive binding retirement. Generated or queued audio is not played evidence; [voice](voice.md) names the separate native playback owner. | [Lost acknowledgment, reopen and late receipt](../../cmd/evener-hub/internal/hubcore/voice_journal_intake_test.go) |
| MCP OAuth — [credential store and authenticator](../../agent/mcpauth) | Refresh serializes per credential record with a context-aware lock; expired `ok` records refresh instead of being reused, a durable `refresh_pending` precedes dispatch, and an ambiguous, rejected, interrupted, or missing-secret rotation requires sign-in rather than reusing the old refresh token. Only 401 and step-up 403 insufficient-scope challenges enter the auth state machine; plain/non-step-up 403 responses pass through unchanged. Call outcomes and scope updates are fenced to the active credential's token, generation, and fingerprint so logout or account switches cannot be poisoned by late responses. A live refusal preserves registered tools, is not replayed, and replaces the transport on credential change. Logout removes corrupt or loose-permission records individually while continuing cleanup. Round-boundary redial bypasses backoff when the endpoint credential store changes. | [Refresh, concurrency and pending scopes](../../agent/mcpauth/refresh_test.go), [transport session isolation and 403/anonymous HTTP rules](../../agent/mcpauth/transport_session_test.go), [cold-connect refresh and session auth recovery](../../agent/internal/mcp/manager_test.go), [in-flight switches, standalone GET bounds and background refusal recovery](../../agent/internal/mcp/oauth_session_test.go), [hub overview and resolver scope](../../cmd/evener-hub/mcp_overview_test.go), [OAuth RPCs, stale-fingerprint logout and remote forwarding](../../cmd/evener-hub/app_mcp_oauth_test.go) |
| OAuth refresh — [OpenAI credential service](../../auth/openai/service.go) | Refresh serializes by stored record and rereads under the lock. Transient failure retains the record for retry but returns no usable credentials and does not fall back to environment access. Permanent refusal requires sign-in rather than silently changing credential source. | [Refresh, concurrency and refusal behavior](../../auth/openai/service_test.go) |

## Known implicit relationships

These are the places where one entity carries more than one vocabulary. They
are current behavior, not proposals.

- **Delegate rows carry two outcome vocabularies.** `JobActivityJob.outcome` is
  the activity rollup (`success`, `failure`, `neutral`), while
  `JobActivityDelegate.outcome` is the delegate outcome (`completed`, `failed`,
  `exhausted`, `cancelled`, `stopped`). A client must use the matching
  predicate: `isFailedJobOutcome` or `isFailedDelegateOutcome`.
- **Delegate activation jobs report a delegate phase as a job status.** The job
  status filter accepts `idle`, `settling`, `stopping`, and `closed` alongside
  the declared job statuses.
- **Pagination and watch rows duplicate terminality and liveness as booleans.**
  `SessionActivityPage.complete`, `JobActivityCounts.complete`, and
  `WatchRecord.active` are projections of machine facts. They must agree with
  the state they accompany.
- **Task terminality is not completion.** `done` and `cancelled` are settled;
  `completed_at` is cleared when a task reopens.
- **Wire status is not navigation status.** `closed`/`ended` and
  `systemError`/`errored` are the same facts under two names, joined by
  `normalizeWireState` and `hubcore.NormalizeState`.

## Changing a machine

1. Find the existing owner, authority and recovery trigger. Decide whether this
   is an owner transition, a projection, or a local protocol; do not add a
   registry entry solely because code is stateful.
2. For shared lifecycle vocabulary, change `appwire/lifecycle.go` and add a new
   machine to `LifecycleMachines` when needed. Consume its constants and
   predicates rather than parallel lists. Review owner guards separately;
   declarations alone do not enforce runtime edges.
3. For declaration changes, run `make generate`. The TypeScript unions and
   `LIFECYCLE_MACHINES` change with the Go declaration, and `make lint-generated`
   fails if they are stale.
4. Read the class in clients through `lifecycleStateClass` /
   `lifecycleStateIsFailed`, and terminality through `lifecycleStateIsTerminal`
   ([`lifecycle.ts`](../../appwire-client/typescript/lifecycle.ts)), not a local
   status list. Keep independent obligations, such as an unread seed, separate.
5. The fixture `testdata/lifecycle/state_classes.json` lists every declared
   state; add the new state's row. The Go test fails when a declared state is
   missing, and both languages read the same facts.
6. Exercise the affected owner's failure, recovery and preservation paths,
   including stale completions and retained work where applicable. Update this
   page when authority, recovery ownership or a user-visible boundary moves.

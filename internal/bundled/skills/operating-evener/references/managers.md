# Manager reference

The exact requests a Manager session can make: discovering and watching other sessions, answering their questions, starting workers and controlling them. [Automation](https://evener.org/docs/automation.html#manager-sessions) is the short guide for people.

## Who is a Manager

A session is a Manager only if it started as one. In the new-session form, **Manager** defaults to **Off**. To start a Manager, choose:

- **All projects** (Global Manager): `evener serve --manager` or `manager: true` in AppWire `thread/start`. You can supervise sessions your hub can reach, including both kinds of Manager.
- **This project only** (Project Manager): `evener serve --project-manager` or `manager: true` with `projectManager: true`. You can supervise ordinary sessions in your current Evener project, including on connected hosts with the same recorded repository. Without one, the host and canonical project directory must match. You cannot supervise another Manager.

Resume, restart and Clear preserve the role and scope. Forks, delegates and new sessions do not inherit them. A one-shot run cannot be a Manager. The session's tool policy still applies. If the hub connection drops, Manager calls report unavailable and ordinary work continues.

The hub checks direct refs, job and transcript owners, and affected descendants. A pasted link cannot extend your reach. Where peer messaging is enabled, you can still send a peer a message outside your scope. Leave out `input_mode`: a peer message cannot answer on that session's behalf.

Managers also have the `schedule` tool: see `use_skill(skill_name="operating-evener", doc="references/schedules.md")`.

## Watch the top-level roster

`job_watch` with `{"operation":"create","hub":{"scope":"top_level"}}` registers one watch over eligible top-level sessions, excluding your own. The first notification is the full scoped roster. Later ones report `new`, `needs_you`, `error` and `disappeared`, with source-qualified refs. The watch takes a `note`, delivered with every notification.

When project grouping changes, replace your roster with the new snapshot, even if empty. Losing project membership does not mean a session ended. A watch on that session pauses and resumes from current state when the hub can confirm membership again.

Read `level` and the reason flags before acting. On the initial
snapshot both `working` and `waiting` travel under `kind:"idle"`.
A waiting session has a job, child, or watch that can wake it. A
change between idle and waiting alone raises no event. Refresh
discovery or the roster for the current level.

- `askPending` calls for answers to the pending questions.
- `awaitingAnswer` means the agent requested a free-form reply.
- `approvalPending` calls for a separate authorization decision.
- `needsResponse` alone is a legacy resting state. It calls for no action.

A change in the reason flags can raise another `needs_you` notice.
A per-target watch can report the same change.

A disappearance is reported one attention tick late. A Clear keeping the same workspace is not reported as an end; a changed session instance is reported as `new`. After an interrupted stream or a `roster_resync` notice, register again with the same `hub` and `note` for a fresh snapshot.

A large roster can drop whole entries from a notification. `roster_dropped`, the dropped refs and `roster_recovery` say which; read them with `job_status` and `read_transcript`.

## Answer a free-form request

Read `job_status` with `hub:{ref}`. Look under `read.thread.evener`.
If `askPending` is also set, follow the question steps below before
you reply. A single message can resolve both waits.

If `awaitingAnswerTurnId` is present, use it to find the request with
`read_transcript`.

```json
{"hub":{"ref":"local:WORKSPACE_ID","turnWindow":{"turn":"PAUSED_TURN_ID"}}}
```

Without the ID, page back through history. More than one request
can appear in the same turn. Look for the item whose `observation`
has `endReason:"await_answer"`, `endTurn:true` and `terminalAccepted:true`.
If the evidence is incomplete, verify the request before answering.
Check later messages too. A job can wake the session and the agent
can finish or ask for something else.

If the worker rests in `awaiting` with `awaitingAnswer` still set
and you have authority to answer, use `delegate_send`. Copy
the canonical ref into `to` and `instanceId` into `expected_instance_id`.
Choose a new mutation ID for a new answer.

```json
{"to":"local:WORKSPACE_ID","expected_instance_id":"INSTANCE_ID","client_mutation_id":"NEW_ID","input_mode":"start","content":"The test build opened the dashboard after sign-in."}
```

The instance check guards against a replacement session. It leaves
the content of the request unchecked. A free-form wait alone needs
no ask revision. If the worker has resumed work, read its status
again before acting.

To ask for a free-form answer yourself, use your result tool with
`next="send_and_await_answer"` when offered. Put the request in
`content` and omit `output`. Use `ask_user` for a choice of options.

## Answer a question

A question notice carries `pendingQuestion`, the session instance, `askBootGeneration`, `askRevision`, `compositeList`, `compositeTotal` and `calllessCount`. A question is identified by `(turnId, callId)`, not call ID alone. You can get a new `needs_you` notice while `askPending` is unchanged, after another question or a restart. Discovery shows `attentionLevel` and `attentionAsOf`, which can be older than the row's status.

Answer straight from the excerpt only when it says `complete:true`, `truncated:false` and `count:1`. Otherwise read every pending question first. `read_transcript` with `hub` reads newest history and pages backward; match both turn and call. Excerpt flags missing after a restore are unknown.

Notices carry at most ten composites. When `truncatedList` has `listReason:"pageable"`, list them all with `job_status`, using the observed revision and boot values:

```json
{"hub":{"ref":"local:WORKSPACE_ID","expected_ask_revision":7,"expected_ask_boot_generation":"OBSERVED_BOOT","offset":0,"limit":100}}
```

`read.pendingAskPage` returns `composites`, `total`, `nextOffset` and `calllessCount`. Send the same pair and follow `nextOffset` until it is absent, then fetch each named question. `total` counts composites, not questions. `calllessCount` questions have to be found by content in history. These page keys can't be combined with `jobId`. With `listReason:"unavailable"`, or when an older daemon answers `ask-fence-unsupported-on-daemon`, find the questions in history and use the plain input path, knowing it has no conditional protection.

Send the answer with `delegate_send`, with `expected_instance_id`, a mutation ID and input mode, and ideally `expected_ask_revision` and `expected_ask_boot_generation` together (revision 0 is a real value). `ask-fence-mismatch` means the questions changed and nothing was consumed: read them again and use a new mutation ID. Approvals are not questions: resolve one with `session_control` and its `escalationId`.

## Discover and read sessions

- `job_list` with `{"hub":{"mode":"discovery"}}` lists sessions and every configured host, including empty or offline ones. Each source says `answered`, `attempted-failed`, `skipped-unattached` or `not-selected`. Naming several sources fails the whole read if one fails. Use returned refs; don't build them.
- `job_status` with `{"hub":{"ref":"local:WORKSPACE_ID"}}` reads a session's status, pending questions, approvals and supported actions.

Local rows report `probeState` `fresh` (may include `activeTurnId`, `activeTurnStartedAt`, `quietForMs`) or `retained` (durable facts only). A crashed local session shows `status.type: systemError` and `crashed: true` and can't be read or routed to. Remote rows omit the turn, quiet and probe fields.

Discovery and status don't mark anything seen or acknowledged.

| To read | Call |
| --- | --- |
| Counts or context | `job_list` with `hub:{mode:"activity",ref,resource:"summary"}` |
| Delegates, jobs, watches | The same with `resource:"delegates"`, `"jobs"` or `"watches"`, plus `cursor` and `limit` |
| Full task list | `job_list` with `hub:{mode:"tasks",ref,offset,limit,snapshot}` |
| Latest history | `read_transcript` with `hub:{ref,itemLimit}`; older with `hub:{ref,cursor,itemLimit}` |
| A truncated item | `read_transcript` with only `hub:{ref,fetchCursor}`, until complete |
| Job metadata | `job_status` with `hub:{ref,jobId}` |
| Job output | `read_transcript` with `hub:{ref,jobId,maxBytes,beforeBytes}` |
| A host's models | `model_list` with `hub:{host:"SOURCE_ID",refresh:true}` |

Tasks: omit `offset` and `snapshot` on the first page (limit 50 by default, at most 200), then follow `nextOffset` with the returned snapshot and the same limit. `snapshot_changed` means restart at zero. `data:null` means unavailable; `data:[]` means empty.

History views: add at most one `turnWindow` (`latest`, an exact `turn`, `since` with a forward limit, or `before` with a backward limit). `itemTypes` picks item types; `messages` means user, agent and human-steering messages. `previewBytes`, `messageBytes`, `itemLimit` and `windowBudgetBytes` bound the size, and the response says what was left out.

Use each returned `followUps` entry unchanged; it keeps your selection. A stale cursor means read the window again. In-flight items have no fetch cursor.

Name jobs by owner ref and job ID together. Local transcript arguments (JSONL, expansion, range, artifact) are rejected on hub reads.

### Is the history current?

Results include `servedFrom`, `asOf` and `latestExecutionTurnId`. A saved-history fallback (`live-read-empty` or `live-read-failed`) does not prove there is no newer work. Before treating an answer as current, compare the status read's `instanceId` and `activeTurnId` with the history's live instance and latest execution. A missing value, or `servingFactsUnavailableReason`, means unknown.

## Start an independent worker

Only a native Global Manager with `delegate` can use this mode. Project Managers can use ordinary delegation and `start_session` for the same project when enabled.

Call `delegate` with `prompt` and `hub:{cwd,model,watch:{events,completion}}`, plus optional `host` and `reasoning_effort`. It creates an ordinary top-level session, attaches the watch, reads its state and then sends the prompt. Use `events:["question","communicate"]` and `completion:true` to hear about questions and results with no browser open.

- `host` names a host your hub can reach; omit it for the local one. That hub checks the directory and model. The worker's ref is `HOST:WORKSPACE_ID`.
- Only `prompt`, `hub`, `reasoning_effort` and `intent` apply. Delegate arguments such as `name`, `agent_type`, `task_list`, `isolation` and `sandbox` are refused. Rename the worker with `session_control`.
- The result reports `created`, `watch` and `input` separately. If the watch failed, the worker exists, is empty and got no prompt.
- If input failed or is uncertain, the watch stays. Retry with `delegate_send` using the returned `input.clientMutationId`, the same prompt, ref and instance.
- If the launch outcome is unknown, do not create again. Inspect any returned ref first.

Workers are not your delegates. They keep running when your turn ends, and their notices are not delegate reports.

Check whether a worker needs a form answer or a free-form reply
before you send input. Use the steps above.

## Watch one session

`job_watch(operation="create", hub={ref:"HOST:WORKSPACE_ID",events:["question","communicate"],completion:true})` watches an existing local or remote session. Create it before sending input. `note` rides every delivery; `every` works only when `events` has exactly one kind. Job-output triggers, timers and tool filters are refused.

Watch `question` for forms and `communicate` for messages, including
free-form requests. An `await_answer` pause leaves the completion watch
open. Completion follows the answer chain. If catch-up reads keep failing (five in a row) or the request is invalid, the watch ends with a notice. Clear, replacing the session, or a restart of your own session ends it too; register again. Stopping your watch leaves people's subscriptions alone.

You can also watch your own session's child by its ref. Its `instanceId` is the root session's, so replacing the root invalidates it. Completion means the child's accepted final report, not a quiet yield. Watching doesn't let you approve its sandbox requests.

## Control sessions

`session_control` takes `{"action":"rename","arguments":{"ref":"local:WORKSPACE_ID","name":"Research"}}`. Actions: `approval`, `resume`, `fork`, `clear`, `model`, `vision_model`, `reasoning_effort`, `compact`, `drain_queue`, `promote_queued`, `cancel_queued`, `rename`, `goal`, `human_notes`, `remove_url`, `archive`, `delete`, `pin`, `unpin`, `seen`. Arguments are the matching AppWire method's parameters, one payload per call.

- `archive` needs `kind:"session"`; its `archived` boolean also unarchives.
- `seen` takes 1 to 500 marks, each with exactly one of `seenThrough` and `unread`.
- Pinning to a new section name creates the section.
- `delete` works only on ended or confirmed-crashed local sessions. Deleting, clearing and archiving change the user's work, so do them when asked.

### Change a worker's queue

Call `job_status` with `{"hub":{"ref":"local:WORKSPACE_ID"}}` using
the worker's actual ref. Read `read.thread.evener.instanceId` and
`read.thread.evener.queue`. If the read is stale or omits the details
you need, refresh it. Never identify a row by preview text.

Check held work first. A new queue, steer, start, drain, or promotion
that runs work can release both queued messages and pending corrections
after a Stop.

Use `delegate_send` with `to` set to the ref, `content`, a new
`client_mutation_id`, and the observed `expected_instance_id`.
For updates to work in progress, prefer `input_mode: "steer"`.
A steer can start work if the turn has ended. Use `queue` only when
the message should wait until the current turn ends.
Save `queue.receipt.queueEntryIds` for a queued message.

For `session_control`, put `ref`, `expectedInstanceId`, and a new
`clientMutationId` inside `arguments`. Choose the action by scope.

| Action | Add to `arguments` | Effect |
| --- | --- | --- |
| `promote_queued` | Zero-based `index` and `expectedEntryId` from `queue.ids[index]` | Steer with that message |
| `cancel_queued` | The same index and ID fields | Remove that message if it's still queued |
| `drain_queue` | `expectedQueueRevision` from `queue.revision` and optional `input` items | Combine the available queue and any new input as one steer |

Check `read.thread.evener.pendingMutations` before a drain. Even with
a matching revision, the drain can take accepted `turn/start` messages
waiting for a turn, in acceptance order. These can be absent from
`queue.ids`. The daemon attributes the combined message to the draining
actor. Compare `control.drain_queue.receipt.consumedClientMutationIds`
with the work you intended to send.

To select one entry use `promote_queued`. If the entry already left the
queue, `control.promote_queued.receipt` can report `applied` with
`projectionState` of `removed` and no `turnId`. That promotion sent
nothing. Check history before considering a resend.

Check the receipt and read the queue again. A message may have run
before a cancellation arrived. To replace a message, first confirm
you have its full contents and can supply any attachments. Wait for
confirmed cancellation before sending the replacement. It takes a
new place in line. If the answer is lost, retry the same request
under its original ID. If a drain reports a revision conflict, inspect
the new queue before deciding whether to steer with it.

### Stop work

`job_stop` with `{"hub":{"mode":"interrupt","arguments":{"ref":"local:WORKSPACE_ID","clientMutationId":"UNIQUE_ID","expectedInstanceId":"INSTANCE_ID"}}}`.

| Mode | Stops |
| --- | --- |
| `interrupt` | The running turn |
| `delegate` | One run of a `dlg_` delegate; its children keep running |
| `owned_delegate` | `{ref,delegateId,maxWaitMs?}`: the delegate's whole owned subtree; `already_stopped` if settled |
| `job` | `{ref,jobId,includeChildren?,maxWaitMs?}`: one `job_` shell job, plus its immediate shell children with `includeChildren` |
| `shutdown` | The session |
| `force_stop` | A verified daemon that won't stop |

`delegate`, `shutdown` and `force_stop` take the parameters of the matching AppWire methods. Stopping doesn't clear watches. After stopping a descendant, keep addressing it by its own ref.

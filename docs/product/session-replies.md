# Session replies and quiet waits

In a native Evener session, use the result tool (`communicate` by
default) to send a message or end a turn. An [ACP harness](acp-harnesses.md)
handles its own replies. Even in full mode, its Evener tool host
omits `communicate`.

Choose `next` by what should happen after the call. A final reply
that says “Waiting for tests” can settle a report.
If you need the test result before you can answer, yield quietly.

## Choose a call

| Intent | `next` | Effect |
| --- | --- | --- |
| Give an update and keep working | `send_and_continue` | Send the text without offering a final result. Stop can still reconsider a blocked reply. |
| Return the answer or an observer's readiness report | `send_and_end_turn` (default) | Send the text and offer the result for terminal capture. |
| Wait for work or acknowledge a wake that needs no reply | `log_quietly_and_end_turn` | Record a muted note and end this turn without a reply. |
| Ask a human for a free-form reply or action | `send_and_await_answer`, where advertised | Send the request and pause for the answer. Use [`ask_user`](session-questions.md) for a question form. |

For example, after starting a managed test job, continue independent
work. If all that remains is to read the result, call the result tool
with these arguments.

```json
{"content":"Waiting for the integration tests to finish.","next":"log_quietly_and_end_turn"}
```

On the wake, read the result and report what you verified. A parent
needs a delegate's findings. It needn't receive a second message just
because a notification arrived. When setting up an observer, send a
readiness report after installing the watch. The parent can then start
the watched action.

The [definition](../../agent/internal/tool/definitions.go) requires
`content`. Supply nonblank text. Omit `output` except on a final reply.
The default envelope accepts `message`, `data`, and `artifacts`. A
[bound schema or allowed decisions](../../agent/provider/profile_overrides.go)
requires matching `output` on the final reply, even if the schema admits
an empty object or a false value. You can update or wait without supplying
a result. The schema stays non-strict at the provider boundary so optional
fields stay optional. Evener validates a supplied value.

Use the tool name and arguments in the current session.
[Call preparation](../../agent/internal/toolexec/prepare.go) rejects `{}`,
[`end_turn`](../../agent/internal/toolexec/guards.go), and a top-level `message`. Argument repair can drop
`await_reply` and `end_reason`. Without `next`, an otherwise valid
call can then send a final reply.

A delegate reports to
its parent through that tool. Only a root that can take an answer and
outlives the turn offers `send_and_await_answer`. A responder can answer
`ask_user` in a one-shot run without making the fourth mode available.

## Check what can wake the session

[`canQuietlyYield`](../../agent/session_tools_communicate.go) checks
before recording the wait. A refusal lets the model start the
work, arrange a wake, or answer in a later round. A warning after the turn
ended would come too late. Conversely, a visible reply can finish with
jobs running. Check the tool result for a warning about those jobs.

- **Persistent root.** [`hasWakeableWork`](../../agent/session_state.go)
  checks managed jobs, including runs still finalizing, and working
  children. It checks each [watch holder](../../agent/session_tools_job_watch.go)
  for a watch that can still fire or a notice in flight. It also counts
  runnable user steering, queued work, wakeable client starts, pending
  deliveries and attention retries, watch settlement retries, notification
  wakes, and a pending question or awaited answer. A root notification
  turn can acknowledge its last event quietly even with nothing left.
- **One-shot root.** `hasOneShotWakeableWork` looks for work the
  [drain](../../agent/session_jobtree_drain.go) can handle, a retiring
  live job, an emission in flight, runnable user steering, or a pending
  question. One-shot runs and their delegates refuse timer creation.
  Hand the timing and purpose to a persistent session. To follow a
  background shell to completion, install a progress watch
  before yielding. An unwatched background shell can be stopped during
  the drain. After a final answer, the [drain](../../agent/session_jobtree_drain_terminal.go)
  drops queued watch notices at entry. A durable pending watch send
  can reappear, and later frames can still arrive. An unseen job
  completion can start a turn whose reply becomes the answer.
- **Delegate.** A delegate that owes a report needs work it can drain.
  Check the subtree first, then automatic attention the current turn
  hasn't presented. An unfired standing watch alone won't do. A delegate
  preserving a report during the drain can yield without replacing it.
  An eligible attention-only generation can [finish
  quietly](../../agent/delegate_tree_finish.go). A subsequent notification
  can reuse that decision. A blocked report alone never excuses an
  unanswered turn.

Read producers before their queues. For example, a job may leave the
running set as it enqueues its last notice. The [job manager](../../agent/jobs.go)
counts emissions in flight across that gap. The [watch check](../../agent/internal/supervision/jobmgr/watch_config.go)
excludes spent one-shots but deliberately counts registered watches
without filtering by receiver. This conservative test can admit a wait
even when a specific watch will wake another session. Detached processes,
steering held by Stop, and compaction reminders supply no wake.

Check any new wake source against all three paths. Keep the checks
separate from [Live grouping](attention-navigation.md#live-bands-on-the-rail)
and [goal scheduling](../../agent/session_goal.go). A goal alone cannot
justify a quiet wait. A served goal can hold for a dependent that will
wake it, such as a running delegate or a supervised shell.

## Deliver a report

The [executor](../../agent/session_tools_communicate.go) attempts
[delivery](../../agent/session_execution.go) before terminal capture.
A daemon-served session refuses to announce an unrecorded message.
A one-shot CLI session or an in-process delegate can still announce
a message after a transcript write fails. A delegate update recorded
locally can also fail to reach the parent. Check its
[delivery status](../internals/job-control.md).

A terminal message and its output win or lose together. A competing
message may already be visible when its call returns `accepted: false`.
Structured numbers retain their precision through `json.Number`.

The [round boundary](../../agent/session_tool_round.go) decides what
settles. A question posted this round takes priority. A visible message
can accompany it. A new question or an accepted request for a free-form
answer leads to `awaiting` and bypasses the reply Stop hook.

A quiet wait alone skips that hook and preserves an outstanding answer
pause. If the same round accepts a visible final reply, that reply wins
in either call order. It can clear the pause and trigger Stop.

Stop can replace a reply with its reason or block it and continue
the turn. Blocking tool-free prose leaves no captured draft.
Blocking an explicit final call keeps the first draft for review.

- If the next round ends with a quiet wait alone, Evener discards
  the blocked draft.
- If the wait fails or the agent sends only a progress update, Stop
  can reconsider the draft and settle the turn.
- If a competing final call reaches capture in that round, it loses
  to the draft. Stop can approve the original even if a quiet call
  also succeeded in the same round.

A [delegate](../../agent/subagents.go) can end a turn and keep the same
run. A quiet wait with work outstanding defers the missing-report
reminder. Before the delegate reports, both nested updates and reports
can start a continuation in the drain. After it reports, the
[attention check](../../agent/session_state.go) selects updates. The
drain restores the settled report if housekeeping yields no new one.
Supervision can prompt for a missing report after the drain.

Separate a shell's exit from delivery of its notice. A continuation
can consume the notice before finalization. If attention remains due
at settlement, the current generation announces its result before an
[attention successor](../../agent/subagent_owned_job_drain_quiet_test.go)
can run. A quiet acknowledgement creates no second report.

## Recognize tool-free endings

The [round handler](../../agent/turn_round.go) considers nonblank
prose with a clean `FinishReasonStop`, no tool calls, and no accepted
result. Truncation cannot qualify. Explicit result calls remain the
reliable way to end a turn, particularly on autonomous wakes.

- On `EntryUserInput` with the unbound default output envelope, a root
  can return the prose as its reply. A delegate also needs a successful
  check showing no work to drain. The reply passes through the Stop
  hook. If it passes, Evener marks the assistant record and emits a communicate
  event with causal provenance without adding a second message.
- A steering carrier that leaves a root's awaited reply unanswered can
  end quietly on that same untyped path. A delegate can also end quietly
  with drainable work or on a permitted delegate-attention wake. A
  one-shot root can do so on a notification after an accepted terminal
  reply.
- Ordinary prose on a continuation or notification doesn't supply a
  missing final result. A schema-bound session needs an explicit final
  call. The no-tool retry path bounds repeated attempts.

## Verify delivery and replay

Read typed evidence from the tool result. Display text can be truncated.
A successful quiet call records `communicate_quiet` and
`communicate_quiet_note`. [Normalization](../../agent/schema/turn.go)
folds whitespace without truncating the quiet note.

Check how the round ended as well. A [post-tool hook](../../agent/turn_tools.go)
can stop the round after Evener saves the result. If no question or
visible reply wins, the hook stop takes precedence over the quiet
wait. The steering record uses the first nonempty line of the
reason, [shortened](../../agent/internal/runetrim/runetrim.go) after 160 runes,
or a default message if the hook gave no reason.

The terminal inbox can carry daemon
steering. Client steering stays queued. Quiet calls leave the latest
report intact and produce no `TurnCommunicate` or `EventCommunicate`.

[AppWire](../../internal/apptranscript/apptranscript.go) shows a muted
`quiet_yield` notice. A tool-free quiet turn carries `QuietYield`.
Prose beside an explicit quiet call carries `QuietCompanion` before
execution. The first successful quiet call can include it once as
`communicate_quiet_commentary`. The [Markdown renderer](../../agent/internal/transcriptview/render.go)
skips the paired quiet call.

If a wait fails at runtime, the model receives the error. Chat shows
no failed command. A rejection before execution (`PrevalOnly`) can
appear as a failed command. Companion prose stays out of chat even
when `PreToolUse` denies or rewrites a call. A rewrite to a visible
message sends its own text.

The [watch filter](../../agent/internal/supervision/jobmgr/watch_send.go) skips successful quiet
tool results for both `assistant.tool` and `*`. The `assistant.tool`
counter stays put. An error can still match a tool watch.

Check both live and replayed [Manager observations](../internals/job-control.md#manager-observation-evidence).
An accepted answer can complete the watched turn even if a server job
still runs. A quiet wait cannot. Keep the recorded turn links when
following answers. Do not infer a link from a later notification.
[Doctor](../../agent/doctor/sessions.go) can recognize accepted prose.
A trailing quiet wait must leave the final reply available for diagnosis.

Use [scripted tests](../../agent/session_communicate_quiet_yield_test.go)
to check refusal before delivery, pending steering, an observer waking
without a second report, concurrent terminal calls, and the same transcript
after reload. Compare events, typed state, and provider requests. Keep
prompt examples and tool definitions in step with those behaviors.

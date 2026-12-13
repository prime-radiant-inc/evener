# Goals: remind at a stop, show only changes

**Proposed design for review.** A goal should keep the agent working without filling either its working context or the reader's conversation with copies of the same instruction. The worker still gets the **full** goal prompt when it needs one. The reader sees the objective in one predictable place and a history of decisions.

## The experience

Suppose a goal takes 65 tool rounds, then the agent offers a final answer with the goal still active. There are no other inputs, holds, evaluations that block, or context losses in this example.

| Moment | New goal messages in worker history | New goal rows in the conversation |
| --- | ---: | --- |
| Set the goal while idle | 1 full prompt | Goal set, with a one-line preview |
| Cross rounds 30 and 60 while using tools | 0 | None |
| Offer to stop at 65; the goal still needs work | 1 full prompt | None. The actual reply stays. |
| Mark the goal complete | 0 | Goal completed |

```text
  Goal set    Make the iPhone client usable offline…            ▸
  18 actions                                                   ▸
  Agent       The offline queue survives a restart. Testing sync next.
  ─────────────── New since last visit ─────────────────────────
  7 actions                                                    ▸
  Goal edited Include conflicts during sync…                    ▸
  Agent       I need a second account to verify conflict handling.
  Goal blocked  Missing a second test account                   ▸

  Goal  ·  Blocked    Include conflicts during sync…             ▾
  [ Message…                                                  ]
```

- Reuse the web [current-work strip](../../../cmd/evener-hub/frontend/src/panes/session/composer/CurrentWork.tsx). On iPhone give the transcript the same compact current-goal control above the composer, opening the existing [goal sheet](../../../ios/Packages/EvenerUI/Sources/EvenerUI/Transcript/SessionCommandSheet.swift). Show one line, status in words, and a disclosure. At narrow widths truncate only the preview. Keep the full objective selectable, including line breaks, in details. Render user text as data.
- Open details for status, iterations, the available block reason, and Edit and Clear where `goal/set` is supported and permitted. Reuse the existing command, editor, pending state and read-only rules. Keep the rail and session info read-only. Never replace a message draft, steal focus on a background update, or close an unsaved editor when a second client changes the goal. Show the new value alongside the draft and require a fresh decision before overwriting it.
- While active or blocked, keep the strip available even when the reader scrolls back. Completed goals collapse to their history entry; keep the last state in details while the server supplies it. Clear removes the strip. The [restore path](../../../agent/session_init.go) reloads only active goals. History still explains earlier outcomes. A pending ask or waiting on a job does not mean blocked.
- Change rows are compact system events, expandable in place with keyboard and VoiceOver support. An edit expands to **Before** and **After**; set shows the entire new objective. Terminal rows show status, reason if supplied, and iterations in details. Clearing records the action without quoting the goal again. Do not invent a reason when none was supplied. Announce a live change once, never the counters, replay, or a silent handoff. Keep existing filters for system events.
- No continuation bubble, collapsed placeholder, empty turn header, extra divider, action count, navigation target or unread alert. Preserve actual work, replies, questions, human steering, job events, compaction events and actionable interventions. The design adds no notification channel, transcript preference, or separate goal activity feed.

## What changes at the source

On the design base, [the worker loop](../../../agent/session_lifecycle.go#L2301-L2323) returns successfully both when it yields for a notification and when the **goal's** 30-round limit wins. [The drain](../../../agent/session_lifecycle.go#L995-L1088) folds progress, defers a continuation and rechecks the goal. [Admission](../../../agent/session_lifecycle.go#L1507-L1520) invokes [acceptContinuationInput](../../../agent/session_lifecycle.go#L2738-L2773), which always records a user-role steering message with the rendered prompt and a separate `GoalContinuationInfo.Text` display marker. [The history projector](../../../internal/apptranscript/apptranscript.go#L921-L933) makes the marker a row. [Pre-compaction](../../../agent/session_compaction.go#L1555) independently adds another full prompt.

The problem is **a new copy** on admission. A single execution can already make many model requests without adding another goal. A provider that takes full history can receive an existing copy again on each request. This design neither promises to remove that traffic nor rewrites previous turns, provider caches, or API logs. The separate [goal progress assessor](../../../agent/session_goal_progress.go) still gets the objective. No shortening, summary substitute, model comparison, or change to [the prompt](../../../agent/internal/goal/prompt.go), including its escaping and evidence requirements.

### Decide whether to drive, then whether to remind

A **stop** means the model reached an accepted end of its work and, absent the active goal and any higher-priority input, would give control back. A pause in scheduling is not a stop. Use the result of the worker loop after delivery and hook decisions, never text, `progressed`, tool counts, elapsed time, or the mere presence of `EntryContinuation`.

```mermaid
flowchart TD
    Exit[Worker boundary] --> Gate[Existing drain, holds and goal accounting]
    Gate -->|Other input first| Other[Run that input and reassess]
    Other --> Exit
    Gate -->|Stop or wait is binding| Rest[No autonomous request]
    Gate -->|Goal may drive| Eval[Run any due progress assessment]
    Eval -->|Wait or terminal| Rest
    Eval -->|Superseded| Gate
    Eval -->|Admitted| Need{New goal, missing context or actual stop?}
    Need -->|Yes| Full[Append one full current goal]
    Need -->|No| Resume[Resume from existing work]
    Full --> Work[Normal model and tool loop]
    Resume --> Work
    Work --> Exit
```

| Cause, in priority order | Action |
| --- | --- |
| Cleared, terminal, cancellation, hard budget, failure, stop imposed by a hook, parked steering, pending ask or answer, or existing dependent hold | Respect the existing stop, park or recovery path. No goal-driven request or reminder behind it. A user explicitly setting a goal still has today's [answer vs ask semantics](../../../agent/session_goal.go#L52-L104). |
| Runnable human input or a notification that owns the next execution | Deliver it first with its own input. No goal appended just for dispatch. If that execution itself reaches an accepted stop, apply the stop rule then. |
| New active goal or retarget | One full prompt at the first permitted goal admission, never injected into the middle of a tool exchange. Idle set can kick immediately; in-turn set waits for the existing gate. Only the latest still-active objective wins. |
| A fold removed the current prompt, or restored working history lacks it | Restore one full prompt as described below. Loading a session alone never starts work. |
| Accepted final answer, terminal communication ending the input, or allowed quiet end with no hold, goal still active | When the goal alone would keep the session running, append one full prompt on the next admitted goal execution. A goal made terminal by `update_goal` is in the first row. |
| More work: ordinary tool result, provider continuation, Stop veto with feedback, goal round cap, observer callback or notification handoff before the next round | Continue from that work. No additional objective, marker, empty user message or shortened nudge. A progress intervention can add its own specific evidence and next step. |

**Example:** a 30th tool result followed by a filtered notification remains an in-progress handoff. If instead a delivered notification causes the worker to answer and finish, that answer is a new stop. A pending question parks either case. Completing a tool call does not prove progress, and making progress does not prove the model wants to continue.

### Runtime contract

1. Carry an explicit outcome from the worker to the drain: **would stop**, **more work**, or **no worker decision** (e.g., filtered wake, stood down before a call). Preserve errors and holds separately. Label the actual exit branches, including both tool and no-tool paths. A provider pause stays in the loop. A lower configured tool limit remains real exhaustion. When `goalControlsRoundCap` owns the cut, keep the 30-round accounting boundary but skip the misleading `NoticeTurnLimit` and `TurnLimitData` for that internal cut only. Preserve real limits and their diagnostics.
2. Carry the reason alongside the existing deferred goal drive. A real intervening model decision supersedes it; an empty, filtered or preempted wake cannot manufacture a stop or erase the pending reason. A pending stop is consumed once, on admission, not when scheduling. An existing hold takes priority. On an actual later wake use the new work's decision; idle recovery of an active goal with no work left is a would-stop case. Preserve this distinction through [idle settlement](../../../agent/session_goal.go#L724), inline and one-shot drains, [server kicks](../../../server/server.go#L908) and [delegate wakes](../../../agent/subagents.go). Queued prompt text is never authority to inject a stale goal.
3. Keep [the existing gate](../../../agent/session_goal.go#L522-L614) and `EntryContinuation` for both kinds of goal execution. Fold exactly the continuations counted today, once, before notification interleaving. Preserve iteration, no-progress, loop, classifier, stall, hard-budget and dependency policies. Run any due evaluation on its existing cancellation context **before** choosing worker input. Stand-down does not consume a reminder or count a turn. Recheck runnable work, holds, current goal and generation after evaluation. Discard superseded verdicts. Never hold the serializer during model calls.
4. At admission bind the decision, rendered input and progress attribution to **one** active goal snapshot. Use the existing objective and creation-time identity for goal comparisons; invalidate pending decisions on each accepted replacement, even if the text is unchanged. Serialize the final claim against `SetGoal`, `ClearGoal` and terminal writes. A clear that wins before admission drops the drive; a replacement needs a fresh admission. An in-flight request can finish against its captured goal; its results cannot terminate or charge the replacement. Revalidate before a delayed dispatch after quota waits. Keep the existing goal prompt ordering relative to environment, notes and steering.
5. For a reminder, use the unchanged `goal.Render` and existing durable typed steering. For **more work**, omit that one record from **both** resident history and disk. Continue the normal execution with its stable ID, provenance reset, orphan repair, current notes, pending steering, attention, cancellation and budget checks. Use [execution admission](../../../agent/session_execution.go#L75) and the stamped entries it produces, not a fake user input, to name the turn. Keep `EventGoalContinuation` for real injections. For a silent execution use the normal turn-start signal and preserve the [envelope invalidations](../../../server/thread_envelope.go#L289-L325) for goal, queue, ask and frontier. A no-op execution creates no visible turn. Do not let a presentation notice answer a question on [restore](../../../agent/session_tools_ask.go#L856).
6. The next request after a silent cut must be legal for the same reason the next ordinary round would be: intact tool call/result pairs or the actual pending continuation, hook feedback or steering. Preserve provider continuation state and enforce provider limits. Do not turn a provider pause into a synthetic user turn. If the continuation is invalid or incomplete, use normal repair, retry or failure handling, never another objective as filler. Retries and fallback replay the admitted input; they cannot append a new one.

### Context loss, not every compaction

- A full goal in working history is a typed continuation or `goal-objective` recovery turn with the current rendered payload. Check the typed entry and exact message data, never prose in a summary, tool result, prior user input, or the display marker. A new set or edit requires delivery even if an older objective happens to match. Track that pending delivery for the active incarnation, distinct from whether history contains matching bytes. Consume it only with a committed full insertion for that incarnation.
- Remove unconditional goal insertion from `runPreCompactHook`. Keep all other hook, note and steering work. Decide on the actual retained candidate after the cut, including retained and rewritten tails. If the active, already delivered goal survives, add nothing. If lost, stage exactly one `SteeringKindGoalObjective` with the full render, after other precompact steering. Include its cost and ordering when validating fit and [safe boundaries](../../../agent/internal/contextmgr/summarize_fold.go#L326). Do not use compaction to deliver a new goal ahead of a hold.
- Recovery belongs to the [winning fold transaction](../../../agent/session_compaction.go#L1120-L1237), including durable replay, in-memory history and events. Recheck goal ownership at publication; discard stale goal work and recompute if it changed. A losing, failed or rolled-back fold cannot leak steering. A failed fit follows existing compaction failure handling. If admission and recovery coincide before the same worker request, deliver one copy. A newly inserted prompt lost in the fold must still be present once in the effective request. Keep the original record in the raw transcript.
- Retain the pending-delivery fact across save and restore with the active [goal snapshot](../../../agent/schema/snapshot.go#L394). On resume reconcile against actual restored history before the next eligible worker request. Do not infer delivery from iteration count, a cache, or a terminal outcome. Restore missing context once without arming an extra turn. Forked history is evidence of context only; the child's own goal state decides whether to drive.

## One record per meaningful change

[Goal state](../../../appwire/types_thread.go#L417) answers **what is current**. [Goal notices](../../../internal/apptranscript/notice.go#L166) answer **what happened here**. `goal/set` still accepts an objective or clears with an empty objective. `GOAL_UPDATED` and `evener/goal/updated` still publish complete state or null, including counters. Apply the existing generation rules for live updates and cold snapshots. Never diff these to manufacture history. Add the optional terminal reason to this state from the same snapshot on both live and cold paths. Use the accepted server state, not an optimistic echo. A failed command keeps the draft and shows the existing error; after an uncertain response refresh state and history before offering a retry.

| Committed state transition | Durable transcript action |
| --- | --- |
| None or terminal → active, including reuse after clear or completion | `set` with the new objective |
| Active A → active B | `edit` with the previous and accepted objectives |
| Active A → active A after server normalization | No text change row. Preserve today's explicit store reset and start semantics. Saving an unchanged editor remains disabled. |
| Active → blocked or complete | One existing `goal_ended` with terminal status, available reason and iterations |
| Present → absent | `clear` once |
| Already absent, failed write, restore, counter change, scheduling, reminder or compaction | No change row |

- Extend [typed notices](../../../agent/schema/turn.go#L329) with one `goal_changed` payload, tagged `set`, `edit` or `clear`, and validate the allowed fields. Use `TurnNotice` and [session placement](../../../agent/transcript/placement.go#L42), outside worker messages, summaries, progress evidence and user counts. Record accepted mutations at the [session writer](../../../agent/session_goal.go#L42), independent of the initiating client. Capture before and after under the goal serializer. Append in commit order outside `s.mu`, before releasing the serializer or kicking. No store lock across publication. Keep existing transcript-write failure handling; a missing notice must not cause a second mutation or false success on retry.
- Preserve the terminal snapshot **at the transition**, including [goal tool](../../../agent/session_tools_goal.go), classifier, fold and error paths. Claim and record its end notice once under that same ordering, so replacing or clearing before the later drain report cannot erase or misattribute it. Separate that durable write from the runtime end event and preserve single delivery; do not write it again from `reportGoalEnded`. Mark only newly generated redundant [stall and error block steering](../../../agent/session_goal.go#L493) with a distinct machine kind. Retain it for the model. Preserve the first stall intervention, actual failure and human messages. No matching bracketed prefixes.
- Project the new notice as a system item with `eventKind: goal_changed`, a readable text fallback and typed change fields for disclosure. Use the existing `goal_ended` item for terminals, with its typed status, iterations and reason exposed to clients. Use the notice identity derived from entry ordinal, never objective text. Carry the fields through AppWire, TypeScript and generated Swift and their item/outline decoders. Keep the full old/new text in detail, out of previews beyond one line. Do not expose hidden prompt text in those fields.
- In [shared item projection](../../../internal/apptranscript/apptranscript.go#L645) return **zero items** for typed `GoalContinuation`, `SteeringKindGoalObjective` and tagged redundant block mirrors. Retain the underlying entries, ordinals and real execution boundaries. Apply the rule to indexed and direct reads, live `history/updated`, reload, search, outlines, normal copy/export and any overlay path. No client detection or live fabricated second copy. Diagnostic raw history remains available. Preserve ordinary steering even with identical text. The second steering in [the saved projection fixture](../../../internal/apptranscript/goal_continuation_test.go) is deliberately independent.
- An idle change before the first execution belongs to the stamped prelude, a mid-turn change to that execution, a later idle change to its gap. [Full grouping](../../../internal/apptranscript/logical_turn.go#L299) currently attaches transcript-only items only to an existing group. Allow a visible stamped notice to establish its owning group when absent; coalesce subsequent entries with that same stamp. Match the [index](../../../internal/transcriptindex/build.go) and bounded reads. Never reopen a completed turn or synthesize a user turn. A hidden-only span advances raw coverage, with zero visible items. Keep unrelated statuses and anchors on their real owners.

## Recovery and release

Use the existing [history and Find contracts](../../product/history-content.md). Rebuild derived indexes under a changed [projection identity](../../../internal/transcriptindex/index.go#L31). Item ordinals of surviving entries stay canonical; item counts and page boundaries can change. Never reuse a cursor, omission certificate or filtered snapshot across projections. Rotate the browser transcript cache namespace and any persistent native history cache for this change **before** local paint. Discard stale completions as well as rows. Reload the current window through normal resync, then earlier pages on demand. Preserve drafts, scroll anchors on surviving items, read position, and independent sessions. Use the next visible neighbor for a hidden anchor. If offline without compatible history, show the normal unavailable state until reconnect. A hidden entry is neither a Find hit nor an unsearched gap. A real goal change remains searchable when system events are included; reveal the matching detail.

No source transcript migration, retrospective invented set/edit events or text heuristic for untyped old blockers. Existing typed reminders disappear on reprojection. Historical untyped messages remain readable. Do not interpret an old session's missing delivery metadata as a reason to restart it. Release the contract and both clients together. Check older-reader behavior on the new persisted notice and wire fields before enabling new writers; require a coordinated minimum reader if necessary. No parallel compatibility layer. Roll back only to a reader proven to preserve newly written sessions.

### Alternatives and boundaries

| Approach | Decision |
| --- | --- |
| Hide rows in web CSS or per-client preferences | Leaves worker copies and inconsistent replay, search and native history. |
| Collapse reminders to a count or a short prompt | Retains a transcript interruption or changes the instructions. Neither is needed. |
| Remove the 30-round cap or skip the goal gate | Changes progress accounting, interruption and stall protection. Keep the boundary, decouple its input. |
| Delete old reminders from stored history | Breaks evidence and replay. Omit future non-stop insertions and change the read projection. |
| One shared admission rule plus one shared projection | Chosen. Model history and human history have different inclusion rules. |

## Proof required before shipping

Start with failing behavior tests on the current base. Use real session code with a scripted provider; count new typed records and inspect actual worker requests separately from evaluation calls. Compare prompt bytes to `goal.Render` for the supplied data, not hand-written copy or strings scraped from UI. Test each change independently before the combined journey.

1. **Prove the extra injection first.** Extend [round-cap coverage](../../../agent/session_budget_test.go#L405) through the real drain, across two cuts and a real stop. Assert the table above, stable turn ownership and legal message order, progress folds, assessment counts, real user and configured budgets, and no spurious limit events. Cover unbounded, equal, larger and smaller configured limits. Preserve [real reminder persistence](../../../agent/session_goal_transcript_test.go) and escaped objective contents. Check server pause, hook veto, tool recovery, retry, fallback and quota switch without double admission.
2. **Interrupt work.** Interleave delivered and filtered notifications with cap and stop, queued user input, observer callbacks, quiet waits, dependency wake, pending asks, parked steering and binding hook stops. Include one-shot and delegated sessions. Race clear, same-text reset and retarget during scheduling, assessment, quota wait and tool completion. Verify no stale objective, double fold, lost ask, spinning, or stranded active goal. Cover classifier wait, intervention, block and fail-open paths.
3. **Retain or lose context.** Real folds with prompt retained vs dropped, repeated and conflicting folds, failed tail writes, restore without a copy, edit or clear during fold and admission adjacent to compaction. Check the next effective request, staged writes, raw transcript and subsequent reload. No extra request on load. Include a user message identical to the rendered objective.
4. **Prove one history.** Set while idle before any input, edit twice, clear twice, reuse, terminal then immediate replace. Compare ordered IDs and payloads from live, full, bounded, filtered, indexed, paged and reconnected reads. Cover append failure, terminal tool and error paths, identical ordinary steering, an all-hidden page, compaction replay and historical data. Update the saved projection fixture to keep its ordinary steering and reply in the distinct goal turn, omitting only the machine item.
5. **Prove the reader experience.** Replay the multi-round example on web and iOS, with old caches, offline reconnect, two clients editing and a scrolled-back reader. Verify zero extra rows, unread markers, action counts, focus shifts, copy or Find hits from routine activity. Verify searchable changes, edit disclosure, visible reasons, accessibility actions, draft preservation and a working clear. Check real producer-to-client updates, not snapshots of labels.

Land runtime admission and context recovery first, then the shared history change with clients. Each must be independently testable. Update the [lifecycle](../../product/lifecycles.md), history and [subsystem](../../product/subsystems.md) guides with implementation. This proposal changes no production behavior by itself.

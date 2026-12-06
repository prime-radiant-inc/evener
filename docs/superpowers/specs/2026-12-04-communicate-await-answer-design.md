# `communicate` `send_and_await_answer`: Flagging `awaiting` / `Needs you` on Human-Blocked Stops

Date: 2026-12-04
Issue: #8280 (split from #7922, re-scoped by Jesse's 2026-12-04 comment)

## Intent and Why

Evener's `communicate` tool recently converged on a single, uniform 3-field schema (`message`, `next`, `output`) with a 3-value `next` enum (`send_and_end_turn`, `send_and_continue`, `log_quietly_and_end_turn`) and a 4-phase boundary machine (`#7501`, `#7514`, `#7517`, `#7551`, `#7577`, `#7620`, `#7907`). Earlier, `#5892` (`#2629`) demoted bare `status="awaiting"` without `askPending` or `approvalPending` to `Idle` so finished turns from the old `end_reason="needs_response"` path stopped spamming `Needs you`.

As a result, `ask_user` became the sole conversational way to enter `SessionAwaiting` / `Needs you`. That leaves a real product gap whenever a session stops because the human partner must act or answer in free form:

- Out-of-band human handoffs (signing into OAuth in a browser, testing a build on an iPhone, approving a deploy or PR, pasting a secret) have no 2-to-5 multiple-choice options and need the normal composer textbox open.
- Open-ended prose questions or closing follow-up offers in `communicate` currently settle `SessionIdle`, leaving the session invisible in `Needs you`, badges, `Next needs you`, phone alerts, and Manager roster watches.

This design gives `communicate` an explicit 4th `next` enum value, `send_and_await_answer`, on interactive root sessions so the session enters `SessionAwaiting` and surfaces in `Needs you` while keeping the normal composer open and allowing all external wakes (jobs, subagents, watches, user messages) to continue waking the session normally.

## Goals

- Add `send_and_await_answer` as the 4th `communicate.next` value on interactive root sessions (`hasHumanPartnerToAsk()`), leaving delegates and non-interactive/one-shot sessions on the existing 3-value enum.
- Put the session into `SessionAwaiting` with a dedicated additive wire flag (`AwaitingAnswer` / `awaitingAnswer` / `awaiting_answer`) distinct from `AskPending` and from legacy bare `awaiting`, so:
  - Hub `NeedsYou` tier, `AttentionSummary`, project rollups, Web Rail, `NextNeedsYou`, Browser Notifications, Phone Board, Phone Alerts, and Manager roster watches all surface the session in `Needs you` (Band 1, alongside `question` and `approval`, below `failed`).
  - The normal composer stays open and editable (`AskDock` remains exclusive to `ask_user`).
  - Older pre-`#7501` daemons and older remote hubs sending bare `status="awaiting"` with neither `askPending` nor `awaitingAnswer` continue normalizing to `Idle` (`#2629`).
- Allow every external wake source (background shell jobs, child delegate reports/updates, armed watches, and user input/steers) to keep waking an `awaitingAnswer` session, while pausing an active `/goal` continuation loop so the goal engine does not immediately overwrite the pause.
- Derive and restore `awaitingAnswer` strictly from producer-stamped transcript evidence (`CommunicateToolState` / `CommunicateInfo`), preserving it across quiet notification wakes, automatic/manual compaction, and daemon restarts without a second store.
- Prevent `send_and_await_answer` from falsely completing Manager `job_watch(..., completion: true)` watches, while linking the subsequent reply via `AnswerToTurnIDs` so completion watches follow the work through the pause and finish on `send_and_end_turn`.
- Update evergreen product docs (`docs/product/{lifecycles,attention-navigation,session-activity,subsystems}.md`) and shared attention parity fixtures (`testdata/attention/`) in the same change.

## Non-Goals and Anti-Goals

- **No heuristic prose parsing.** Bare-text fallback (`deliverBareReply`) and `send_and_end_turn` always settle `SessionIdle`; Evener never inspects message text for question marks or offer phrasing to guess `Needs you`.
- **No overloading `askPending` or `AskDock`.** `askPending` stays exclusively for `ask_user` calls, `AskDock`, `PendingAskState`/`AskFence`, and Voice canonical question selection.
- **No new `ThreadStatus` string and no `ThreadStatus.ActiveFlags`.** `SessionState` stays at `{idle, active, awaiting, closed}` and `ThreadStatus` stays unchanged; `ActiveFlags` remains unused by Evener daemons.
- **No re-enabling bare `awaiting` as `Needs you`.** Reversing `#2629` would break compatibility with older daemons and older remote hubs.
- **No `send_and_await_answer` on delegates or non-interactive/one-shot runs.** Subagents report to their parent agent and never drive human `Needs you` (`docs/product/attention-navigation.md`); one-shot processes exit with no interactive human.
- **No prompt-prose substring unit tests.** Follow `docs/developing-evener/testing.md#prompt-prose-is-not-a-test-oracle`.

## Constraints

- **KV-cache invariance:** `hasHumanPartnerToAsk()` is immutable across a session's lifetime (`NonInteractive`, `TurnEndsProcess`, and `isSubagentSession()` never change mid-session), so tailoring `communicate.next` at tool-definition build time keeps `req.Tools` byte-identical across turns.
- **Version-skew compatibility (`docs/product/README.md#compatibility`):**
  - New hub + old daemon: `awaitingAnswer` is absent (`false`); legacy `status="awaiting"` stays `Idle`.
  - New hub + older remote hub: `awaitingAnswer` is absent (`false`); degrades safely.
  - New hub + older phone client: `status="awaiting"` is already in `liveAttention.ts`'s `EXPLAINED` set, so older native builds never misclassify it as an approval.
  - Record cutover date `2026-12-04` beside any legacy-shape read comment added or updated for compatibility.
- **Lock ordering (`agent/session_envelope_sampling.go`):** Any new `EnvelopeSampling` method may acquire only `Session.mu` (then `executionFrontierMu`), never any other lock in `agent`.
- **Alphabetical JSON field order (`agent/schema/turn.go`):** Keep any new fields on `schema.Turn` or nested structs ordered consistently with existing serialization contracts.
- **Tool schema `strict: false`:** `DefCommunicateNamed` retains `Strict: &strictFalse` and `additionalProperties: false`.

## Approaches Considered

1. **4th `next` enum value on `communicate` (`send_and_await_answer`) (Chosen by Jesse):**
   Extends `#7577`'s mutually-exclusive `next` enum on interactive roots (`send_and_continue`, `send_and_end_turn`, `send_and_await_answer`, `log_quietly_and_end_turn`). Eliminates illegal flag combinations by construction, keeps `send_and_end_turn` as the default so routine finished turns stay `Idle`, costs ~15 Turn-1 tokens, and preserves the single messaging tool.
2. **Optional boolean flag on `communicate` (e.g. `needs_human: true`):**
   Rejected because pairing it with `send_and_continue` or `log_quietly_and_end_turn` creates illegal combinations requiring extra schema caveats and runtime rejections, re-introduces the two-axis `end_turn` + `end_reason` mental model deleted in `#7501`/`#7577`, and suffers from models under-triggering optional `false`-default booleans.
3. **Separate interactive-root tool (e.g. `request_human_action`):**
   Rejected because it splits user-facing messaging across three tools (`communicate`, `ask_user`, and the new tool), adds a full preloaded Turn-1 schema on every turn, and duplicates streaming preview, transcript projection, atomic terminal capture, and Stop-hook plumbing.
4. **Optionless free-text mode on `ask_user`:**
   Rejected because it forces `AskDock`, `Composer`, `PendingAskState`, Manager `AskFence`, and Voice to fork around optionless asks while leaving `communicate` unable to signal `Needs you`.

## Decisions from Jesse

1. **Mechanism:** Add a 4th `next` enum value to `communicate` on interactive roots, backed by an additive wire flag separate from `askPending` and bare `awaiting`.
2. **Enum token:** `send_and_await_answer`.
3. **Wake semantics:** All external wake sources (background shell jobs, subagent reports/updates, armed watches, user input/steers) continue to wake an `awaitingAnswer` session normally. The flag marks that the session needs the person; it does not block wakes. Active `/goal` continuations pause while flagged so the goal loop does not immediately spin past the pause.

## Detailed Design

### 1. Tool Schema, Gating, Repair, Streaming, and Doctor

#### Constants and `CommunicateArgsOutcome` (`agent/schema/turn.go`)

Add `CommunicateNextSendAndAwaitAnswer = "send_and_await_answer"`:

- Keep `CommunicateNextValues` as the 3-value base slice (`send_and_end_turn`, `send_and_continue`, `log_quietly_and_end_turn`) for delegates and non-interactive sessions, and export `CommunicateNextValuesWithAwaitAnswer` (all 4 values, placing `send_and_await_answer` alongside `send_and_end_turn`) for interactive roots.
- Extend `CommunicateArgsOutcome(raw)` (or add a companion `awaitAnswer bool` return or helper) so `CommunicateNextSendAndAwaitAnswer` classifies as `endTurn=true, quiet=false, awaitAnswer=true, ok=true`.
- Extend `CommunicateToolState` with `AwaitAnswer *bool` (`json:"communicate_await_answer,omitempty"`) and `IsAwaitAnswer() bool` (`s.AwaitAnswer != nil && *s.AwaitAnswer`).
- Extend `CommunicateInfo` (and `events.CommunicateData`) with `AwaitAnswer bool` (`json:"await_answer,omitempty"`).

#### Tool Definition and Role Tailoring (`agent/internal/tool/definitions.go`, `agent/session_tool_definitions.go`)

- `DefCommunicateNamed(name)` keeps the 3-value base schema (used by non-interactive sessions, subagents, and default profile templates).
- Add `WithCommunicateAwaitAnswer(def llm.ToolDefinition) llm.ToolDefinition` (mirroring `WithCommunicateDelegateUpdates` and `WithCommunicateDelegatePointer`), applied in `rebuildToolDefsCache` (`agent/session_tool_definitions.go:559`) when `s.hasHumanPartnerToAsk()` is true:
  - Replaces `properties.next.enum` with `CommunicateNextValuesWithAwaitAnswer`.
  - Updates `properties.next.description` to include `send_and_await_answer`:
    `` `send_and_continue`: update and keep working; `send_and_end_turn`: ENDS TURN with your final reply; `send_and_await_answer`: ENDS TURN and flags Needs you while waiting on your partner's answer or action; `log_quietly_and_end_turn`: quiet wait note and end turn. ``
  - Updates the top-level `communicate` description concisely to name `next="send_and_await_answer"` when stopping because your partner must answer or act, keeping `next="send_and_end_turn"` as the default for completed replies.
- Keep `output` description stating `output` is required only on `send_and_end_turn` when a result schema or allowed decisions are bound.
- **Exec-time guard (`agent/session_tools_communicate.go`):**
  - Accept `CommunicateNextSendAndAwaitAnswer` only when `s.hasHumanPartnerToAsk()` is true (wired via `deps.canAwaitAnswer func() bool`, mirroring `deps.canQuietlyYield`). If called on a delegate or non-interactive session, return a recoverable tool error explaining that `send_and_await_answer` is unavailable in sessions without an interactive partner (choose `send_and_end_turn`, `send_and_continue`, or `log_quietly_and_end_turn`).
  - Require non-empty `message` (same as `send_and_end_turn`).
  - Do **not** require `output` under a bound `result_schema` or `AllowedDecisions`: stopping mid-task for human input is not a final structured result. If `output` is explicitly supplied, JSON Schema still validates its shape and any meaningful value is rejected or ignored cleanly (proposal: forbid `output` on `send_and_await_answer` when `structuredRequired` is true, or treat like `send_and_continue`: omit `output` on `send_and_await_answer` with the same clear error as `log_quietly_and_end_turn` if meaningful `output` is passed, so a caller never mistakes an awaiting handoff for a completed structured verdict). **Designer call:** reject meaningful `output` on `send_and_await_answer` just like `log_quietly_and_end_turn`, keeping `output` strictly for `send_and_end_turn`.
  - Deliver via `deps.deliverCommunicate(events.CommunicateData{CallID, EndTurn: true, AwaitAnswer: true, Message: message})`.
  - Drain daemon steering into `inbox` (same as `send_and_end_turn`).
  - Suppress `runningJobsEndTurnWarning` on `send_and_await_answer`? **Designer call:** keep `runningJobsEndTurnWarning` when running jobs exist, or tailor it gently so the model knows running jobs remain notification-armed and will still wake the session while it awaits the human. Keeping the existing warning wording (which already says `"each job remains notification-armed and will report separately on completion"`) is accurate for interactive roots!
  - Return JSON `{"accepted": accepted, "next": "send_and_await_answer", "await_answer": true, "inbox": inbox}` and typed `CommunicateToolState{Accepted: &accepted, EndTurn: &endTurn, AwaitAnswer: &awaitAnswer}`.

#### Streaming Preview, Tool Repair, Contract Drift, and Doctor

- **Streaming preview (`agent/session_stream.go:620`):** `isQuietCommunicatePreviewArgs` checks `== CommunicateNextLogQuietlyAndEndTurn`, so `send_and_await_answer` streams `message` previews live with zero changes.
- **Tool repair (`agent/session_tool_repair.go`):** `quietMode` stays strictly `log_quietly_and_end_turn`; update the legacy `end_turn` error/repair hint string (`:621`) to include `send_and_await_answer` when available (or list valid `next` values from the registered tool's schema).
- **Contract line (`agent/session.go:3468`, `agent/session_init.go:2124`):** `communicateContractLine()` includes `send_and_await_answer` only when `s.hasHumanPartnerToAsk()` is true; `restoredPromptHasLegacyCommunicateGuidance` needs no change because `send_and_await_answer` is additive to the `next` contract (old prompts still work cleanly).
- **Doctor (`agent/doctor/sessions.go:445`):** Add `case schema.CommunicateNextSendAndAwaitAnswer:` mapping to `endTurn = true` so `doctor sessions` classifies awaiting-answer calls accurately.

---

### 2. Session State Machine, Wake Semantics, Compaction, and Restore

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> Active: Turn starts
    Active --> Idle: send_and_end_turn / bare reply / interrupt
    Active --> Awaiting: send_and_await_answer (awaitingAnswer=true) or ask_user (askPending>0)
    Awaiting --> Active: Human reply or steer (clears awaitingAnswer)
    Awaiting --> Active: Job / delegate / watch wake (preserves awaitingAnswer during turn)
    Active --> Idle: Woken turn ends with send_and_end_turn (clears awaitingAnswer)
    Active --> Awaiting: Woken turn ends with log_quietly_and_end_turn (keeps awaitingAnswer=true)
    Active --> Awaiting: Woken turn ends with send_and_await_answer (keeps awaitingAnswer=true)
    Active --> Idle: User interrupt (clears awaitingAnswer)
```

#### In-Memory Session State (`agent/session.go`, `agent/session_state.go`)

Add two fields guarded by `s.mu` beside `s.askPending`:

- `awaitingAnswer bool`
- `awaitingAnswerTurnID string` (the execution `turnID` of the winning `send_and_await_answer` call, used for `AnswerToTurnIDs` continuation links and compaction tail retention)

And add `awaitAnswer bool` on `communicateResult` (per-turn transient capture, reset at the start of `processOneInput`).

#### Atomic Capture & Stop-Hook Interaction (`agent/session.go`, `agent/session_tool_round.go`)

1. **`acceptCommunicateTerminal(ctx, message, reply, output, structured, awaitAnswer)`:**
   - First-winner semantics (`#570`) hold across `send_and_end_turn` and `send_and_await_answer` within one round.
   - **Critical Stop-hook supersession edge case:** If an earlier round in the same turn called `send_and_end_turn` and a `Stop` hook returned `Blocked` (`s.comm.phase == commBoundaryStopBlocked`), a later round calling `send_and_await_answer` supersedes the blocked draft (mirroring `discardBlockedForQuietLocked` for quiet yields), sets `s.comm.phase = commBoundarySettled`, `s.comm.awaitAnswer = true`, clears `stopPendingCallID`, and returns `accepted = true`. Without this, a completion-checking `Stop` hook could trap a model that tries to escalate a blocker to the human.
   - Because `send_and_await_answer` bypasses `Stop` hooks, `acceptCommunicateTerminal` for `awaitAnswer == true` never enters `commBoundaryStopPending` (`BoundaryPending` stays `false` in `CommunicateToolState`).
2. **`deliverIfCommunicated(ctx, askedThisRound)` (`agent/session_tool_round.go:684`):**
   - Read `awaitAnswer := s.comm.hasAccepted() && !quiet && s.comm.awaitAnswer` under `s.mu`.
   - `boundaryState := SessionIdle`
   - `if askedThisRound || awaitAnswer { boundaryState = SessionAwaiting }`
   - Bypass `Stop` hooks whenever `askedThisRound || awaitAnswer` (same rationale as `ask_user`: blocking a human-wait turn forces the model to invent an answer or loop into the round cap).
   - In `finishReplyBoundary`:
     - When `delivered && awaitAnswer`: set `s.awaitingAnswer = true` and `s.awaitingAnswerTurnID = s.execution.turnID` under `s.mu` **before** calling `s.finishProcessingAtBoundary(ctx, SessionAwaiting)` (so `EventTurnEnded` and `EventSessionEnd` see the updated flag when the bridge refreshes `facetAsk`).
     - When `delivered && !awaitAnswer` (a visible non-awaiting reply, including `send_and_end_turn` and accepted bare-text reply via `deliverBareReply`): clear `s.awaitingAnswer = false` and `s.awaitingAnswerTurnID = ""` under `s.mu` **before** `s.finishProcessingAtBoundary` (so a woken notification turn that finishes the task automatically clears `Needs you`).
     - When `!delivered && quiet` (`log_quietly_and_end_turn` or bare-text quiet-park): leave `s.awaitingAnswer` and `s.awaitingAnswerTurnID` untouched! If `s.awaitingAnswer` is still true (or `len(s.askPending) > 0`), `boundaryState` settles to `SessionAwaiting` (and `armAwaitingAtSettle` guarantees it at the drain tail).
   - **Same-round composition with `ask_user`:** If a round calls both `communicate(next="send_and_await_answer")` and `ask_user(...)`, both `askPending` and `awaitingAnswer` may be set; `askPending` takes precedence across attention classification (`question` > `awaitingAnswer`, mounting `AskDock`), and a resolving reply clears both (for a fenced Manager reply targeting `ask_user`, see Clearing Rules below).

#### Clearing Rules

`s.clearAwaitingAnswer()` (`s.awaitingAnswer = false; s.awaitingAnswerTurnID = ""`) runs at every human resolution boundary:

1. **Durable human `TurnUserInput`** (`acceptUserInputWithSkillSelection` at `agent/session_lifecycle.go:2458, 2490, 2507`, and answering steering carrier entry clear at `:1333`): cleared unconditionally on durable human input (including fenced replies, because the human/Manager replied to the turn). Non-resolving human-note steering carriers (`!carrierAnswersAsk`) do **not** clear `s.awaitingAnswer`.
2. **Resolving mid-round user steer** (`clearAskPendingForResolvingSteer` in `agent/session_tools_ask.go:335`): when `steeringAnswersAsk` is true, clear `s.awaitingAnswer` alongside `s.askPending`. Human-note steers leave it intact.
3. **Admitted interrupt** (`agent/session_lifecycle.go:758`, `SteeringKindInterrupted`): clears `s.awaitingAnswer` alongside `s.askPending` and settles `SessionIdle`.
4. **Visible non-awaiting reply** (`send_and_end_turn` or accepted bare-text reply in `finishReplyBoundary`): clears `s.awaitingAnswer` and settles `SessionIdle`.
5. **`thread/clear` and `Close`:** replacement session starts clean; close transitions to `SessionClosed`.

#### Wake Behavior, Drain Ladder, `/goal`, and Failure Boundaries

- **External wakes STAY OPEN (`processInputKindWithProvenance` & `cmd/evener/serve.go`):**
  - `processInputKindWithProvenance` (`agent/session_lifecycle.go:564`) keeps its entry gate strictly `len(s.askPending) > 0 && kind != EntryUserInput`.
  - `holdServeStateForAwaitingWake` (`cmd/evener/serve.go:1268`) keeps gating strictly on `sess.HasPendingAsk()`.
  - `hasWakeableWork()` (`agent/session_state.go:318`) checks `s.hasPendingAskOrAnswer()` (treating an outstanding free-form answer as a future wake alongside `HasPendingAsk()`, background jobs, subagents, and armed watches), so a shared human-note wake (`EntryUserInput` steering carrier) with no background jobs can acknowledge quietly with `log_quietly_and_end_turn` and preserve `awaitingAnswer`, while the wake requirement still applies when neither `askPending` nor `awaitingAnswer` is set.
- **Drain ladder (`selectDrainNextAction`, `agent/session_lifecycle.go:366-473`):**
  - Split `drainInputs.Awaiting` (keep as `AskAwaiting`: `len(s.askPending) > 0`, which holds both notifications and goals) from `drainInputs.AwaitingAnswer` (`s.hasAwaitingAnswer()`):
    - `skipGoalGate = in.RanKind == EntryNotification || in.HaveDeferredCont || in.Awaiting || in.AwaitingAnswer || in.SteeringParked`
    - When `in.Awaiting` (pending `ask_user`): only `runQueued` may run; notifications and goals wait.
    - When `in.AwaitingAnswer` (and not `in.Awaiting`): `runQueued` AND `runNotification` stay live; `armGoalGate` and `runDeferredContInline` are skipped (`!awaiting && !awaitingAnswer`)!
- **Active `/goal` (`agent/session_goal.go`):**
  - `settleGoalOnIdle` (`agent/session_goal.go`) skips kicking an active goal while `len(s.askPending) > 0 || s.awaitingAnswer`.
  - `SetGoal` (`agent/session_goal.go:67`): if a human explicitly invokes `/goal <objective>` while `s.awaitingAnswer` is true (and `len(s.askPending) == 0`), **designer call:** `/goal` is an explicit human command, so `SetGoal` clears `s.awaitingAnswer` and starts the goal immediately (only `len(s.askPending) > 0` arms without kicking).
- **`armAwaitingAtSettle()` (`agent/session_state.go:762`):**
  - Upgrades `SessionIdle -> SessionAwaiting` when `(len(s.askPending) > 0 || s.awaitingAnswer) && s.state == SessionIdle && !s.closingOrClosedLocked()`.
- **`finishProcessingAtFailureBoundary()` (`agent/session_state.go:584`) and `restingFailureLocked()` (`agent/session_state.go:138`):**
  - If a woken turn fails terminally while `s.awaitingAnswer` is true (and `len(s.askPending) == 0`): `finishProcessingAtFailureBoundary` keeps `s.state = SessionAwaiting` (preserving `s.awaitingAnswer`), and `restingFailureLocked()` returns `true` (since `len(s.askPending) == 0` and history ends in `TurnFailure`), so `restingWireState()` publishes `systemError` (`Failed`, Band 2: broken beats blocked, with Retry available). Live and restored states agree 100%.
- **`WireState()` (`agent/session_state.go:71`):**
  - Unchanged. Because `SessionAwaiting` is not in `IsRestingThreadStatus`, a session resting in `SessionAwaiting` with `awaitingAnswer == true` reports `WireState() == "awaiting"` while background jobs or subagents run; once a wake actually starts an `EntryNotification` turn, `s.state` becomes `SessionProcessing` and `WireState()` reports `"active"` (`Working`) for the duration of that turn.

#### Compaction and Restore (`agent/session_compaction.go`, `agent/session_tools_ask.go`, `agent/session_init.go`, `agent/session_state.go`)

- **Compaction reclamation:**
  - Keep `pendingAskReplayTail` (`agent/session_compaction.go:257`) and `contextmgr.CompactionMeta.PendingAskTurnIDs` (`:1552`) scoped to structured `ask_user` (`pendingAskTurnIDs()`). Background wakes that run and yield quietly while `send_and_await_answer` is active remain reclaimable by both automatic compaction and manual `/compact` rather than pinning every post-pause turn in model context.
- **Restore (`deriveRestoredAwaitingAnswer` in `agent/session_tools_ask.go`):**
  - Derive `awaitingAnswer` and its original `awaitingAnswerTurnID` by walking the full durable `transcriptEntries` backward (skipping compaction replay copies with `OriginalOrdinal != nil` and scoping `meta.DivergenceTurn` in full-transcript coordinates; returning no pause when entries are empty), so reopening recovers the pause and links the next reply to the original paused turn even after compaction folds older quiet wakes and the paused turn out of model context:
    1. Any `turnResolvesAskBoundary(turn, turnOrigins)` (human `TurnUserInput`, resolving user steer, `SteeringKindInterrupted`, resolving `SteeringCarrier` `TurnFailure`): stops the `awaitingAnswer` scan as `false`.
    2. A recorded `TurnSteering` with `GoalContinuation != nil`: stops as `false` (superseding an older pause without clearing structured asks).
    3. `TurnAssistant` with `turn.AcceptedReply == true` (accepted bare-text final reply): stops as `false`.
    4. `TurnToolResults` containing a non-error `communicate` result (matched via `apptranscript.IsCommunicateTool` or `DecodeCommunicateToolState`) with `state.Accepted != nil && *state.Accepted && state.EndTurn != nil && *state.EndTurn && !state.IsQuiet()`:
       - If `state.IsAwaitAnswer()`: stops as `true`, returning the round's `TurnID` (from the `TurnToolResults` or its nearest preceding original `TurnAssistant`).
       - If `state.BoundaryPending` is set without `TurnCompletion.AcceptedCommunicateCallID` confirming that call ID: skipped (a Stop-blocked draft followed by a quiet yield preserves the wait).
       - Otherwise (`send_and_end_turn`): stops as `false`.
    5. Compaction markers (`TurnSummary`/`TurnCheckpoint`), quiet yields (`state.IsQuiet()`), `send_and_continue`, error-only results, non-resolving steering (daemon notifications, human notes), and bookkeeping turns: transparent; scan continues backward.
  - Final restored state: `SessionAwaiting` if `isAskRound || awaitingAnswer`, else `SessionIdle`.
  - Apply in both `RestoreSession` (`agent/session_init.go`) and `finishProcessingAtRestoredFailureBoundary` (`agent/session_state.go`).

---

### 3. Transcript Observation and Manager Completion Watches

- **`internal/apptranscript/notice.go` (`CommunicateItem`):**
  - When `entry.Communicate.AwaitAnswer` is true, stamp `Observation.EndReason = "await_answer"` (and `Observation.AwaitAnswer = true` if desired, or keep `EndReason` as the observation discriminator; note `CommunicateItem` currently defaults empty `EndReason` on `EndTurn: true` to `"done"` for Hub watchers at `:51`).
  - Keeping `EndReason = "await_answer"` on `SessionObservationMetadata` makes `agent/job_watch_hub.go:619`'s existing check:
    `m.EndTurn && (m.EndReason == "done" || m.EndReason == "")`
    evaluate to **`terminal = false` automatically**, without breaking older watchers or treating `send_and_await_answer` as completion!
- **Continuation links (`AnswerToTurnIDs`):**
  - `pendingAnswerTurnIDs()` returns the union of `pendingAskTurnIDs()` and `s.awaitingAnswerTurnID` (when non-empty).
  - All 4 `AnswerToTurnIDs` stamp sites (`session_client_mutation_ask.go:85`, `session_client_mutation_queue.go:428`, `session_lifecycle.go:2249`, `session_queue.go:1127`) use `pendingAnswerTurnIDs()` (for unfenced inputs; for fenced `ask_user` inputs, also append `s.awaitingAnswerTurnID` if set since the reply clears `awaitingAnswer` too).
  - When a human or Manager replies to a worker paused on `send_and_await_answer`, `Turn.AnswerToTurnIDs` links back to the paused execution, and an admitted notification wake while `awaitingAnswer` is set (with no `ask_user` pending) stamps the same paused origin onto its non-quiet `TurnCommunicate` or `TurnAssistant` reply, so `job_watch_hub.go`'s `hubAnswerLookup` follows the watched work through the pause and completes the watch when the worker finally delivers `send_and_end_turn`.
- **Manager roster watch & discovery (`cmd/evener-hub/attention_subscriptions.go`, `agent/job_watch_hub.go`):**
  - `attentionBroker.Publish` (`:150`) adds `previous.AwaitingAnswer != entry.AwaitingAnswer` to the `needs_you` delta trigger.
  - `job_watch_hub.go:325-344` includes `AwaitingAnswer bool` (`json:"awaitingAnswer"`) in `rosterChange` frames so a Manager immediately sees whether a `needs_you` lane is `askPending` (structured `ask_user` requiring full-ask read + fenced answer), `approvalPending`, or `awaitingAnswer` (free-form `communicate` message readable from the latest turn and answerable with ordinary `delegate_send`).

---

### 4. Wire Protocol, Daemon Envelope, and Hub Projection

Every boundary carries one additive boolean mirroring `AskPending` / `askPending` / `ask_pending`:

| Layer | Type / File | Field | Notes |
|---|---|---|---|
| Agent seam | `agent.EnvelopeSampling` (`agent/session_envelope_sampling.go`) | `AwaitingAnswer() bool` | Reads `s.awaitingAnswer` under `s.mu` only (satisfies forbidden-lock proof). |
| Daemon adapter | `liveThreadEnvelopeSource` (`cmd/evener/serve_status.go`) | `AwaitingAnswer() bool` | Forwards to `l.session().AwaitingAnswer()`. |
| Server envelope | `server.threadEnvelope` (`server/thread_envelope.go`) | `AwaitingAnswer bool` | Refreshed in `facetAsk` (`EventSessionStart`, `EventSessionEnd`, `EventTurnEnded`, `EventUserInput`, `EventSteeringInjected`, `EventToolCallEnd`, `EventGoalContinuation`). Reset to `false` in `SetThreadEnvelopeSource`. |
| Status notification stamp | `server/appwire_status_stamps.go` | `status.AwaitingAnswer = &awaiting` | Explicit `*bool` on `ThreadStatusChangedParams` alongside `AskPending *bool`: `false` clears, `nil` means older daemon. |
| Wire protocol | `appwire.EvenerThread`, `appwire.ThreadStatusChangedParams`, `appwire.AttentionEntry`, `appwire.SearchResult` | `AwaitingAnswer bool` (`*bool` on status changed) | `json:"awaitingAnswer,omitempty"`. Update `EqualAttentionEntry` (`appwire/attention.go:46`). Run `make generate` for `appwire-client/typescript/types.gen.ts` and `docs/appwire-protocol.md`. |
| Hub attention rules | `hubapi/attention.go` | Update `NeedsAction`, `blockedOnPerson`, `AttentionRank`, `RollupRank`, `NeedsResponse`, `NeedsYouBand` | `blockedOnPerson` checks `(state == "awaiting" && (askPending || awaitingAnswer)) || ApprovalWaiting(state, approvalPending)`. `NeedsResponse` checks `state == "awaiting" && !askPending && !awaitingAnswer` (comment noting legacy cutover date `2026-12-04`). `NeedsYouBand` places `awaitingAnswer` in Band 1 alongside `askPending` and `ApprovalWaiting`. |
| Hub roster & tree | `hubcore.ProbeResult`, `hubcore.LiveEntry`, `hubcore.TreeNode`, `hubcore/prober.go`, `hubcore/roster_fingerprint.go`, `hubcore/attention.go`, `hubcore/tree.go`, `hubcore/tree_live.go` | `AwaitingAnswer bool` | Add `"AwaitingAnswer"` to `roster_fingerprint.go`'s fingerprinted field list. Copy in `ProbeResultFromThread`, `LiveEntryThreadFacts`, `sessionNode`, `DeriveAttentionFromRoots`, `AttentionWatcher.Tick`, `needsYouTier`, `rollupSessions`. |
| Hub API & forwarding | `hubapi.NavigationSessionSummary` (`awaiting_answer,omitempty`), `cmd/evener-hub/navigation_projection.go`, `cmd/evener-hub/app_rpc.go`, `cmd/evener-hub/app_search.go`, `cmd/evener-hub/internal/appsource/local_daemon.go` | `AwaitingAnswer bool` | `local_daemon.go:2231` keeps `Clear` enabled when `AwaitingAnswer` is true (only `PendingAsk` and `PendingEscalation` disable `Clear`). |

---

### 5. Shared TypeScript Client, Web UI, and Mobile-Native

- **`appwire-client/typescript/sessionAttention.ts` & `testdata/attention/`:**
  - Add `"awaitingAnswer"` to `AttentionClass` and `awaitingAnswer?: boolean` to `AttentionFacts`.
  - Precedence in `attentionState(wireState, facts)`:
    1. `offline` -> `"shutDown"`
    2. `errored` -> `"failed"`, `restartRequired` -> `"restartNeeded"`, `ended`/`notLoaded` -> `"shutDown"`, blocking `warning` (`askPending || approvalPending || awaitingAnswer`) -> `"warning"`
    3. `state === "awaiting" && facts.askPending` -> `"question"`
    4. `facts.approvalPending` -> `"approval"`
    5. `state === "awaiting" && facts.awaitingAnswer` -> `"awaitingAnswer"`
    6. `state === "active"` -> `"working"`
    7. `facts.runningChildren` -> `"working"`
    8. nonblocking `warning` -> `"warning"`, else `"idle"` (including legacy `state === "awaiting"` with `!askPending && !awaitingAnswer`).
  - `attentionNeedsYou("awaitingAnswer")` returns `true`.
  - Add cross-language Go/TS parity fixture cases in `testdata/attention/` covering `awaitingAnswer` against `awaiting`, `active`, `idle`, `warning`, `errored`, `askPending`, and `approvalPending`.
- **`appwire-client/typescript/railSessionState.ts`:**
  - `needsResponseRest(wireState, askPending, awaitingAnswer = false)` returns `wireState === "awaiting" && !askPending && !awaitingAnswer` (default parameter preserves existing 2-arg callers).
  - `humanizeState(wireState, askPending, approvalPending = false, awaitingAnswer = false)`: under `case "awaiting":` returns `"question waiting"` if `askPending`, `"waiting for you"` if `awaitingAnswer`, else `"idle"`.
- **`appwire-client/typescript/model.ts`, `reducer.ts`, `sessionActivityStore.ts`, `searchGrouping.ts`:**
  - Carry `awaitingAnswer: boolean` on `ThreadModel`, hydrate from `evener.awaitingAnswer ?? false`, update on `thread/status/changed` with `n.params.awaitingAnswer ?? model.awaitingAnswer` (absent = no update), mirror into `sessionActivityStore` runtime and `searchGrouping`.
- **`appwire-client/typescript/state/navigation/liveAttention.ts`:**
  - `WORDS.awaitingAnswer = "Waiting for you"`, `BANDS.awaitingAnswer = "needsYou"`, `REASONS.awaitingAnswer = { hue: "attention", text: "waiting for your reply" }` (or show `row.last_message` when present on Board rows; **designer call:** keep `REASONS.awaitingAnswer` consistent with `REASONS.question` / `REASONS.approval`, and let Board/Rail why-line render `row.last_message` when non-empty just as `question` renders `row.question.text` when non-empty).
  - `boardState` passes `awaitingAnswer: row.awaiting_answer === true`.
  - `needsYouRank` places `item.row.awaiting_answer` in rank 1 alongside `ask_pending` and `approval_pending`.
- **Web Frontend (`cmd/evener-hub/frontend/src/`):**
  - `shell/rail/railNodes.ts` (`effectiveSessionState`): include `session.awaiting_answer === true` in `attentionOutranksWork` alongside `session.ask_pending === true` so running background jobs or subagents do not demote an awaiting-answer row out of `Needs you` on the rail.
  - Pass `awaitingAnswer` into `cadenceStateFor` and `humanizeState` at all call sites (`RailRow.tsx`, `liveBands.ts`, `railFilter.ts`, `ConversationBody.tsx`, `DetailsPanel.tsx`, `SessionChrome.tsx`, `ActivityPeek.tsx`, `PaneTab.tsx`, `CommandPalette.tsx`, `statusScope.ts`).
  - `panes/session/NextNeedsYou.tsx`: add `if (summary.awaiting_answer) return "awaitingAnswer"` -> label `"Waiting for you"`.
  - `notifications/attention.ts`: carry `awaitingAnswer: row.awaiting_answer === true`, update `needsResponse` with the 3rd arg, and include `entry.awaitingAnswer` in `isLoud` so browser notifications fire just like questions and approvals.
  - `Composer.tsx` & `ConversationBody.tsx`: **no `AskDock` gating changes**; `askPending` stays `false`, so the normal message composer stays open and editable.
- **Mobile-Native (`mobile-native/src/`):**
  - `alerts/alertCenter.ts`: add `"awaitingAnswer"` to `NeedsYouKind` (controlled by the existing `preferences.questions` toggle, whose doc comment already reads `"Questions, approvals and turns that ended waiting for your reply"`).
  - `alerts/AlertBanner.tsx`: map `awaitingAnswer: "awaitingAnswer"` in `MARK_STATE`.
  - `board/StateMark.tsx`: add `awaitingAnswer` entry to `GLYPHS` with `tint: "attention"` (SF Symbol e.g. `"bubble.left.and.exclamationmark.bubble.right.fill"` or `"ellipsis.message.fill"`).
  - `board/boardSearch.ts`: pass `awaitingAnswer: result.awaitingAnswer` in `searchResultMark`.

---

### 6. Prompting and Evergreen Documentation

- **`agent/prompts/system.md.tmpl`:**
  - Keep updates minimal and aligned with `docs/developing-evener/system-prompting.md` (positive descriptive framing, gated on `.HasAskUser` / interactive root):
    - Line 19: state concisely that Evener asks structured choices via `ask_user` and uses `communicate` (`next="send_and_await_answer"`) when stopping for a free-form answer or partner action.
    - Line 66 (Manager discovery): note that `evener.awaitingAnswer` identifies a lane stopped via `communicate(next="send_and_await_answer")` waiting on free-form input (unlike `askPending`, no `ask_user` paging or fencing is required).
- **Evergreen docs updated in the same PR:**
  - `docs/product/lifecycles.md`: `Session` and `ThreadStatus` descriptions name both `ask_user` and `communicate(next="send_and_await_answer")` as producers of `SessionAwaiting`.
  - `docs/product/attention-navigation.md`: `Membership` adds `awaitingAnswer` alongside pending `ask_user` and pending approval.
  - `docs/product/session-activity.md`: `Navigation session status` and Manager discovery describe `awaitingAnswer`.
  - `docs/product/subsystems.md`: S09/S10/S11 notes record `awaitingAnswer` ownership.

---

### 7. Verification Plan

1. **Deterministic Go tests (`agent`, `server`, `hubapi`, `hubcore`, `cmd/evener-hub`):**
   - Tool validation & gating: `send_and_await_answer` advertised and accepted on interactive roots; omitted and refused on subagents and non-interactive/one-shot sessions; requires non-empty `message`; rejects meaningful `output`; does not require bound `result_schema`.
   - Boundary & Stop hooks: settles `SessionAwaiting` + `AwaitingAnswer() == true`; bypasses `Stop` hooks; supersedes `commBoundaryStopBlocked` from an earlier round; first-winner atomic capture with competing `communicate` calls in one round.
   - External wakes & `/goal`: background job completion, delegate report, and watch fire wake an `awaitingAnswer` session (running `EntryNotification` as `active`); `log_quietly_and_end_turn` preserves `awaitingAnswer` and returns to `SessionAwaiting`; `send_and_end_turn` clears `awaitingAnswer` and returns to `SessionIdle`; active `/goal` pauses while `awaitingAnswer` is set and resumes after resolution.
   - Clearing, restore, and compaction: resolving `TurnUserInput`, resolving user steer, and interrupt clear `awaitingAnswer`; human-note steer preserves it; `deriveRestoredState` matches live state across quiet wakes, failures (`systemError`), interrupts, and automatic/manual compaction.
   - Wire & Hub: `thread/status/changed` stamps explicit `awaitingAnswer: true` and `awaitingAnswer: false`; `EvenerThread`, `ProbeResult`, `LiveEntry`, `roster_fingerprint`, `AttentionEntry`, `AttentionWatcher`, `NeedsYou` tier, project rollup, `NavigationSessionSummary`, and `SearchResult` propagate it while legacy `awaiting` with `awaitingAnswer=false, askPending=false` remains `Idle`.
   - Manager watches: `send_and_await_answer` triggers `needs_you` on roster watch (`awaitingAnswer: true, askPending: false`), does not complete `job_watch(..., completion: true)`, and reply `AnswerToTurnIDs` links completion through to the eventual `send_and_end_turn`.
   - Structural prompt tests: `go test ./agent -run 'TestShippedPromptsOnlyNameToolsTheSessionHas|TestSystemPrompt|TestOneShotOmitsCeremonyTools' -count=1` (zero prompt-prose substring assertions).
2. **Generated artifacts & TypeScript / Web / Native tests:**
   - `make generate` + `make lint-generated`
   - Cross-language parity fixture tests in `testdata/attention/` (Go `hubapi` + TS `sessionAttention.ts`)
   - `appwire-client` reducer, `sessionAttention`, `railSessionState`, `liveAttention`, `sessionActivityStore` tests
   - Web `RailRow`, `liveBands`, `NextNeedsYou`, `notifications/attention`, `Composer` (confirming `AskDock` does **not** mount and composer stays open when `awaitingAnswer: true, askPending: false`)
   - Mobile-native `alertEvents`, `AlertBanner`, `StateMark`, `boardSearch` tests
3. **Zero-container prefix replay (per `docs/developing-evener/system-prompting.md`):**
   - Verify neutral Turn-1 reasoning-token impact and improved `send_and_await_answer` vs `send_and_end_turn` routing on closing questions/offers and human handoffs.

## Calls Made by the Designer (Marked for Review)

- **Reject meaningful `output` on `send_and_await_answer`** (matching `log_quietly_and_end_turn`), keeping structured `output` exclusively for `send_and_end_turn`.
- **Keep `Clear` and manual `/compact` enabled on `awaitingAnswer`** (since restore recovers the pause and paused turn ID from the full durable transcript across compaction while allowing post-pause quiet wakes to be reclaimed, and no `AskDock` or blocked escalation goroutine is active).
- **Explicit `/goal <objective>` from the user clears `awaitingAnswer` and starts immediately**, while an already-active `/goal` pauses until either the human replies or a background wake finishes with `send_and_end_turn`.
- **Bypass `Stop` hooks on `send_and_await_answer` and let it supersede `commBoundaryStopBlocked`**, matching `ask_user`'s anti-deadlock rule.
- **Reuse `LastMessage` for row excerpts rather than adding a 4th `waiting_for` parameter to `communicate`.**

## What's Left to the Builder

- Exact helper/method names for `pendingAnswerTurnIDs` and `deriveRestoredAwaitingAnswer`.
- Exact SF Symbol choice in `mobile-native/src/board/StateMark.tsx` (attention-tinted message/reply glyph) and exact concise row caption wording in `RailRow` / `NextNeedsYou` / `liveAttention.ts` (e.g. `"Waiting for you"`).
- Organizing test cases by extending existing table-driven tests (`session_communicate_*`, `session_ask_*`, `hubcore/attention_test.go`, `sessionAttention.test.ts`, `RailRow.test.tsx`, `alertEvents.test.ts`) before adding new test functions.

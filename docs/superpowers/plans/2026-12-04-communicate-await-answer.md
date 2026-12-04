# `communicate` `send_and_await_answer` Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `send_and_await_answer` as a 4th `communicate.next` enum value on interactive root sessions so a session stopping for a free-form human answer or action enters `SessionAwaiting` / `Needs you` (keeping the normal composer open and external wakes live).

**Architecture:** `agent` stamps `communicate_await_answer` on `CommunicateToolState` and `CommunicateInfo`, tracks `awaitingAnswer` + `awaitingAnswerTurnID` on `Session` (derived from the transcript tail on restore and preserved across compaction and quiet notification wakes), pauses only active `/goal` loops while allowing job/delegate/watch wakes, and keeps Manager completion watches open until `send_and_end_turn`. An additive wire boolean (`AwaitingAnswer` / `awaitingAnswer` / `awaiting_answer`) travels through `server`, `appwire`, `hubapi`, `hubcore`, `appwire-client`, web frontend, and mobile-native alongside `AskPending` and `ApprovalPending`, leaving `AskDock` exclusive to `ask_user` and preserving `#2629` legacy bare-`awaiting` -> `Idle` normalization for older daemons.

**Tech Stack:** Go (`agent`, `server`, `appwire`, `hubapi`, `cmd/evener`, `cmd/evener-hub`), TypeScript (`appwire-client/typescript`, `cmd/evener-hub/frontend`, `mobile-native`), Vitest, Biome, `make generate`.

**Spec:** `docs/superpowers/specs/2026-12-04-communicate-await-answer-design.md`

## Global Constraints

- `send_and_await_answer` is advertised and accepted strictly on interactive root sessions (`hasHumanPartnerToAsk()`); delegates and non-interactive/one-shot sessions keep the 3-value `next` enum and refuse `send_and_await_answer` in Exec.
- `DefCommunicateNamed` retains `Strict: &strictFalse` and `additionalProperties: false`; `req.Tools` remains KV-cache invariant across turns.
- `askPending` remains exclusive to `ask_user`, `AskDock`, `PendingAskState`/`AskFence`, and Voice canonical question speech.
- `SessionState` remains `{idle, active, awaiting, closed}`; `ThreadStatus` adds no new state value and never populates `ActiveFlags`.
- Older pre-`#7501` daemons and older remote hubs sending bare `status="awaiting"` with `askPending=false` and `awaitingAnswer=false`/absent continue normalizing to `Idle` (`#2629`); record cutover date `2026-12-04` beside updated legacy-read comments.
- `EnvelopeSampling.AwaitingAnswer()` acquires only `Session.mu` (no other `agent` lock).
- Never assert on natural-language prompt or UI copy in tests (`docs/developing-evener/testing.md`); assert structured fields, roles, state transitions, and behavior.
- Never run `npx biome` from the repository root and never run `npm ci` through a symlinked `node_modules`. Run `make` targets from the worktree root and Biome from `cmd/evener-hub/frontend` or `mobile-native`.
- Preserve existing JSON key alphabetical order on `schema.Turn` (`agent/schema/turn.go`).

## Review Focus

1. **Woken turn fails terminally while `awaitingAnswer` is set:** When a background job wakes an `awaitingAnswer` session and that turn fails (`TurnFailure`), `restingWireState()` must publish `systemError` (Band 2 `Failed`, matching restore) rather than masking the error as `awaiting`, and live/restore states must agree (pinned in Task 1).
2. **`Stop` hook blocks `send_and_end_turn` in Round 1, then model escalates with `send_and_await_answer` in Round 2:** `acceptCommunicateTerminal` must let `send_and_await_answer` supersede `commBoundaryStopBlocked` and bypass `Stop` hooks instead of trapping the model in a rejected-call loop (pinned in Task 1).
3. **Stale `thread/status/changed` omission from an older daemon vs explicit clear from a new daemon:** `reducer.ts` must preserve `model.awaitingAnswer` when `n.params.awaitingAnswer === undefined` and clear it when `n.params.awaitingAnswer === false`, mirroring `askPending` (pinned in Task 3).
4. **Running background job or subagent on a resting `awaitingAnswer` session:** Web rail `effectiveSessionState` (`railNodes.ts`), phone `boardState` (`liveAttention.ts`), and hub `rollupSessions` (`tree.go`) must all keep the row in `Needs you` (not demote it to `Working` because a background OAuth watcher job is running) (pinned in Tasks 2, 3, and 4).
5. **Same-round `communicate(next="send_and_await_answer")` + `ask_user` followed by a fenced Manager answer:** `askPending` must win precedence (`"question"` + `AskDock`), and a resolving fenced `TurnUserInput` must clear `awaitingAnswer` while preserving any newly appended `ask_user` calls (pinned in Tasks 1 and 3).

---

### Task 1: `communicate` `send_and_await_answer` Schema, Validation, and `agent` State Machine

**Files:**
- Modify: `agent/schema/turn.go`
- Modify: `agent/events/payloads.go`
- Modify: `agent/internal/tool/definitions.go`
- Modify: `agent/session_tool_definitions.go`
- Modify: `agent/session_tool_registry.go`
- Modify: `agent/session_tools_communicate.go`
- Modify: `agent/session_tool_repair.go`
- Modify: `agent/session_execution.go`
- Modify: `agent/session.go`
- Modify: `agent/session_state.go`
- Modify: `agent/session_tool_round.go`
- Modify: `agent/session_lifecycle.go`
- Modify: `agent/session_goal.go`
- Modify: `agent/session_tools_ask.go`
- Modify: `agent/session_compaction.go`
- Modify: `agent/session_client_mutation_ask.go`
- Modify: `agent/session_client_mutation_queue.go`
- Modify: `agent/session_queue.go`
- Modify: `agent/session_init.go`
- Modify: `agent/session_envelope_sampling.go`
- Modify: `agent/doctor/sessions.go`
- Test: `agent/internal/tool/definitions_test.go`, `agent/schema/communicate_state_test.go`, `agent/session_communicate_await_answer_test.go`, `agent/session_envelope_sampling_test.go`

**Interfaces:**
- Produces:
  - `schema.CommunicateNextSendAndAwaitAnswer = "send_and_await_answer"`
  - `schema.CommunicateNextValuesWithAwaitAnswer []string`
  - `schema.CommunicateToolState.AwaitAnswer *bool` + `(CommunicateToolState).IsAwaitAnswer() bool`
  - `schema.CommunicateInfo.AwaitAnswer bool`
  - `events.CommunicateData.AwaitAnswer bool`
  - `tool.CommunicateNextSendAndAwaitAnswer`, `tool.WithCommunicateAwaitAnswer(def llm.ToolDefinition) llm.ToolDefinition`
  - `(*agent.Session).AwaitingAnswer() bool` (also declared on `agent.EnvelopeSampling`)
  - `(*agent.Session).pendingAnswerTurnIDs() []string` and `(*agent.Session).pendingReplayTurnIDs() []string`

- [ ] **Step 1: Write failing unit tests for schema, gating, state transitions, wakes, Stop hooks, `/goal`, compaction, restore, and `EnvelopeSampling`**
  - Extend `agent/internal/tool/definitions_test.go` and `agent/schema/communicate_state_test.go` to assert:
    - `WithCommunicateAwaitAnswer(DefCommunicateNamed("communicate"))` exposes all 4 `next` enum values without mutating the base definition, keeps `default == "send_and_end_turn"`, and omits `send_and_await_answer` on `DefCommunicateNamed` / `WithCommunicateDelegateUpdates`.
    - `CommunicateArgsOutcome` / `CommunicateToolState.IsAwaitAnswer()` classify `send_and_await_answer` as `endTurn=true, quiet=false, awaitAnswer=true`.
  - Create `agent/session_communicate_await_answer_test.go` (all tests `t.Parallel()`) covering:
    - Interactive root advertises and executes `send_and_await_answer` -> `SessionAwaiting`, `AwaitingAnswer() == true`, `HasPendingAsk() == false`, `WireState() == "awaiting"`.
    - Subagent and non-interactive (`NonInteractive` / `TurnEndsProcess`) sessions omit `send_and_await_answer` from `ToolDefinitions()` and return a tool error if called directly.
    - Empty `message` rejected; meaningful `output` rejected; bound `result_schema` / `AllowedDecisions` does not require `output` on `send_and_await_answer`.
    - Bypasses `Stop` hooks, and supersedes `commBoundaryStopBlocked` when Round 1 `send_and_end_turn` was blocked by a `Stop` hook (Review Focus #2).
    - External wakes (`EntryNotification` from job/delegate/watch) still run while `AwaitingAnswer() == true`; ending the woken turn with `log_quietly_and_end_turn` preserves `AwaitingAnswer() == true` and returns to `SessionAwaiting`; ending with `send_and_end_turn` clears `AwaitingAnswer() == false` and returns to `SessionIdle`.
    - Woken turn terminal failure (`TurnFailure`) while `AwaitingAnswer() == true` publishes `WireState() == appwire.ThreadStatusSystemError`, matching restored `WireState()` (Review Focus #1).
    - Active `/goal` pauses while `AwaitingAnswer() == true` and resumes once cleared; explicit `SetGoal` clears `AwaitingAnswer()` and kicks immediately.
    - Resolving `TurnUserInput` (unfenced and fenced), resolving user steer, and admitted interrupt clear `AwaitingAnswer()`; human-note steer preserves it; same-round `send_and_await_answer` + `ask_user` clears `AwaitingAnswer()` on a fenced reply while preserving newly appended asks (Review Focus #5).
    - `deriveRestoredState`, `RestoreSession`, and automatic + manual compaction (`Compact`) preserve `AwaitingAnswer() == true` across quiet notification wakes and clear it after `send_and_end_turn`, user input, or interrupt.
    - `AnswerToTurnIDs` links the reply after `send_and_await_answer` back to the paused turn's `TurnID`.
  - Verify `agent/session_envelope_sampling_test.go` automatically covers `AwaitingAnswer()` once added to `EnvelopeSampling`.

- [ ] **Step 2: Run the new tests and confirm they fail**
  - Run: `go test ./agent/schema ./agent/internal/tool ./agent -run 'Test.*AwaitAnswer|TestCommunicateState|TestWithCommunicate' -count=1`
  - Expected: FAIL (compile error: undefined symbols `CommunicateNextSendAndAwaitAnswer`, `WithCommunicateAwaitAnswer`, `AwaitingAnswer`).

- [ ] **Step 3: Implement schema, tool definition, validation, repair, doctor, and session state machine**
  - `agent/schema/turn.go`: add `CommunicateNextSendAndAwaitAnswer`, `CommunicateNextValuesWithAwaitAnswer`, `CommunicateToolState.AwaitAnswer *bool` + `IsAwaitAnswer()`, `CommunicateInfo.AwaitAnswer bool`, update `CommunicateArgsOutcome` (keep 3-return signature or add `CommunicateArgsAwaitAnswer(raw)` so external callers stay minimal; prefer adding `CommunicateArgsAwaitAnswer` or updating callers in `agent/`).
  - `agent/events/payloads.go` and `agent/session_execution.go`: add `AwaitAnswer bool` on `events.CommunicateData` and copy it into `schema.CommunicateInfo`.
  - `agent/internal/tool/definitions.go` and `agent/session_tool_definitions.go`: add `CommunicateNextSendAndAwaitAnswer`, `WithCommunicateAwaitAnswer(def)` (applied in `rebuildToolDefsCache` when `s.hasHumanPartnerToAsk()`).
  - `agent/session_tool_registry.go` and `agent/session_tools_communicate.go`: wire `canAwaitAnswer: s.hasHumanPartnerToAsk`; validate `send_and_await_answer` (reject if `!canAwaitAnswer`, reject empty `message`, reject meaningful `output`, skip `structuredRequired` output check); pass `awaitAnswer` into `deliverCommunicate` and `setCommunicateTerminal`; stamp `CommunicateToolState{Accepted, EndTurn, AwaitAnswer}` and response JSON `"await_answer": true`.
  - `agent/session_tool_repair.go` and `agent/doctor/sessions.go`: include `send_and_await_answer` in legacy `end_turn` error/hint and `doctor/sessions.go` verdict switch.
  - `agent/session.go`, `agent/session_state.go`, `agent/session_tool_round.go`: add `awaitingAnswer bool`, `awaitingAnswerTurnID string`, `communicateResult.awaitAnswer bool`, `AwaitingAnswer() bool`, `clearAwaitingAnswer()`, `clearAwaitingAnswerLocked()`; allow `acceptCommunicateTerminal` to supersede `commBoundaryStopBlocked` when `awaitAnswer == true` and skip `commBoundaryStopPending`; bypass `Stop` hooks in `deliverIfCommunicated` when `awaitAnswer == true`; set/clear `awaitingAnswer` in `finishReplyBoundary` before `finishProcessingAtBoundary`; include `s.awaitingAnswer` in `armAwaitingAtSettle()` and `finishProcessingAtFailureBoundary()`.
  - `agent/session_lifecycle.go`, `agent/session_goal.go`: add `drainInputs.AwaitingAnswer` so `selectDrainNextAction` pauses `/goal` (`skipGoalGate` + skip `runDeferredContInline`) while keeping `runNotification` and `runQueued` live; keep `processInputKindWithProvenance` entry gate on `len(s.askPending) > 0`; pause `settleGoalOnIdle` while `s.awaitingAnswer`; clear `s.awaitingAnswer` in `SetGoal`, `acceptUserInputWithSkillSelection`, answering steering carrier entry clear, `clearAskPendingForResolvingSteer`, and interrupt branch; include `s.awaitingAnswerTurnID` in `pendingAnswerTurnIDs()` and `pendingReplayTurnIDs()`.
  - `agent/session_tools_ask.go`, `agent/session_compaction.go`, `agent/session_client_mutation_ask.go`, `agent/session_client_mutation_queue.go`, `agent/session_queue.go`, `agent/session_init.go`, `agent/session_envelope_sampling.go`: extend `deriveRestoredState` backward walk for `awaitingAnswer` + `awaitingAnswerTurnID`, apply in `RestoreSession` and `finishProcessingAtRestoredFailureBoundary`, wire `pendingReplayTurnIDs()` into `session_compaction.go`, wire `pendingAnswerTurnIDs()` into all 4 `AnswerToTurnIDs` sites (and append `s.awaitingAnswerTurnID` on fenced replies when set), add `AwaitingAnswer() bool` to `EnvelopeSampling`, update `communicateContractLine()`.

- [ ] **Step 4: Run targeted Go tests and envelope sampling lock proof**
  - Run: `go test ./agent/schema ./agent/internal/tool ./agent/doctor ./agent -run 'Test.*AwaitAnswer|TestCommunicate|TestAskUser|TestSessionEnvelopeSampling|TestSessionReadLockIsALeaf|TestSystemPrompt|TestOneShotOmitsCeremonyTools|TestShippedPromptsOnlyNameToolsTheSessionHas' -count=1`
  - Expected: PASS (0 failures, clean output).

- [ ] **Step 5: Commit Task 1**
  - Stage exact modified/created Task 1 files, review `git diff --cached --stat`, and commit with provenance trailer.

---

### Task 2: Transcript Observation, Manager Watches, and AppWire / Daemon / Hub Projection

**Files:**
- Modify: `internal/apptranscript/notice.go`
- Modify: `agent/job_watch_hub.go`
- Modify: `appwire/types_thread.go`
- Modify: `appwire/types_models_nav.go`
- Modify: `appwire/attention.go`
- Modify: `appwire/types_session.go`
- Modify: `hubapi/attention.go`
- Modify: `hubapi/navigation.go`
- Modify: `cmd/evener/serve_status.go`
- Modify: `server/thread_envelope.go`
- Modify: `server/appwire_status_stamps.go`
- Modify: `server/appwire_thread_projection.go`
- Modify: `server/appwire_record_events.go`
- Modify: `cmd/evener-hub/internal/hubcore/roster.go`
- Modify: `cmd/evener-hub/internal/hubcore/roster_fingerprint.go`
- Modify: `cmd/evener-hub/internal/hubcore/prober.go`
- Modify: `cmd/evener-hub/internal/hubcore/attention.go`
- Modify: `cmd/evener-hub/internal/hubcore/tree.go`
- Modify: `cmd/evener-hub/internal/hubcore/tree_live.go`
- Modify: `cmd/evener-hub/internal/appsource/local_daemon.go`
- Modify: `cmd/evener-hub/navigation_projection.go`
- Modify: `cmd/evener-hub/app_rpc.go`
- Modify: `cmd/evener-hub/app_search.go`
- Modify: `cmd/evener-hub/attention_subscriptions.go`
- Generated (via `make generate`): `appwire-client/typescript/types.gen.ts`, `docs/appwire-protocol.md`
- Test: `internal/apptranscript/session_observation_test.go`, `agent/job_watch_hub_test.go`, `agent/job_watch_hub_roster_test.go`, `server/appwire_askpending_status_test.go`, `hubapi/attention_test.go`, `cmd/evener-hub/internal/hubcore/attention_test.go`, `cmd/evener-hub/internal/hubcore/tree_live_agreement_test.go`, `cmd/evener-hub/internal/hubcore/roster_test.go`, `cmd/evener-hub/app_search_test.go`, `cmd/evener-hub/attention_subscriptions_test.go`

**Interfaces:**
- Consumes: Task 1's `schema.CommunicateInfo.AwaitAnswer`, `agent.EnvelopeSampling.AwaitingAnswer() bool`, `Turn.AnswerToTurnIDs`.
- Produces:
  - `appwire.EvenerThread.AwaitingAnswer bool` (`json:"awaitingAnswer,omitempty"`)
  - `appwire.ThreadStatusChangedParams.AwaitingAnswer *bool` (`json:"awaitingAnswer,omitempty"`)
  - `appwire.AttentionEntry.AwaitingAnswer bool` (`json:"awaitingAnswer,omitempty"`)
  - `appwire.SearchResult.AwaitingAnswer bool` (`json:"awaitingAnswer,omitempty"`)
  - `hubapi.NavigationSessionSummary.AwaitingAnswer bool` (`json:"awaiting_answer,omitempty"`)
  - `hubapi.NeedsAction(state string, askPending, approvalPending, awaitingAnswer bool) bool` (and matching `awaitingAnswer` parameter on `AttentionRank`, `RollupRank`, `NeedsResponse`, `NeedsYouBand`, or exported 4-arg forms / updated single signatures across Go callers)
  - Regenerated `appwire-client/typescript/types.gen.ts` carrying `awaitingAnswer?: boolean` and `awaiting_answer?: boolean`.

- [ ] **Step 1: Write failing tests across `apptranscript`, `job_watch_hub`, `server`, `hubapi`, `hubcore`, and `cmd/evener-hub`**
  - `internal/apptranscript/session_observation_test.go`: `CommunicateItem` for `AwaitAnswer: true` stamps `Observation.EndReason == "await_answer"`.
  - `agent/job_watch_hub_test.go` & `job_watch_hub_roster_test.go`:
    - `send_and_await_answer` does not settle a `completion: true` hub watch; a subsequent reply (`AnswerToTurnIDs`) followed by `send_and_end_turn` settles it as completed.
    - Roster watch frame JSON carries `"awaitingAnswer": true` with `"askPending": false` and `"needsResponse": false`.
  - `server/appwire_askpending_status_test.go`: `thread/status/changed` stamps explicit `AwaitingAnswer: &true` while awaiting and `AwaitingAnswer: &false` after clearing; `appThread().Evener.AwaitingAnswer` matches.
  - `hubapi/attention_test.go`: `NeedsAction`, `AttentionRank`, `RollupRank`, `NeedsYouBand`, and `NeedsResponse` classify `(state="awaiting", awaitingAnswer=true)` as Band 1 `needs_you` (`NeedsResponse == false`), `(state="active", awaitingAnswer=true)` as `working`, and legacy `(state="awaiting", askPending=false, approvalPending=false, awaitingAnswer=false)` as `idle` (`NeedsResponse == true`).
  - `cmd/evener-hub/internal/hubcore/{attention_test,tree_live_agreement_test,roster_test}.go`, `cmd/evener-hub/{app_search_test,attention_subscriptions_test}.go`:
    - `ProbeResultFromThread`, `LiveEntryThreadFacts`, `roster_fingerprint`, `DeriveAttentionFromRoots`, `AttentionWatcher.Tick`, `needsYouTier`, `rollupSessions` (including with running subagents/jobs, Review Focus #4), `reportedRollupState`, `NavigationSessionSummary`, `SearchResult`, `attentionBroker.Publish`, and `local_daemon.go` (`Clear` remains `true`) propagate `AwaitingAnswer`.

- [ ] **Step 2: Run the new tests and confirm they fail**
  - Run: `go test ./internal/apptranscript ./hubapi ./server ./cmd/evener-hub/internal/hubcore ./cmd/evener-hub ./agent -run 'Test.*AwaitAnswer|TestStatusChange.*Await|TestNeedsAction|TestAttention.*Await|TestRosterFingerprint.*Await' -count=1`
  - Expected: FAIL (compile error / missing fields).

- [ ] **Step 3: Implement observation, watches, AppWire/Hub/Server plumbing, and run `make generate`**
  - `internal/apptranscript/notice.go`: set `Observation.EndReason = "await_answer"` when `entry.Communicate.AwaitAnswer` is true (before the default `"done"` line).
  - `agent/job_watch_hub.go`: add `AwaitingAnswer bool` (`json:"awaitingAnswer"`) to `rosterChange`.
  - `appwire/{types_thread,types_models_nav,attention,types_session}.go`: add `AwaitingAnswer` fields and include `a.AwaitingAnswer != b.AwaitingAnswer` in `EqualAttentionEntry`.
  - `server/{thread_envelope,appwire_status_stamps,appwire_thread_projection,appwire_record_events}.go` and `cmd/evener/serve_status.go`: add `AwaitingAnswer() bool` to `ThreadEnvelopeSource` and `liveThreadEnvelopeSource`; sample in `facetAsk`; clear in `SetThreadEnvelopeSource`; project onto `EvenerThread.AwaitingAnswer`; stamp explicit `*bool` on `ThreadStatusChangedParams` alongside `AskPending`.
  - `hubapi/attention.go` & `hubapi/navigation.go`: add `AwaitingAnswer bool` (`json:"awaiting_answer,omitempty"`) to `NavigationSessionSummary`; update `blockedOnPerson`, `NeedsAction`, `AttentionRank`, `RollupRank`, `NeedsResponse` (with `2026-12-04` cutover comment), and `NeedsYouBand` for `awaitingAnswer`.
  - `cmd/evener-hub/internal/hubcore/{roster,roster_fingerprint,prober,attention,tree,tree_live}.go`, `cmd/evener-hub/internal/appsource/local_daemon.go`, `cmd/evener-hub/{navigation_projection,app_rpc,app_search,attention_subscriptions}.go`: plumb `AwaitingAnswer` across every live row, fingerprint, rollup (`reportedRollupState`), attention watcher, broker delta trigger, search result, and navigation summary; keep `Clear` enabled in `local_daemon.go:2231`.
  - Run `make generate` from the worktree root to regenerate `appwire-client/typescript/types.gen.ts` and `docs/appwire-protocol.md`.

- [ ] **Step 4: Run Go tests across all modified packages plus `make lint-generated`**
  - Run: `go test ./internal/apptranscript ./appwire ./hubapi ./server ./cmd/evener-hub/internal/hubcore ./cmd/evener-hub/internal/appsource ./cmd/evener-hub ./cmd/evener -count=1` and `make lint-generated` (run targeted `-run` first if `cmd/evener-hub` full run is heavy, then verify full targeted packages).
  - Expected: PASS.

- [ ] **Step 5: Commit Task 2**
  - Stage exact modified + generated files, review `git diff --cached --stat`, and commit with provenance trailer.

---

### Task 3: Shared TypeScript Client (`appwire-client/typescript`) and Parity Fixtures (`testdata/attention/`)

**Files:**
- Create: `testdata/attention/needs_action.json`
- Modify: `hubapi/attention_test.go` (consume `testdata/attention/needs_action.json`)
- Modify: `appwire-client/typescript/sessionAttention.ts`
- Modify: `appwire-client/typescript/railSessionState.ts`
- Modify: `appwire-client/typescript/model.ts`
- Modify: `appwire-client/typescript/reducer.ts`
- Modify: `appwire-client/typescript/sessionActivityStore.ts`
- Modify: `appwire-client/typescript/searchGrouping.ts`
- Modify: `appwire-client/typescript/state/navigation/codec.ts`
- Modify: `appwire-client/typescript/state/navigation/liveAttention.ts`
- Test: `appwire-client/typescript/sessionAttention.test.ts`, `appwire-client/typescript/railSessionState.test.ts`, `appwire-client/typescript/reducer.test.ts`, `appwire-client/typescript/sessionActivityStore.test.ts`, `appwire-client/typescript/state/navigation/codec.test.ts`, `appwire-client/typescript/state/navigation/liveAttention.test.ts` (plus update reducer snapshots if `ThreadModel` gains `awaitingAnswer: false`)

**Interfaces:**
- Consumes: Task 2's regenerated `types.gen.ts` (`EvenerThread.awaitingAnswer`, `ThreadStatusChangedParams.awaitingAnswer`, `NavigationSessionSummary.awaiting_answer`, `SearchResult.awaitingAnswer`).
- Produces:
  - `AttentionClass` includes `"awaitingAnswer"`
  - `AttentionFacts.awaitingAnswer?: boolean`
  - `humanizeState(wireState, askPending, approvalPending?, awaitingAnswer?)` and `needsResponseRest(wireState, askPending, awaitingAnswer?)`
  - `ThreadModel.awaitingAnswer: boolean`
  - `SessionActivityStore` runtime `awaitingAnswer?: boolean`
  - `liveAttention.ts`: `WORDS.awaitingAnswer`, `BANDS.awaitingAnswer = "needsYou"`, `REASONS.awaitingAnswer`, `boardState`, `needsYouRank`

- [ ] **Step 1: Add cross-language parity fixture and failing TypeScript + Go tests**
  - Create `testdata/attention/needs_action.json` with cases covering `(state, ask_pending, approval_pending, awaiting_answer, running_children, offline)` -> `(needs_action, needs_response, attention_class)`, including legacy bare `awaiting` -> `idle`, `awaiting` + `awaiting_answer` + `running_children` -> `awaitingAnswer` (Review Focus #4), `active` + `awaiting_answer` -> `working`, `awaiting` + `ask_pending` + `awaiting_answer` -> `question` (Review Focus #5), `warning` + `awaiting_answer` -> `warning`, `errored` + `awaiting_answer` -> `failed`.
  - Add fixture runners in `hubapi/attention_test.go` and `appwire-client/typescript/sessionAttention.test.ts`.
  - Add failing tests in `railSessionState.test.ts` (`humanizeState("awaiting", false, false, true)` -> `"waiting for you"`, `needsResponseRest("awaiting", false, true)` -> `false`), `reducer.test.ts` (`thread/status/changed` updates `awaitingAnswer` on explicit boolean and preserves prior value when `undefined`, Review Focus #3), `codec.test.ts` (round-trips `awaiting_answer: true` and rejects non-boolean), `liveAttention.test.ts` (`boardState`, `liveBands` rank 1, `whyLine`), and `sessionActivityStore.test.ts` (`runtime.awaitingAnswer`).

- [ ] **Step 2: Run Go + Vitest tests and confirm they fail**
  - Note: First check `node_modules` setup in the worktree (symlink lockfile-matched `node_modules` from the main checkout for `cmd/evener-hub/frontend` and `appwire-client/typescript` per `docs/developing-evener/testing.md#frontend-setup-boundary`; never run `npm ci` through a symlink!).
  - Run: `go test ./hubapi -run TestNeedsActionFixture -count=1` and targeted Vitest in `cmd/evener-hub/frontend`.
  - Expected: FAIL.

- [ ] **Step 3: Implement shared TypeScript client changes**
  - Update `sessionAttention.ts`, `railSessionState.ts` (with `2026-12-04` cutover comment on `needsResponseRest`), `model.ts`, `reducer.ts`, `sessionActivityStore.ts`, `searchGrouping.ts`, `state/navigation/codec.ts` (`awaiting_answer: "optional"` in `ValueRecordKeyTable` + `optional(value.awaiting_answer, bool)`), and `state/navigation/liveAttention.ts`.
  - Update any reducer snapshot tests (`appwire-client/typescript/__snapshots__/reducer.test.ts.snap`) to include `"awaitingAnswer": false`.

- [ ] **Step 4: Run Biome, TypeScript package check, Vitest, and Go `hubapi` tests**
  - Run from `cmd/evener-hub/frontend`: `npx biome check --write ../../../appwire-client/typescript/<touched>` and Vitest on all touched `appwire-client` test files.
  - Run from worktree root: `go test ./hubapi -count=1` and `make test-api-package`.
  - Expected: PASS.

- [ ] **Step 5: Commit Task 3**
  - Stage exact modified/created files, review `git diff --cached --stat`, and commit with provenance trailer.

---

### Task 4: Web Frontend and Mobile-Native UI + Alerts

**Files:**
- Modify: `cmd/evener-hub/frontend/src/shell/rail/railNodes.ts`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/liveBands.ts`
- Modify: `cmd/evener-hub/frontend/src/shell/rail/railFilter.ts`
- Modify: `cmd/evener-hub/frontend/src/shell/PaneTab.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/palette/CommandPalette.tsx`
- Modify: `cmd/evener-hub/frontend/src/shell/statusbar/statusScope.ts`
- Modify: `cmd/evener-hub/frontend/src/panes/session/ConversationBody.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/NextNeedsYou.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/SessionChrome.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/session/chrome/DetailsPanel.tsx`
- Modify: `cmd/evener-hub/frontend/src/panes/zoom/ActivityPeek.tsx`
- Modify: `cmd/evener-hub/frontend/src/notifications/attention.ts`
- Modify: `mobile-native/src/alerts/alertCenter.ts`
- Modify: `mobile-native/src/alerts/AlertBanner.tsx`
- Modify: `mobile-native/src/board/StateMark.tsx`
- Modify: `mobile-native/src/board/boardSearch.ts`
- Modify: `mobile-native/src/session/sessionState.ts`
- Test: `cmd/evener-hub/frontend/src/shell/rail/RailRow.test.tsx`, `cmd/evener-hub/frontend/src/shell/rail/liveBands.test.ts`, `cmd/evener-hub/frontend/src/notifications/attention.test.ts`, `cmd/evener-hub/frontend/src/panes/session/Session.needsYou.test.tsx`, `cmd/evener-hub/frontend/src/panes/session/composer/Composer.test.tsx`, `mobile-native/src/alerts/alertEvents.test.ts`, `mobile-native/src/board/BoardRow.test.tsx`, `mobile-native/src/board/boardSearch.test.ts`, `mobile-native/src/session/sessionState.test.ts`

**Interfaces:**
- Consumes: Task 3's `AttentionClass` (`"awaitingAnswer"`), `AttentionFacts.awaitingAnswer`, `ThreadModel.awaitingAnswer`, `humanizeState` 4th parameter, `NavigationSessionSummary.awaiting_answer`.
- Produces: Complete web + mobile-native rendering, Needs-you cycling, notifications, and alerts for `awaitingAnswer` while keeping `Composer` open (`AskDock` hidden).

- [ ] **Step 1: Write failing web and mobile-native tests**
  - Web:
    - `RailRow.test.tsx` & `liveBands.test.ts`: `state: "awaiting", awaiting_answer: true` renders in the Needs-you band with attention cadence dot even while `running_job_count: 1` or `subagents: { running: 1 }` (Review Focus #4); HoverCard humanizes state as waiting for you (not idle or question waiting).
    - `notifications/attention.test.ts`: `awaiting_answer: true` enters snapshot with `level: "needs_you"`, `needsResponse: false`, and fires under both `asks` and `all` loud scopes.
    - `Session.needsYou.test.tsx`: `NextNeedsYou` includes an `awaiting_answer: true` row.
    - `Composer.test.tsx`: when `status.type === "awaiting"`, `awaitingAnswer: true`, `askPending: false`, the message textbox remains visible and enabled and `AskDock` does not mount.
  - Mobile-native:
    - `alertEvents.test.ts`: transitioning to `awaitingAnswer` fires an alert and transitioning back to `idle` retracts it.
    - `BoardRow.test.tsx`, `boardSearch.test.ts`, and `sessionState.test.ts`: `awaitingAnswer` renders an attention-tinted `StateMark`, lands in `needsYou` band, and reports `{ state: "awaitingAnswer", text: "Waiting for you" }` in `sessionStateLine`.

- [ ] **Step 2: Run targeted web and native tests and confirm they fail**
  - Run Vitest on the touched web test files and native test files (remember `mobile-native` refuses symlinked `node_modules` for `make test-native`, so run native tests cleanly per `docs/developing-evener/frontend-gates.md`).
  - Expected: FAIL.

- [ ] **Step 3: Implement web frontend and mobile-native changes**
  - Web: wire `awaitingAnswer` / `awaiting_answer` through `railNodes.ts` (`effectiveSessionState` `attentionOutranksWork`), `RailRow.tsx` (including why-line rendering `last_message` when present), `liveBands.ts`, `railFilter.ts`, `PaneTab.tsx`, `CommandPalette.tsx`, `statusScope.ts`, `ConversationBody.tsx`, `NextNeedsYou.tsx`, `SessionChrome.tsx`, `DetailsPanel.tsx`, `ActivityPeek.tsx`, `notifications/attention.ts`. Keep `Composer.tsx` `AskDock` gated strictly on `askPending`. Follow `docs/developing-evener/design-system.md` (zero raw controls, zero widget overrides, existing `StatusDot` and tokens only).
  - Mobile-native: add `"awaitingAnswer"` to `NeedsYouKind` (`alertCenter.ts`), map `awaitingAnswer: "awaitingAnswer"` in `MARK_STATE` (`AlertBanner.tsx`), add attention-tinted glyph in `StateMark.tsx`, pass `awaitingAnswer: result.awaitingAnswer` in `boardSearch.ts`, and include `"awaitingAnswer"` in `StateSource` + `sessionStateLine` (`sessionState.ts`).

- [ ] **Step 4: Run Biome, typecheck, web unit tests, and native tests**
  - From `cmd/evener-hub/frontend`: `npx biome check --write <touched>`, `npm run typecheck`, `npm run lint`, targeted Vitest, then from root: `make test-web` (one heavy gate at a time).
  - From `mobile-native`: `npm run lint`, `npm run typecheck` (or `make test-native` if real `node_modules` installed).
  - Expected: PASS.

- [ ] **Step 5: Commit Task 4**
  - Stage exact modified files (never commit a symlinked `node_modules`!), review `git diff --cached --stat`, and commit with provenance trailer.

---

### Task 5: Prompting, Evergreen Product Docs, Simplify, and Final Verification

**Files:**
- Modify: `agent/prompts/system.md.tmpl`
- Modify: `docs/product/lifecycles.md`
- Modify: `docs/product/attention-navigation.md`
- Modify: `docs/product/session-activity.md`
- Modify: `docs/product/subsystems.md`
- Delete (before PR, per `docs/product/README.md:98`): `docs/superpowers/plans/2026-12-04-communicate-await-answer.md`

**Interfaces:**
- Consumes: All behavior and wire contracts landed in Tasks 1-4.
- Produces: Evergreen product documentation, minimal capability-gated prompt guidance, and green local verification gates ready for `/simplify-code`, `par`, and PR creation.

- [ ] **Step 1: Update `agent/prompts/system.md.tmpl` (minimal, capability-gated, positive framing)**
  - Line 19 (inside `{{ else if .HasAskUser }}`): keep crisp positive phrasing mentioning `ask_user` for structured choices and `communicate` (`next="send_and_await_answer"`) when stopping for a partner answer or action.
  - Line 66 (inside `{{ if .ManagerDiscovery }}`): note `evener.awaitingAnswer` identifies a lane stopped via `communicate(next="send_and_await_answer")` waiting on free-form input.
  - Run structural prompt tests (zero wording-oracle unit tests):
    `go test ./agent -run 'TestShippedPromptsOnlyNameToolsTheSessionHas|TestSystemPrompt|TestOneShotOmitsCeremonyTools' -count=1`
  - Expected: PASS (delegates and non-interactive/one-shot sessions emit zero mention of `send_and_await_answer` or `ask_user`).

- [ ] **Step 2: Update evergreen product docs**
  - Update `docs/product/lifecycles.md`, `docs/product/attention-navigation.md`, `docs/product/session-activity.md`, and `docs/product/subsystems.md` in present tense to document `communicate(next="send_and_await_answer")` and `awaitingAnswer` ownership and behavior.

- [ ] **Step 3: Run verification gates serially (one heavy gate at a time)**
  - Run `make lint-generated`, `make vet`, `make lint`, `make test-web`, `make test-api-package` (and `make test-native` if installed), plus targeted Go tests across `agent`, `server`, `appwire`, `hubapi`, `cmd/evener-hub`, `cmd/evener`, `internal/apptranscript`.
  - Check `git status` for any `go.work.sum` lint side effect (per project memory `gates/lint-workspace-checksum-side-effect.md`).
  - Run zero-container prefix-replay check if probe tooling is available on the host, or report clearly if skipped/unavailable.

- [ ] **Step 4: Run `/simplify-code`, remove temporary plan doc, commit, and run `par` once before opening PR**
  - Delete `docs/superpowers/plans/2026-12-04-communicate-await-answer.md` in the completion commit per `docs/product/README.md:98`.
  - Run `/simplify-code` and one pre-PR review pass (`par`), open PR against `main`, add PR URL via `urls_add`, and shepherd per `/shepherd-pr`.

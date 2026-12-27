# Test audit: server-appwire-internalapp-3

Slice: 121 `server/*_test.go` files, 31,599 lines, 577 `Test` functions. The package has 131 test files; the other 10 belong to another slice. Nothing was run: no tests, builds or benchmarks. Line estimates are net changes, negative when lines go away.

## The one to read first

**Some tests in this package test a mock.** `installProjectedMutationCallbacksForTest` (`server/appwire_mutation_test_helpers_test.go:35`) contains its own closed, idle, busy and empty-queue rules. Eight tests in `appwire_server_test.go` assert those rules through it or through its `startTestTurn`. The production server handlers have no such rules, and for two of them the real `Session` does the opposite. See finding 1.

## Inventory

| Area | Files (lines) | State |
|---|---|---|
| AppWire handlers, mixed topics | `appwire_server_test.go` (2506), `server_test.go` (487) | About ten topics in one file, most of the handshake boilerplate |
| Thread envelope | `thread_envelope*_test.go` (11 files, `thread_envelope_test.go` is 1554) | Good behavior tests; repeated park/release scaffolding |
| Transcript history | `thread_history*`, `history_*`, `thread_histories`, `boot_generation*` | Strong harness (`historyHarness`, `servedTranscript`); a second layer repeats the first |
| Retry-safe mutations | `appwire_retry_safe_handlers`, `appwire_mutation_recovery`, `appwire_clear`, `appwire_skillinput`, `appwire_promote`, `appwire_notes*` | Good tables beside older one-off copies |
| Capabilities and status | `appwire_runtime`, `appwire_reasoning_replay`, `appwire_ended_turn`, `appwire_failure_*`, `awaiting_status`, `cov_rhub_server` | Overlapping one-off tests |
| Real-session integration | `transcript_parity*`, `root_frontier_integration`, `descendant_frontier*`, `transcript_authorship`, `quota_wait_projection`, `thread_publication_*` | Valuable; fixtures are cloned |
| Opt-in measurement | `history_acceptance`, `pending_ask_page_measurement` | Both have a live caller |

Counts, all by grep over the slice:

- `MethodInitialize` handshakes: 61 lines in 14 files (30 in `appwire_server_test.go`, 14 in `server_test.go`).
- `DialWebSocket*`: 16 sites in 7 files, beside an existing `dialServerAppWire`.
- `once.Do(func() {` park blocks: 12.
- Types with a fake provider `Name()` method: 12.
- `agenttest` uses: 0.
- `time.After(time.Second)` hang guards: 17. `historyTestWait` (2s) is the guard for the history tests.

## Findings

### 1. Tests assert rules that exist only in a test fake (high, weak-oracle, about -340)

Evidence:

- The fake's own comment says so (`appwire_mutation_test_helpers_test.go:31-34`): "Production AppWire handlers do not consult these server projections; the callback bundle below is the test double". Its rules are at :41-111 and :124-138.
- `appwire_turn_handlers.go` does identity, gate and input-shape checks, then calls the callback. It has no idle, busy or closed logic.
- Tests whose asserted outcome comes only from the fake, all in `appwire_server_test.go`: `TurnStartRejectsClosedSession` :631 (matches the copy `"session is closed"`, a string the fake emits), `TurnStartRejectsRunningTurn` :2170, `TestStartTestTurnIsAtomic` :2191 (its subject is the helper), `TurnQueueRejectsStaleProjectedActiveTurn` :2224, `TurnQueueRejectsWhenIdle` :2248, `TurnDrainAsSteerRequiresQueuedMessages` :2274, `TurnDrainAsSteerRejectsIdleThread` :2299, and `TurnInterruptCancelsTheRunningTurn` :566 (the fake calls `cancelFunc`; production never does).
- Two contradict production. `prepareQueueInput` (`agent/session_client_mutation_input.go:18`) accepts a queue with no active turn. `prepareDrainAsSteerInput` (:109) checks only the revision, emptiness and reservations, so an idle drain with a queued message is accepted.

Plan:

1. Delete those eight tests, plus the pass-through copies `TurnQueueAcceptsMidTurnMessage` :2143 and `TurnDrainAsSteerDispatchesWhenQueued` :2330.
2. Point the remaining callers at `SetRetrySafeTurnFunctions` with a plain callback, then delete the fake and `startTestTurn`. `subscription_admission_resolution_test.go:51,67` install it but do no turn mutation, so they need nothing.
3. Keep `inputFromItems` only while a caller needs it.

Survivors:

| Behavior | Survivor |
|---|---|
| Start while a turn runs | `TestAcceptBehindProcessLocalTurnStillRefused`, `agent/session_recovered_turn_start_test.go:928` |
| Queue while idle is accepted | `TestClientMutation_QueuePublicPathUsesDurableAuthority`, `agent/session_client_mutation_queue_test.go:29` |
| Drain of an empty queue | `TestClientMutation_DrainRejectsSemanticallyEmptyExtraInputWithEmptyQueue`, same file :208 |
| Interrupt with nothing running | `TestInterruptIsRefusedOnASettledSession`, `agent/session_interrupt_scope_test.go:195` |
| Handler identity, gate, Conflict pass-through | `appwire_retry_safe_handlers_test.go` |

Not covered today: start, queue or drain on a **closed** session. I found no closed check by grep in the client-mutation accept files, and no real test. Decide what should happen, then pin it on a real `Session`. I did not establish that a client can reach it, so this is a coverage gap and not a reported bug. No test I found pins an idle drain being accepted either; add that row.

### 2. `Server.cancelFunc` is written and never read in production (medium, dead-code, about -75)

- The only non-test uses are the field (`server/server.go:352`) and the write (:657). The comment at :645 says it is "used by turn/interrupt"; `cmd/evener/serve.go:1061-1067` and :1089 say the opposite.
- It has seven call sites in `cmd/evener/serve.go` (1052, 1070, 1092, 1106, 1117, 1127, 1136) and an interface method (:150).
- `armInterruptRunner` (`serve.go:407`) and its test (`cmd/evener/serve_test.go:298`) exist to order this write against the real one. With no reader, the order protects nothing.
- Test users: `appwire_runtime_test.go:99,204,258,331`, `appwire_server_test.go:166,570`, `appwire_turns_paging_test.go:38`, and `appwire_capabilities_push_test.go:24` (other slice).

Plan: remove the setter, field, interface method and calls; inline `bridge.setMutationRunner` at the three arming sites. Delete `ArmedCancelDoesNotAdvertiseInterrupt` and `StopIsOfferedWheneverSteerIs`, whose premise is the cancel. The arming order against the claim itself must stay as it is.

### 3. A 173-line file is a clone of its neighbour (high, duplicate-tests, about -160)

`diff thread_publication_provenance_test.go thread_publication_separate_handle_test.go` shows one real difference: the second opens the index with `transcriptindex.Open` instead of `h.cache.Acquire` (:127 against :126). Its loop is `for _, catchUp := range []bool{true}`, so its "direct" branch is dead.

Plan: make the first test a three-row table: `direct`, `shared-index-caught-up`, `separate-handle-caught-up`, each row carrying a catch-up function. Delete the second file. All three rows survive.

### 4. `history_boundary_test.go` repeats history-level tests (medium, duplicate-tests, about -160)

| Remove | Survivor | What must move first |
|---|---|---|
| `TestConcurrentAppendsProjectInOrdinalOrder` :487 (checks a count only, despite its name) | `TestThreadHistoryPublishesConcurrentAppendsInOrdinalOrder`, `thread_history_test.go:291` | a `readKeys` count |
| `TestFailedHistoryPublication` :318 | `TestThreadHistoryFailedPublishResyncsAndRebuilds` :392 | the re-read holds all three entries |
| `TestFailedResyncDelivery` :371 (its comment says it does not test delivery) | the same test, which asserts `Epoch() == 1` at :419 | nothing |
| `TestProjectionQueueOverflowResyncs` :921 | `TestThreadHistoryQueueOverflowResyncsOnce`, `thread_history_queue_test.go:250` | an 8-byte-bound row, where one entry alone exceeds the bound |
| `TestThreadHistoryFailedThreadQueuesNothing`, `thread_history_queue_test.go:223` | `TestThreadHistoryThirdFailedRebuildFailsTheThread`, `thread_history_test.go:462` | the `queuedBytes == 0` check |

`TestThreeRebuildFailuresEnterTheFailedState` :654 is **not** a duplicate: it alone covers the server-level read error and the restart. Keep it.

Also fold `recordLine`/`corruptLine` (`thread_history_test.go:811,822`) into `recordTurn`/`corruptNext`, and move the comment stranded at `history_boundary_test.go:459-466`.

### 5. In-process request boilerplate (medium, duplicate-helpers, about -450)

61 handshake lines in 14 files. The usual shape is connect, initialize, send, check kind, assert type. Six private versions exist: `readThreadOverWire` (`thread_envelope_test.go:35`), `rootFrontierWire[T]` (`root_frontier_integration_test.go:282`), `initializeMutationRecoveryConnection` (`appwire_mutation_recovery_test.go:647`), `notesRPC` (`appwire_notes_test.go:29`), `promoteRPC` (`appwire_promote_test.go:46`), `dispatchDaemon` (`appwire_daemon_test.go:41`).

`notesRPC` and `promoteRPC` have the same body apart from the method, and re-initialize on each call.

Plan: in `helpers_for_tests_test.go` add `initializedConn(t, srv)` and `callWire[T](t, conn, method, params) T`, with a sibling returning the wire error. Replace `notesRPC` and `promoteRPC`, build `readThreadOverWire` on them, then convert `appwire_server_test.go` and `server_test.go`. Do this after finding 1 so deleted tests are not converted.

### 6. WebSocket client boilerplate (medium, duplicate-helpers, about -110)

`dialServerAppWire` (`appwire_server_test.go:34`) exists, yet the same file dials by hand at 711, 804, 1799, 1829, 1901, 1958 and 1995. `thread_envelope_test.go:791,886` do too. `newTask2SubscribedClient` (:799) and `awaitTask2Notification` (:822) are the right helpers under a sprint label.

Plan: rename them `newSubscribedClient` and `awaitNotification`, build the first on `dialServerAppWire`, and convert those sites. Leave the raw-transport tests (`history_content_error_test.go:51`, `thread_read_order_test.go:35`), which need frame order.

`TestServerAppWireThreadReadSubscribesForNotifications` :1792 can go: the first row of `TestLocalSubscriptionAdmissionDispositions` (`subscription_admission_resolution_test.go:36`) asserts the same count.

### 7. Fixed windows used to prove something did not happen (medium, flaky-risk, about 0)

testing.md, "Prove a Wait with a Signal, Not a Window", rejects this shape because a slow host lets a broken build pass. Eight sites:

- `notification_wake_test.go:67` and `pending_user_input_wake_test.go:82` (250ms sleeps)
- `appwire_server_test.go:1930` (200ms)
- `history_read_test.go:268`, `thread_histories_test.go:331` (100ms)
- `appwire_clear_test.go:213,248`, `appwire_retry_safe_handlers_test.go:259` (50ms)

Fixes that need no new seam: for the wakes, poll the re-arm flag clear with `testwait.Until`, then check the channel; after unsubscribe, make a second request on the same connection and assert nothing arrived before its reply. `history_read` can poll `hx.history.stop` closed, though that proves close began rather than that it is parked. The rest need checking one by one.

### 8. One- and two-second hang guards (medium, flaky-risk, about -20)

17 `time.After(time.Second)` guards sit on real sessions, sockets and goroutines: `server_test.go:26,44,63,81`, `appwire_server_test.go:1787,1885`, `appwire_clear_test.go:330,390`, `appwire_promote_test.go:169,280`, `appwire_reasoning_replay_test.go:149,229,374`, `image_attachments_test.go:101,173`, `bridge_test.go:374`, `appwire_notes_gate_test.go:129`. `awaitTask2Notification` uses a one-second timer, and `historyTestWait` is two seconds (`thread_history_test.go:33`).

`internal/testwait` uses a shared 30s ceiling for this reason, and other tests here already use 20-30s. A longer guard costs nothing when the test passes. Raise `historyTestWait` to 30s and use `awaitClosed` (`thread_history_queue_test.go:62`) at the channel sites. I have no record of these flaking.

### 9. Wake tests are cloned, and one asserts nothing (medium, weak-oracle, about -110)

- `TestSubmitClientMutationStart` (`server_gaps_test.go:38`) has no assertion, and its comment claims a full-channel check that it does not do. The message (`ClientMutationStart`, `SessionID`) and the drop-when-full rule at `server.go:967` are not asserted there.
- `DeliveredOnceTheSlotFrees` and `RepeatedDropsWakeOnce` exist twice (`notification_wake_test.go`, `pending_user_input_wake_test.go`). Both wakes share `submitGuaranteedWake`, but each passes its own flag, so keep one row per wake.
- `server_test.go:15-84` holds the simple push and full-channel cases.

Plan: one `input_wakes_test.go` table over the four Submit functions: message shape, does not block when full, then guaranteed or best-effort. Keep `TestQueuedInputRunsAfterItsWakeIsDropped` whole.

### 10. Capability tests overlap (medium, duplicate-tests, about -130)

`appwire_runtime_test.go` has `SteerAdvertisesHarnessSupport` :32, `AdvertisesTheRetrySafeRegistrations` :71, `NothingAdvertisedWithoutRetrySafeRegistrations` :99, `InterruptWiredByTheStartupHandler` :114, `InterruptAndQueueAdvertiseHarnessSupport` :146, `ArmedCancelDoesNotAdvertiseInterrupt` :204, `AppStatusAndCapabilitiesAreOneDecision` :258 and `StopIsOfferedWheneverSteerIs` :331. `QueueCapabilityAdvertisesHarnessSupport` is in `appwire_server_test.go:2105`.

The last runtime one asserts `if got.Steer && !got.Interrupt`, which also passes when both are false.

Plan: extend the :146 table with a steer column, so each seam is wired alone and all three outputs are checked per row. Keep the :258 table (status and Send) and the Clear table. Remove the others after finding 2.

### 11. Failure-count tests: three files, three redundant pairs (low, duplicate-tests, about -90)

The "unmeasured" tests set the stub to its zero value, so each differs from its "never wired" sibling only by having a stub installed: `appwire_failure_count_test.go:40/54`, `appwire_failure_push_test.go:62/79`, `appwire_failure_push_running_test.go:59/75`. The push pair is also weaker than the running pair: it starts the same execution but never checks that a status frame arrived.

Plan: one `appwire_failure_count_test.go` with a two-row source table for the running case and the `appThread` case. Set the unmeasured row to a non-zero count so it proves the flag, not the number, decides.

### 12. Retry-safe fixtures and error decoding are repeated (medium, duplicate-helpers, about -180)

- The seven-handler table exists as `retrySafeHandlerCases` (`appwire_retry_safe_handlers_test.go:43`) and again in `thread_envelope_test.go:1192-1366` and `appwire_clear_test.go:448`.
- The `appwire_clear_test.go:448` test repeats the stale-instance fence (`appwire_retry_safe_handlers_test.go:189`) after an identity swap, and adds `RetryDispositionNone`. Move that check and a swapped-identity row into the fence table.
- `appwire_notes_gate_test.go:16,55` are the same test for two verbs.
- Error decoding: 35 hand-written `errors.As(err, &wire...)` sites, although `errorDataOf`/`wireErrorOf` (`appwire_retry_safe_handlers_test.go:133`), `requireMutationErrorData` (`appwire_clear_test.go:32`), `wireErrorInfo` (`appwire_delegate_stop_test.go:93`) and `requestOutcome` (`subscription_admission_resolution_test.go:15`) all exist.

Plan: keep one `wireErrorOf` and one `requireMutationErrorData` in the shared helper file. Leave `TestServerAppWireControlNeedsNoTurnID`, which goes through the router validator.

### 13. Mutation-recovery one-offs belong in its table (low, duplicate-tests, about -130)

`TestAppWireMutation...ResponseLossRetriesOnce` (`appwire_mutation_recovery_test.go:16`) repeats the "queue" row of `TestAppWireMutationReplayTable` (:181). The skill variant (:91) is a missing row. Both rebuild `newMutationReplaySession` (:579) inline. Add the skill row, compare each assertion, then remove both.

### 14. Settlement tests: repeats and a misleading file name (low, duplicate-tests, about -90)

- `UnclaimedStableTurnDoesNotKeepSessionBusy` (`appwire_reasoning_replay_test.go:574`) runs the same steps as `CleanupBeforeSessionEndDoesNotLeaveLateCarrier` :91, which also checks the notification. Remove the first.
- `FailedClaimSessionEndClearsState` :588 differs by entering through `BridgeEvent`. Make it a row of :91.
- Most of the file is about turn settlement, not reasoning. Move those tests beside `appwire_ended_turn_test.go`.
- Seven status-decoding loops can use `statusNotificationsAfter` (`appwire_failure_push_test.go:19`) or `notificationParams` (`history_switch_test.go:199`).
- `ConcurrentCarrierAndCleanupPublishOneTerminal` :413 runs 1000 attempts for each of two states. Check its cost in timing data before changing it.

### 15. Park-and-release scaffolding (low, duplicate-helpers, about -70)

Twelve `once.Do` park blocks: `appwire_server_test.go:904,953`, `thread_envelope_test.go:571,878,1137`, `appwire_rejoin_test.go:29,383,508`, `descendant_frontier_test.go:134`, `thread_envelope_notes_l3_test.go:60,125,181`. Several release with a bare `close(release)`, so a failed assertion before it leaves the goroutine parked.

Plan: `parkOnce(t) (hook func(), parked <-chan struct{}, release func())`, with release idempotent and registered in `t.Cleanup`. `parkPublish` already has this shape. Start with the six envelope-carrier sites, which are closest to identical, and stop there if the others do not fit.

### 16. Scripted-provider and session setup copies (medium, missing-kit, about -200)

- 28 `agent.NewSession(` calls in the slice and 12 fake provider types. `newScriptedSession` plus `parityProvider` (`history_switch_test.go:210`, `transcript_parity_test.go:48`) already cover "real session, scripted replies".
- `queuedInputRecordingAdapter` (`pending_user_input_wake_test.go:190`) ends each turn and records text; a parity step can do that.
- `blockingServerAdapter` (`image_attachments_test.go:178`) and `gatedTurnServerAdapter` (`thread_envelope_test.go:1458`) both block until cancelled. The first panics on a second call (`close` of a closed channel); one adapter serves both.
- `communicate` arguments are marshalled by hand in 7 files besides the one that defines `parityCommunicate`, which builds them.

Keep `quotaWaitProvider`, the authorship providers, `steeringOwnerReplayAdapter` and `bindingProbeAdapter`: each has behavior its test depends on. Rename `parityProvider` to `scriptedProvider` when it becomes the shared one.

### 17. File names and layout (medium, organization, about 0)

- `appwire_server_test.go` is 2,506 lines, at the 2,500-line guide, with about ten topics. After findings 1, 5 and 6, move tests whole into: goal and task carriers, turn requests, subscriptions, thread/read projection, descendant identity.
- Names AGENTS.md bans or that say nothing: `appwire_notes_k3_test.go`, `thread_envelope_notes_l3_test.go`, `server_gaps_test.go`, `appwire_runtime_gaps_test.go`, `cov_rhub_server_test.go`, `appwire_flagday_test.go`.
- `TestAppStatus` in the `cov_` file is a real test and the better one: `TestAppStatusPreservesAttentionStates` (`appwire_server_test.go:618`) is a strict subset. **Move the `cov_` test, delete the subset.** A blanket prune of `cov_*` would remove the wrong one.
- `TestIncrementTurns` and `TestSetProcessingTurn` (`server_gaps_test.go:8,21`) are covered by `bridge_test.go:199` and `appwire_server_test.go:103`.
- Prove each move with `scripts/ops/test-inventory.sh`.

### 18. Job handler tests: clones and copy checks (low, weak-oracle, about -80)

`TestHandleAppJobs{Output,Get}{NilFunc,NotFound}` (`server_test.go:253-380`) fold into one table. Lines 248, 297 and 380 match message text (`"parse event line 3"`, `"job_missing"`), which testing.md rejects. The two NotFound cases already check the code; the source-error case needs a code check in its place. `appwire_skillinput_test.go:302` compares a value the test itself supplies, so it is fine.

### 19. Bridge tests ignore their helper (low, duplicate-helpers, about -90)

Nine tests in `bridge_test.go` build the channel, goroutine and done wait by hand; `feedBridge` (`thread_envelope_test.go:22`) does it. The session start and end cases fold to a table. `TestIntegration_StatusUpdates` (`integration_test.go:9`) repeats `TestBridge_UpdatesStatusOnSessionStart` (`bridge_test.go:45`) through `appThread`; move that check across and delete the file.

### 20. Error tests that accept any error (low, weak-oracle, about 0)

- `appwire_notes_test.go:122,159,210`: unwired and unknown-id cases check only that an error came back; the comments promise Unavailable.
- `reasoning_effort_test.go` (unknown effort, unwired function) and the vision-model errors in `model_set_test.go` check `err != nil`.
- `appwire_server_test.go:270`: the unwired goal case checks only the message kind.
- `appwire_clear_test.go:418`: the busy case checks `err == nil` only.

Add the wire code to each.

### 21. The opt-in measurements are undocumented (low, docs, about +6)

`history_acceptance_test.go` (426 lines) runs through `scripts/measure-transcript-read-model.sh:76-77`, so it is live. No guide under `docs/` outside the superpowers archive names `EVENER_TRM_SESSION_DIR` or `EVENER_TRANSCRIPT_INDEX_REAL`. Add one line to testing.md.

## Looked wrong, but keep

- **`transcript_parity_diff_test.go`** tests a test-only differ, which testing.md lists as a deletion candidate. I argue against deleting it. All four parity tables are `parityTable()` with no rows, so a differ that found nothing would pass every parity test. These four tests are the only proof that it can fail.
- `TestContextFacetFixtureSuppressesAutomaticNaming` guards an allocation budget from a background goroutine. It is 8 lines of code.
- `TestPendingAskPageMeasurementDaemon` skips by design; the hub test starts it as a child process.
- `thread_envelope_notes_l3_test.go`: the two mirror tests cover separate fences. Rename the file, keep the tests.

## Not a finding: parallelism

The slice has few `t.Parallel()` calls. Several hooks are package globals read without a lock (`threadHistoryPublishHook`, `threadReadAfterCutHook`; `thread_history_test.go:27-29` says so), so adding it broadly would introduce races. Get timing data first.

## Recommended sequence

1. Finding 1, with real-`Session` rows for closed sessions and idle drain. Then finding 2.
2. Findings 3 and 4: large deletions with clear survivors.
3. Findings 7 and 8: reliability.
4. Findings 5, 6, 12 and 15: helpers, converting what is left.
5. Findings 9, 10, 11, 13, 14, 18, 19 and 20: tables and oracles, one topic per PR.
6. Finding 16.
7. Finding 17 last, as pure moves.

Each removal PR runs `go run ./cmd/evener-dev/bin dev test-redundancy` for the named survivor and includes the seeded mutation listed for it in the structured findings.

## What I read

**In full:** `appwire_server`, `thread_envelope`, `appwire_runtime`, `appwire_clear`, `appwire_reasoning_replay`, `appwire_mutation_recovery`, `server`, `bridge`, `appwire_retry_safe_handlers`, `history_boundary`, `thread_history`, `thread_history_queue`, `thread_history_recovery`, `thread_histories`, `history_content_error`, `history_publication_restore`, `thread_publication_provenance`, `thread_publication_separate_handle`, `boot_generation`, `boot_generation_notifications`, `appwire_descendant_watches`, `appwire_promote`, `subscription_admission_resolution`, `image_attachments`, the notes files, the failure-count files, `thread_envelope_{failure,question,last_message,turn_ended,access,notes,notes_l3}`, `ingress_identity`, and the small helper, wake, model, security and status files.

**Sampled:** `appwire_skillinput`, `appwire_ended_turn`, `appwire_rejoin`, `appwire_session_tools`, `appwire_retirement_admission`, `appwire_steering_owner_replay`, `askpending_live_notification`, `context_facet`, `history_acceptance`, `history_read`, `history_serving`, `history_switch`, `pending_ask_page_measurement`, `quota_wait_projection`, `thread_read_provenance`, `transcript_parity`, `transcript_parity_diff`, `appwire_daemon`.

**Function names or grep hits only:** `root_frontier_integration`, `descendant_frontier`, `descendant_frontier_lifecycle`, `transcript_authorship`, `history_outline`, `history_window`, `history_publication`, `appwire_turns_paging`, `appwire_session_activity`, `steering_identity`, `quota_wait_attach`, `thread_read_order`, the other `pending_ask_page` files, and the remaining small files. I make no duplication claim about their bodies.

# Test audit: agent-session-client-attention-ask-2

Scope: 39 files, 19,458 lines, all in `agent/`, all named `session_*_test.go`. Paths below drop the `agent/` prefix and, inside a finding, the `session_` prefix and `_test.go` suffix where that is unambiguous.

No tests, builds or benchmarks were run. Every "removable" claim is a reading of both tests. The seeded mutation named with it still has to be run before anything is deleted. Line counts are estimates.

## Health

The slice tests real behavior through real Evener code below a scripted provider. Durability, Stop, steering and quota-wait coverage is deep, and most assertions name a consequence a user would notice. Three things drag on it.

1. Test-only `Session` methods carry their own validation, and at least 10 tests plus two fuzz targets assert that validation. One of them asserts a refusal the shipped handler does not make.
2. A small set of tests cannot fail for the reason they give: a one-request "every request" check, a malformed-output check that dies on another key, an exactly-once event check that stops at the first event, and a race test with no writer.
3. The five largest files (9,055 lines) repeat the same accept/claim/trip/wake setup in nearly every test. History (review rounds, issue ids, CI run ids) sits in comments and file names.

## Inventory

| File | Lines | Read |
|---|---|---|
| client_mutation | 2044 | full |
| communicate_quiet_yield | 1974 | full |
| drain_as_steer_turn_boundary | 1912 | full |
| quota_wait | 1823 | full |
| communicate | 1302 | full |
| communicate_await_answer | 1237 | full |
| communicate_issue831 | 866 | full |
| steering_held | 754 | full |
| escalation | 678 | full |
| queue_persist | 591 | full |
| client_mutation_wrapper | 475 | full |
| communicate_atomic | 464 | full |
| communicate_endturn_oneshot | 410 | full |
| waiting_on_work | 350 | full |
| client_mutation_require_idle | 338 | full |
| queue_entrypoints (no tests) | 335 | full |
| queue_lifecycle_program_fuzz | 333 | full |
| communicate_issue627 | 326 | full |
| escalation_e2e (linux) | 325 | full |
| interrupt_scope | 265 | full |
| steering_carrier | 264 | full |
| queue_promote | 254 | full |
| queue_cancel | 227 | full |
| escalation_invariants (linux) | 210 | full |
| steering_wake_mid_turn | 174 | full |
| client_mutation_recovery_outcome | 167 | full |
| queue_interrupt_claim | 164 | full |
| steering_source | 161 | full |
| escalation_exec (linux) | 123 | full |
| escalation_record | 121 | all but the last ~18 lines |
| steering_reconcile | 117 | full |
| waiting_root_wake | 117 | full |
| queue_skills_projection | 113 | full |
| interrupt_marker_owner | 99 | full |
| queue_cov | 98 | full |
| client_mutation_turn_namespace | 82 | full |
| interrupted_end | 69 | full |
| queue | 53 | full |
| queue_stream_tail_fuzz | 43 | full |

Production files were opened only where a finding needed them.

## Findings

### 1. Tests pin validation that lives only in test-only Session methods (high, weak-oracle)

`queue_entrypoints` defines `Enqueue*`, `DrainAsSteer*`, `PromoteQueuedAsSteer` and `CancelQueued` on `*Session` in a `_test.go` file. Each adds checks before calling the shipped `AcceptClientMutation*` handler: a cancelled context, a closed session, blank text, and for drain "no active turn to steer" (`:71-88`, `:112-131`, `:164-177`, `:205-216`).

The shipped path is `acceptClientMutation` (`session_client_mutation.go:369-490`), with prepare functions at `session_client_mutation_input.go:18-40`, `:109-132`, `:185-206`, `:251-271`. It takes no context and has no closed or active-turn check. A grep for "closed" in `session_client_mutation.go`, `_input.go` and `_queue.go` finds nothing.

Tests that therefore exercise only test code:

- `queue_cancel:201` ClosedSession, `:213` CanceledContext
- `queue_promote:243` ClosedSession
- `session_tools_worktree_covtest_test.go:486`, `:498` and the CanceledCtx test after it
- `events_queue_covtest_test.go:89`, `:101`
- `session_lifecycle_test.go:1408` RejectsIdleWithoutMutatingQueue, `:1443` OnEmptyText (blank text)
- `queue_lifecycle_program_fuzz:164` (enqueue after Close) and op 1 (cancelled context)
- `session_lifecycle_slots_fuzz_test.go:215-222`, which expects the wrapper's exact error strings

`RejectsIdleWithoutMutatingQueue` is the harmful one. It documents that an idle drain is refused. The shipped `prepareDrainAsSteerInput` accepts it.

Fix: strip the added checks so the wrappers only mint an id and call the handler. Delete the tests above that then have no subject. Replace the idle-drain test with one that calls `AcceptClientMutationDrainAsSteer` on an idle session and asserts the queue moves to pending steering. Update the slots fuzz expectations. If a closed session should refuse input, that is a product decision to make in `acceptClientMutation`, with a test there.

`session_lifecycle_test.go:1460` (empty drain) stays: the handler does reject an empty queue. About -110 lines.

### 2. The exactly-once escalation check stops at the first event (medium, weak-oracle)

`awaitExactlyOneResolvedEvent` (`escalation:559-580`) returns as soon as it counts one event. A second emission is caught only if it lands inside the same poll. Two tests rely on it (`:586`, `:611`). `startEventDrain` in the same file (`:542`) already gives the sound shape and `:644` uses it: close the session, wait for the drain, count.

`escalation:473-515` hand-rolls another two-second poll with `time.Sleep`. `escalation_invariants:204` sleeps 20 ms "to let any stray event drain" before asserting absence. `queue_skills_projection:81-101` polls with a sleep though the session can be closed first.

Fix: after `<-done`, call `s.Close()`, wait on the drain, then count exactly one (or zero for the non-interactive case). Delete the polling helper. Mutation: emit `EventSandboxEscalationResolved` twice from the convergence defer. About -55 lines.

### 3. False oracles in the communicate tests (medium, weak-oracle)

- `communicate:37` ToolChoiceNotForced_OnEveryRequest scripts one terminal communicate, so there is one request. Its doc comment claims to cover later rounds.
- `communicate:961` SchemaRejectsMalformedOutput sends `message`, not `content`. The call is refused for the wrong key whatever `output.message:false` does, and the assertion matches the copy "schema validation failed".
- `communicate_issue627:221` SameShapeNonResultToolNotFilled is meant to prove that only the result tool is repaired. Its partial output needs no repair: `:54` sends the same kind of output to the result tool and also expects zero changes. Removing the name check at `session_tools_communicate.go:765` would leave it green.
- `communicate_issue627:280` FillNotRecordedWhenValidationStillFails has nothing to fill, for the same reason.
- `communicate_await_answer:648` ConcurrentSampling starts only readers. With no writer it cannot expose a missing lock.

Fix: move the ToolChoice check into the two-request status row (finding 4). Send `content` with the malformed output. Use `"output":null` in both issue627 tests, since that shape is one the default envelope repair changes (`issue831:58`). Give the sampling test a writer that sets and clears awaiting, or delete it. Mutations: force ToolChoice after round one, accept a boolean `output.message`, drop the name check, commit fill changes before validation. About -45 lines.

### 4. Single-turn communicate tests are copies of one table (medium, duplicate-tests)

`communicate:1176` AvailableImmediately repeats `:71` ResultExitsLoop: one scripted call, same output, one request. It refers to `MinResultRound`, a name that appears nowhere else in the package. `:71`, `:106`, `:197` and `:241` are the same shape with a different script, reply and request count. The five rejected-argument tests (`:143`, `:171`, `:961`, `:990`, `:1022`) are another table. The `toolDeps` literal is copied at `:430`, `:482` and `:569`.

Fix: one turn table (script, reply, requests, ToolChoice stays auto), one rejected-arguments table, one `captureCommunicateDeps` helper. Mutations: ignore `next`, let a second terminal call win, accept each retired key. About -230 lines.

### 5. Communicate argument repair is split across two issue-numbered files (medium, organization)

`communicate_issue627` and `communicate_issue831` (1,192 lines) are named for tickets, as are about 20 tests and the helpers `registerCommunicateForIssue627` and `mustMarshalIssue831JSON`. `communicate_atomic:~441` already has `mustMarshalJSON`.

- The raw-invalid argument table is written three times: `issue831:378`, `:458`, `:513`.
- The hook recorder is written four times: `:547`, `:623`, `:~680`, `:728`. `quiet_yield:338` has `installCommunicateStopHook`.
- `:728` HookStillReceivesValidSchemaInvalidArguments is a subset of `:653` and can be its third row.
- `issue627:109` OutputExampleShowsFullShape builds the same enum schema and asserts the same refusal as `:244` SupersetEnvelopeNotFilled, and never checks an example.

Fix: merge into `session_communicate_argument_repair_test.go`, share one invalid-arguments table across the three entry points, and share one hook recorder. Mutations: skip `ValidateRawArguments`, let the hook see undecodable arguments, treat a superset schema as the default. About -330 lines.

### 6. A production function has only test callers (low, dead-code)

`usesDefaultCommunicateOutputEnvelope(def)` (`session_tools_communicate.go:783`) is called only from `communicate_issue627:254`, `cov_s3_communicate_test.go:106,115,124`, `session_tools_aux_exact_fuzz_test.go:153` and `cov_stweb_fuzz_test.go:201,209`. The shipped code uses the method of the same name at `session_tool_round.go:796`, which goes through `communicateEnvelopeFor`. AGENTS.md requires a production caller for every production symbol.

Fix: delete it and its direct tests and benchmark. The superset and same-key-stricter behavior stays covered through `prepareToolCall` at `issue627:244` and `issue831:207`. Mutation: make `isCanonicalDefaultCommunicateOutputEnvelope` compare key names only. About -45 lines.

### 7. steering_held: two tests repeat their neighbors as "mutation" checks (medium, duplicate-tests)

`:176` StopParksPendingUserSteering_GuardMutation repeats the setup of `:22` and asserts the no-wake-while-held rule already asserted at `:89-94`. `:227` TurnStartClearMutation asserts the hold clears on turn/start, already asserted by `:112` at `:148`. A mutation belongs in the PR proof.

The release tests `:112`, `:269`, `:330` and `:368` are one table keyed by the releasing action. A steer-then-Stop preamble of about 14 lines appears in about 10 tests. Five tests hand-roll a mutex wake counter (`:70`, `:156`, `:201`, `:293`, `:574`) although `countingUserInputWake` exists at `drain_as_steer:191`; `steering_wake_mid_turn:96` does the same.

Fix: delete the two, add `stopOverPendingSteer`, table the four releases with per-row wake and queue-hold expectations. Mutations: drop the `SteeringHeld` guard in `wakeForPendingSteering`; drop `SteeringHeld = false` in each of the four handlers. About -240 lines.

### 8. client_mutation: the running-turn setup is inlined and crash cases are paired (medium, duplicate-tests)

Accept plus claim is written out at 13 or more sites (`:613`, `:667`, `:775`, `:861`, `:960`, `:1007`, `:1056`, `:1113`, `:1192`, `:1293`, `:1432`, `:1506`, `:1755`). Three interrupt tests re-inline the whole of `newIncorporatedInterruptTestStart` (`:1745`): `:1289`, `:1428`, `:1502`. That helper duplicates `runningStartTurn` (`interrupt_scope:15`), which other files already share.

- `:1101` and `:1181` walk the same `after_user` / `after_failure` crash boundaries with about 40 shared lines and different final assertions.
- `:952` and `:993` are one transcript-write-failure case at two entry points. The second is serial with no reason given, and its "must not run" adapter is never checked.
- `TestInterruptStopsWhateverTurnIsRunning` (`session_control_is_session_scoped_test.go:73`, outside this slice) is a strict subset of `interrupt_scope:95`.

Fix: split `runningStartTurn` into claim and incorporate steps and use them; fold the crash twins into one restore with both assertion sets; make the write-failure pair a two-row table that keeps the budget-reservation check. Mutations: skip failure recovery at each boundary, drop the reservation on failure, record the wrong turn in the interrupt fence. About -260 lines.

### 9. client_mutation: runtime interface checks the compiler already makes (low, dead-code)

`:23-35` declares `clientMutationStartLifecycle` and `clientMutationInterruptLifecycle`, and tests assert `any(sess).(...)` or `any(restored).(...)` at `:364`, `:401`, `:1309`, `:1448` and `client_mutation_turn_namespace:59-63`. Neighboring tests call the methods directly. Delete the interfaces and call the methods. A missing method fails the build. About -30 lines.

### 10. quota_wait: the largest fully serial file gives no reason (medium, slow)

32 tests, 1,823 lines, no `t.Parallel()`, no comment. `testing.md` asks for parallel by default and a stated reason otherwise. The fixtures look isolated: `newAttentionLivelockSession` (`session_attention_livelock_test.go:61`) builds a session, temp dir, adapter and fake clock per call; the file sets no environment variable and reassigns no package variable; `driveLaunching` (`:1331`) is a per-session hook.

Fix: add `t.Parallel()` and prove it with a CI race run. If some test needs to be serial, say why in a comment. The same applies to `escalation_e2e` (7 tests), `escalation_record` (3), `steering_wake_mid_turn` (1), and single tests at `escalation_exec:47`, `endturn_oneshot:153`, `:255`, `:307` and `client_mutation:993`. About +45 lines.

### 11. quota_wait: drive-to-wait setup repeated (medium, missing-kit)

About 15 tests repeat session, serve, trip wire, start input, `awaitQuotaWait`. The scripted communicate stream is copied at `:52`, `:67`, `:1106`, `:1716`. An owned running job is seeded by hand at `:636`, `:677`, `:1015`. `:423` QuotaWaitDoesNotSpendRounds is the flow of `:372` "steer still limited" plus `totalRounds == 1`.

Fix: one `startQuotaWait(t)` fixture returning session, clock, adapter and run; one stream helper; move the rounds assertion into the `:372` row. Mutation: count a waited attempt as a round. `:626` and `:1043` stop delegates on different paths and both stay. About -170 lines.

### 12. drain_as_steer: one redundant test, a duplicate helper, five topics (medium, organization)

- `:1030` PersistentSteeringAppendFailureRunsOneCarrierPerExternalWake is contained in `:303`: one refusal, no wake armed, steer queued, session idle, one run on the external wake, two requests, nothing pending. Mutation: re-arm the wake on a failed append. Keep `:1514`, which leaves the acceptance wake in the buffer.
- `externalWake` (`:1013`) repeats the body of `countingUserInputWake` (`:191`).
- History scans at `:1466` and `:1497` repeat `steeringTurnOwner` (`:1565`).
- `:1785` and `:1847` test environment diffs.
- `t.Logf("trace...")` at `:1462` and `:1533`; `time.After(10s)` at `:132` and `:156` where `tripwireCtx` exists.

Fix: delete the redundant test and helpers, then split by topic: carrier and ladder, Stop windows, restore, selection failures, refused claims. Move tests whole and prove the move with `scripts/ops/test-inventory.sh`. About -110 lines.

### 13. The steer mutation literal is written 124 times in the package (medium, missing-kit)

`AcceptClientMutationSteer(appwire.TurnSteerParams{` appears at 124 sites in `agent/*_test.go`, 53 of them in this slice (drain_as_steer 22, steering_held 15, quota_wait 6, steering_carrier 4, quiet_yield 3, communicate 2, steering_wake_mid_turn 1). The equivalent start literal appears 119 times. Most are a text input and a fatal on error, five or six lines each. `queueOneMutation` (`session_stop_and_queued_work_test.go:28`) already does this for queue.

Fix: add `steerText(t, s, id, text) appwire.TurnSteerResponse` and `startText` beside it. Convert only the plain text-and-fatal sites. About -230 lines in this slice.

### 14. await_answer: subsets and a repeated preamble (medium, duplicate-tests)

- `:205` BypassesStopHooks: its await row is proven by `:89` and its end-turn row by `quiet_yield:100`.
- `:288` NotificationWakeEndTurnClears matches the "stop approved end_turn clears wait" row in `:1001`. `:267`, `:361`, `:598` and `:838` can join tables.
- `:312` and `:1175` are one failed-wake scenario.
- About 10 tests repeat adapter, session, ProcessInput, `requireAwaiting`.

Fix: `newAwaitingSession(t)`, fold as above. Mutations: run Stop hooks on an await, keep awaiting after an approved end-turn, clear a paused goal on a failed wake. About -190 lines.

### 15. quiet_yield: a harness re-inlined, clones, private-state assertions (medium, over-testing)

- `:1626` QuietCompanionStampedAtProducer defines a `run` closure and re-inlines it at `:1648` and `:1793`.
- `:816` HubClientMutations has two pairs of near-identical subtests (`:819`/`:850`, `:881`/`:922`).
- `:1255` BoundaryStateMachine asserts `s.comm.phase` and `latestReport` directly for 170 lines, while `:495`, `:1100` and `:1168` check the outcomes through turns.
- The file also holds schema shape, restored-prompt diff (`:583`), report keeping (`:1428`) and Stop-hook steering (`:1470`).

Fix: fold the subtests; keep only state-machine rows with no turn-level counterpart, proven per row by mutation; split schema, contract diff and Stop-hook tests out. About -210 lines.

### 16. Escalation tests: one raise/resolve dance and three sandbox builders (medium, duplicate-helpers)

A done channel, a goroutine around `escalateOnSandboxDenial`, `awaitPending`, resolve and receive appear at 21 sites (escalation 16, record 3, invariants 2). The restricted or read-only session builder is written three times (`escalation_e2e:38`, `escalation_exec:22`, `escalation_invariants:152-178`), differing in mode and `NonInteractive`.

- `escalation_invariants:129` NotReplayable repeats `escalation:384` CloseCancels, with a read of the closed session's map standing in for "nothing to replay".
- `escalation:519` NeverAppendsHistory and `escalation_invariants:102` make the same history check.
- `escalation_e2e:123` and `:151` are one approve/deny table. The deny case matches the words "sandbox" and "denied" though `toolResultIsError` exists at `:293`.

Fix: `raiseEscalation(t, s, tool, res, rerun)` returning the id and the result channel; one `sandboxedEscalationSession(t, mode, cfg, steps...)`; fold the pairs. Mutations: leave the waiter in the map on close, append a turn on resolve. About -210 lines.

### 17. Three escalation files run only on Linux while Evener ships on macOS (medium, coverage-gap)

`escalation_e2e`, `escalation_exec` and `escalation_invariants` (658 lines) carry `//go:build linux`. Their own comments say file tools run in process and need no kernel wrapper (`escalation_exec:19-21`), and they pass invented host facts. `execenv/securepath_darwin.go` is a separate implementation, and sibling tests such as `execenv/securepath_grant_target_test.go` already build for `linux || darwin`. On macOS nothing here drives an approved write, edit or symlink swap through a session. Every job in `ci.yml` runs on Ubuntu, so widening the tag helps macOS developers and makes the tests available to a future macOS lane; it adds no CI coverage by itself.

`TestEscalationWall_NotTriggerableByAnyTool`, `NotModelWatchable` and `SnapshotIsHumanOnly` use no sandbox at all and are still Linux-only.

Fix: change the tag to `linux || darwin`, use `testfs.CanonicalTempDir` where a path is compared, and move the platform-free tests into `escalation`. Run on macOS before landing, since a failure would be a real finding. About +5 lines.

### 18. Queue and steering unit tests: coverage-named file and echo tests (medium, duplicate-tests)

- `queue_cov` falls under the coverage-wave ruling. `:32` checks a private context key set by a test-only wrapper; `queue_interrupt_claim:102` and `:138` check the drain itself. `:74` compares struct fields copied one for one; `queue:15` and `steering_source:21` see the same data on events. `:10` is a context round trip that every queued-turn test depends on.
- `queue_promote:212` QueueChangedCarriesIDs promotes the only entry, so it compares two empty lists. Put the id check in `:135`, where one entry remains.
- `queue_cancel:51`, `:71`, `:87` and `:180` are single-entry removals that fit one table.
- `steering_source:89` can be a row of `:21`.

Mutations: publish `QueueChangedData.IDs` from the wrong index, truncate the returned text, drop images from the injected event. About -190 lines.

### 19. queue_persist: restart cases copied, and a test name that says the opposite (low, duplicate-tests)

`:80`, `:215`, `:252` and `:293` each queue, act, snapshot, close, restore and compare. One table with an `act` function and an all-queues snapshot covers them. `:415` DrainSteering_CrashLosesAtMostInFlightItem says a crash loses the in-flight message; its body asserts that message returns runnable. The header describes life "before this feature". `:505` skips on Windows, which Evener does not ship.

Rename to `CrashReturnsInFlightSteerRunnable`. Mutation: drop the claimed steer on restore. About -90 lines.

### 20. Headless URL removal: the concurrent-addition test has no concurrent addition (medium, weak-oracle)

`client_mutation_wrapper:315` seeds u1, u2 and u3 before calling `RemoveSessionURL`, so nothing changes between the metadata read and the write. An implementation that wrote back the earlier list would pass. The production comment names this exact property ("Computing against fresh metadata under UpdateMeta preserves any concurrent URL additions", `session_client_mutation.go`, `RemoveSessionURL`).

`UpdateMeta` runs once for the read and once for the removal, as `:172-180` already relies on. Add u3 after the first call. Mutation: compute the kept list from the first read.

The same file writes the pass-through `UpdateMeta` closure eight times and seeds the same two URLs repeatedly. `client_mutation_recovery_outcome:25-49` and `:97-117` build the same interrupt fence and journal record by hand. Add `newMetadataBackedStore(t, urls...)` and `armStopFence(t, store, id, turnID)`. About -85 lines.

### 21. require_idle: two tests hold the same fixtures and refusals (low, duplicate-tests)

`client_mutation_require_idle:14-53` and `:237-280` define the same session, params and busy-error closures. The fence and escalation refusals appear in both; the second adds "not journaled" and "retry works".

Fix: one table of blockers (arrange, clear) that asserts busy, not journaled, holds preserved, and accepted after clearing. Keep the budget case separate because it is journaled. Mutations: journal the refusal; clear `SteeringHeld` on refusal. About -110 lines.

### 22. End-turn warning tests match copy and skip the existing call helper (medium, weak-oracle)

`communicate_endturn_oneshot:120-145` asserts the phrases "report separately on completion" and "killed at exit". `:290` in the same file shows the copy-free form: the two lifecycles produce different guidance. Other copy matches: "stays queued" at `drain_as_steer:322`, `:1003`, `:1046`, `:1528`; "session is not processing" at `interrupt_scope:206`; "no longer matches" at `queue_cancel:172` and `queue_promote:190`; "closed" at `queue_promote:251`; "passed as an object" at `issue831:297`; "uses content, not message" at `issue831:762`; "additionalProperties" at `communicate:1017`, `:1049`. Checks for a job id, pid or field name are fine.

The queue conflicts already carry `appwire.CodeConflict`, and `queue_promote:125` uses `wireCode`. Carrier refusal has no sentinel (`session_lifecycle.go:2933` is a bare `fmt.Errorf`); assert that the steer is still pending and one append was refused, which those tests already do. One-shot versus serve needs a check through the real handler that the two outputs differ, since the helper test alone cannot catch a flag that never arrives.

Eight sites run `ExecuteCall(communicateCallArgs...)`, check the error and decode by hand (`communicate:1241`, `:1258`, `:1287`; `endturn_oneshot:49`, `:186`, `:234`, `:364`, `:389`). `execCommunicateCall` (`communicate_atomic:~67`) does this. Let it take a context and use it. Mutation: hard-code `turnEndsProcess` in the communicate handler. About -110 lines.

### 23. Two fuzz targets do little fuzzing (medium, over-testing)

`FuzzSessionQueueStreamTails` (`queue_stream_tail_fuzz:19`) ignores its input, so every execution runs the same three assertions. It also swaps the package variable `newSessionStreamAccumulator`. It holds a slot in `scripts/fuzz/fuzz-targets.txt:523`. Its three cases belong in plain tests in the default suite.

`FuzzSessionQueueLifecycleProgram` (`queue_lifecycle_program_fuzz:21`) mostly checks that two runs give the same trace. A deterministic bug in queue order passes. Op 6 has no case. `qlifExerciseNotificationRetry` and `qlifExerciseQueueHelpers` run identical fixed steps on every execution, twice.

Fix: convert the first to a serial unit test with a stated reason and drop its line from the target list. For the second, keep a small expected queue (ids and texts) alongside the program and compare after each op; run the fixed helpers once as ordinary tests; remove op 6. This edits the target list only and removes no gate tooling. Mutations: pop from the tail; accept steering when closed. About -30 lines.

### 24. Comments and names carry history (low, docs)

A pattern count for review rounds, kata ids, issue numbers and similar labels matches 81 lines in 21 of the 39 files. Highest: drain_as_steer 19, steering_held 14, queue_entrypoints 14. drain_as_steer also cites a CI run id and a commit "measured at". `steering_carrier:12-33` and `interrupt_scope:128-148` narrate the bug and its former comment. `steering_wake_mid_turn:15-41` still reads as an open question.

Fix: keep the invariant, move the story to commit messages, do it while touching each file for the items above. `queue_entrypoints` documents test wrappers at product length (about 100 comment lines). About -260 lines.

### 25. steering_carrier: one obligation tested twice (low, duplicate-tests)

`:240` StrandedClaimWouldRefuseTheNextTurnStart repeats the cancelled-context row of `:186` and adds a turn/start that must be accepted. Add that step to the row. Mutation: skip releasing the carrier claim on early return. About -28 lines.

## Checked and left alone

- `communicate_atomic`: the competing-call tables, cross-shape case and concurrent case each catch something different.
- `queue_interrupt_claim`: both halves are needed, and the revision oracle is exact.
- `steering_reconcile`: a compact rule table.
- `waiting_on_work`: the handoff tests watch different seams.
- `waiting_root_wake`, `interrupt_marker_owner`, `interrupted_end`: small, distinct, real consequence.
- `quota_wait:626` and `:1043`: different stop paths.
- `drain_as_steer:1514`: the only test that leaves the acceptance wake buffered.

No product defect was proven. One question for Jesse comes out of finding 1: whether a closed session should refuse queue, promote, cancel and drain. The test wrappers say yes; the shipped handlers do not check.

## Recommended sequence

1. Oracle repairs: findings 1, 2, 3, 20. They change what the suite can catch, so they come before any deletion.
2. Finding 17: widen the escalation build tag and run on macOS.
3. Small shared helpers: finding 13, then the fixtures in 7, 8, 11, 14, 16.
4. Folds and deletions with mutation proof: 4, 7, 8, 12, 14, 15, 16, 18, 19, 21, 25.
5. File merge and splits, moves only: 5, 12, 15.
6. Finding 10 (parallel) after the fixtures settle, with a CI race run.
7. Findings 6, 9, 22, 23, 24 alongside whichever file is open.

Rough total: about 3,000 fewer lines across the slice and the few neighbors named above.

# Slice audit: agent-delegate-resource-attention

All paths are under `agent/` unless a longer path is given. Read-only audit: no test, build or mutation was run. Line estimates are net and approximate.

## Health

64 files, 33,840 lines, 583 `Test` functions, 261 helpers (4,253 lines). Most tests drive the real controller, real journals and real sessions with only the provider scripted, and the assertions are usually typed state. The cost is in repeated setup, one 6,229-line file that is also the de facto fixture library for 23 files, and 321 serial tests of which about 295 reach no process-wide state that the scan could find.

No reachable product defect was found.

### What was read

- In full: `delegate_resource_supervision_test.go`, `delegate_resource_runtime_test.go`, `delegate_delivery_test.go`, `delegate_delivery_branches_test.go`, `delegate_resource_watch_test.go`, the 11 `delegate_close_drain_*` files, `delegate_resource_supervision_stall_report_test.go`, and the small attention files `drive`, `guard`, `single_authority`, `parent_chain`, `head_of_line`, `state`, `queue_testhelpers`.
- Large parts: `delegate_inline_test.go` (1-1040, 1645-1900, 2054-2174), `delegate_resource_create_test.go` (32-310, 1580-1860), `delegate_update_test.go` (720-1040, 1341-1540), `delegate_resource_retention_stop_test.go` (1-470), `delegate_attention_ancestor_fence_test.go` (505-795), `delegate_resource_supervision_diagnostics_test.go` (1-345), `delegate_resource_tools_test.go` and `delegate_resource_bootstrap_test.go` (1-330), `delegate_update_live_test.go` (1-245), `delegate_disposal_hint_test.go` (1-300), `delegate_exclusion_consistency_test.go` (1-300, with a gap).
- Function lists, greps or short excerpts only: `delegate_attention_{causes,consume_on_present,give_up,seen,refusal_warning,restore_warning,stop_discard}`, `delegate_update_{drain_recovery,routing}`, `delegate_resource_worktree`.
- Not opened beyond pattern scans: `delegate_delivery_held`, `delegate_artifacts`, `delegate_resource_{shell,readonly,readonly_unix}`, `delegate_authority_header`, `delegate_effort_alias`, `delegate_default_grant`, `delegate_child_config_differential`, `delegate_child_lookup`, `delegate_conversation_{fuzz,snapshot}`, `delegate_cold_resume_*`, `delegate_activity_publish`, `delegate_exclusion_{consistency_unix,request_wiring}`, `delegate_attention_{evidence,delivery_ack}`.

## Inventory

| File | Lines | Tests | Serial |
|---|---:|---:|---:|
| delegate_resource_supervision_test.go | 6229 | 88 | 78 |
| delegate_resource_runtime_test.go | 2534 | 48 | 42 |
| delegate_inline_test.go | 2174 | 22 | 0 |
| delegate_resource_create_test.go | 1952 | 25 | 1 |
| delegate_resource_watch_test.go | 1590 | 23 | 19 |
| delegate_update_test.go | 1561 | 24 | |
| delegate_delivery_test.go | 1462 | 36 | 34 |
| delegate_attention_consume_on_present_test.go | 1040 | 16 | |
| delegate_resource_retention_stop_test.go | 810 | 19 | 17 |
| delegate_attention_ancestor_fence_test.go | 795 | 9 | 9 |
| delegate_attention_causes_test.go | 776 | 18 | 11 |
| delegate_delivery_branches_test.go | 740 | 49 | 0 |
| supervision diagnostics + stall_report | 839 | 12 | 0 |
| 11 `delegate_close_drain_*` files | 1489 | 15 | |

A blank serial cell means the count was not itemised here. The other files are under 740 lines each.

Repeated idioms across the slice: `newColdDelegateFixture*(` 121, `restoreSupervisionRoot(` 102, `waitForStableSupervisionRun(` 114, `warmStableSupervisionDelegate(` 47, `FinalResponse("warm result")` 49, `quietYieldResponse(` 26 (all with the same JSON), `delegateRuntime{owner:` 74.

## Findings

### 1. About 295 serial tests reach no process-wide state (high, slow, cross-cutting)

`docs/developing-evener/testing.md:233` says every agent test starts with `t.Parallel()` unless it reaches process-wide state. A static transitive scan of test and helper functions found 321 serial tests; 25 write a package variable or call `t.Setenv` / `slog.SetDefault`, and one more pushes the package-wide close budget (`delegate_close_drain_failclosed_test.go:134`). Candidates by file: supervision 78, runtime 41, delivery 34, watch 19, retention_stop 17, worktree 14, causes 11, ancestor_fence 9, held 9, update_live 9 (eval-tagged), give_up 8, shell 8, seen 7, bootstrap 4, others.

The scan does not follow methods or production code, so the list is a candidate list, not a proof.

Must stay serial: `cold_resume_ceiling:33`, `exclusion_consistency` 81/130/186/276/338/374/415/468/522, `exclusion_consistency_unix:25`, `exclusion_request_wiring:26`, `restore_warning` 39/93, `runtime:574`, `update_live:40`, `readonly:411`, `bootstrap:413`, `attention_evidence:17`, `attention_seen:282`, `close_drain_hookbound` 24/56, `close_drain_stopbudget:26`, `close_drain_warning:174`, `close_drain_asynchook:31`, `close_drain_failclosed` (second test).

Plan: add `t.Parallel()` one file at a time, repeat each file under `-race`, and add the "Not parallel:" comment to the exceptions.

### 2. Nudge suppression subtests cannot fail for the reason they name (high, weak-oracle)

`delegate_resource_supervision_test.go:1708` ("cancellation") scripts `FinalResponse`, which records a terminal report. `delegate_tree_intents.go:901` then returns `UseExistingTerminal`, so `needsNudge` is false whatever `!cancelRequested` in `shouldNudge` (`subagents.go`) says. "steer" (1679) has the same script; it does prove the steering continuation ran, but proves nothing about a nudge. `PendingSteerPrecedesAutoNudge` (1913) uses empty responses and is the real steer oracle. No test in the slice was found that cancels a run which still owes a report.

Plan: delete the steer subtest (survivor 1913); rewrite cancellation as an empty-response run cancelled at its last attempt; keep exhaustion (1742). Prove with a mutation that drops `!cancelRequested` from both nudge conditions. If the mutation still survives because the cancelled context blocks the nudge by itself, record that the guard is redundant and delete the subtest (survivors 1848, 2059).

### 3. Twelve tests, 839 lines, test the test harness (medium, over-testing)

`delegate_resource_supervision_diagnostics_test.go` (4 tests, 499 lines) and `..._stall_report_test.go` (8 tests, 340 lines) assert the contents and locking of `stableSupervisionFailureSnapshot`, `stableSupervisionState`, `stableSupervisionRefusal` and `stableSupervisionEntryRefusal`, all defined in `_test.go` files and called only by `waitForStableSupervisionRun` (`supervision_test.go:3954`). `testing.md:51`: "Never test test-only helpers, mock internals, or guards-of-guards". One pins a whole diagnostic string as a golden (stall_report:134). The wait also logs two overlapping reports (3967 and 3982). 4329 and 4758 are further tests of the wait helper.

Plan: delete both files' tests, delete `stableSupervisionFailureSnapshot` and `agenttest.Script.HoldForTest` (its only caller is diagnostics:95), keep `stableSupervisionState`. Before deleting, confirm that the production behavior touched along the way (paced arm retry succeeding, `NotifyDelivered` after a drained notification) is covered in `session_attention_test.go` and the job notification tests; move it there if not. The non-blocking reads came from real stalls, so keep the TryLock comments.

### 4. Supervision file is 6,229 lines and owns the shared harness (medium, organization)

It mixes at least eight topics: completion gate (90-1656), nudge and steer (1658-2120), cleanup and packets (2223-2708), SubagentStop (2710-2805), quiet watchdog (2858-3769), harness helpers (3803-4317, 4592-4752), re-drive (4435-4590), unleased watch and fold (409-746, 4811-5548), restart cancellation (5559-5832), timers (5931-6144). `restoreSupervisionRoot` (3868) is used by 23 files. The ceiling is about 2,500 lines and W2-19 already approves splitting over-2,000-line agent files as pure moves. Runtime (2,534) is just over and holds `newColdDelegateFixture` (2395-2534), used by 36 files.

Plan: after the deletions and folds below, move the harness to `delegate_supervision_helpers_test.go`, then split by topic in pure-move commits checked with `scripts/ops/test-inventory.sh`.

### 5. Coverage-wave file under a behavioral name (medium, over-testing)

`delegate_delivery_branches_test.go` came from "test: improve statement coverage across all Go modules (#371)". Most of its 49 tests poke nil or empty branches of private helpers on hand-built zero structs. 17 pins an error variable's text; `TestResolveDelegateInlineClaimNil`, `TestNotifyDelegateAttentionNil` and both `TestRequeueReplayable...` assert nothing. 632-649 hand-rolls `strings.Contains` and keeps imports alive with `var _ = fmt.Sprintf`. `contains` is also called from `delegate_shell_repair_covtest_test.go`, `delegate_tree_watch_covtest2_test.go` and `session_client_mutation_persist_covtest_test.go`.

Keep: `HTMLEscape`, `MarshalError`, `NamesItsKind`, `CannotCloseOrForgeAFrame`, `KeepsLookalikeMessagesWhole`, `RejectsUndecodableMessage`, `ResolveDelegateInlineClaimOnce`, plus any row that `dev test-redundancy` shows is unique with a reachable caller. This follows the settled coverage-wave ruling.

### 6. Warmed-child setup repeated in 20+ tests (medium, duplicate-helpers)

`newColdDelegateFixture`, a "warm result" step, `restoreSupervisionRoot`, `warmStableSupervisionDelegate`, `waitForStableSupervisionRun` in sequence at supervision 410, 511, 586, 4812, 4885, 4935, 5043, 5116, 5198, 5285, 5389, 5560, 5707, 5872, 5932, 6050, and in diagnostics, stall_report and `attention_drive`. 49 warm-result literals; 26 identical quiet-yield payloads.

Plan: `newWarmDelegate(t, clock, steps...)` returning root, sub and fixture, plus `finalStep(text)` and `quietStep(id)`. One constructor, no option bag. Tests that need a different descriptor keep the long form.

### 7. Blocked-provider start, steer and job_stop blocks copied (medium, duplicate-helpers)

`send` + error check + `<-entered` appears at 17 supervision sites (1438, 1693, 1719, 1781, 1832, 1866, 1930, 1991, 2077, 2282, 2366, 2442, 2535, 2635, 2747, 2785, 3684); the steered check at 7. `newBlockingColdDelegateRuntime` and `newStableStopRuntimeHarness` (runtime:1613) already do this. The `jobStopTool(waitCtx, ...)` goroutine is copied at runtime 1223, 1282, 1335, 1390 and retention_stop 380. The ReserveStart / CommitStart / restore prologue is copied at runtime 83, 2264, 2305, 2341, 2374.

Plan: adopt the existing harnesses, add `invokeJobStop(t, harness)` and `committedRestart(t)` in the runtime helpers.

### 8. Cleanup tests copy the packet lookup, the fake shell and a whole scenario (medium, duplicate-helpers)

The loop that finds the latest terminal packet is copied 6 times (supervision 2332, 2407, 2498, 2570, 2691; runtime 1211). The fake `runningJob` registration is copied at 1999, 2374 and 2543. `FatalNudgeRunStopsOwnedShell` (2223) and `OrdinaryMissingTerminalCleanupPrecedesPacketEvidence` (2582) are 127 lines each with the same lane, executor and packet decode; they catch different branches (fatal provider error and late-steer refusal; ordinary missing report), as do 2351 and 2512.

Plan: `latestTerminalPacket(t, controller, id)`, `registerHeldShell(t, sub)`, and one scenario function with two rows for each pair. Both rows stay.

### 9. Watch restart block copied four times (medium, duplicate-helpers)

`delegate_resource_watch_test.go` 779-802, 904-928, 1047-1071 and 1264-1287 release receipts, close the journal, transcript and store, seed the bootstrap journal, build a `fresh` Session and bootstrap it. The nested receiver `watchArgs` literal is copied at 231, 831, 1017 and 1140.

Plan: `(*stableWatchRuntimeFixture).restart(t, deliveryIDs...) *Session` and `delegateReceiverWatchArgs(receiverID)`.

### 10. Controller reopen written by hand beside two existing helpers (medium, duplicate-helpers, cross-cutting)

`restartDelegateDeliveryController` (delivery:1299) and `reopenDelegateControllerForTest` (consume_on_present:77) do nearly the same. Open-coded copies: runtime 934, 995, 1034; retention_stop 425; watch 862; worktree 584; inline 1067; and outside the slice `delegate_tree_finish_test.go` 132/165/294/490, `delegate_tree_start_test.go` 157/200, `delegate_tree_restore_test.go` 783.

Plan: one `reopenDelegateController(t, c, path)` that carries over `stateDir`, limits and clock. Leave sites that need a distinct config (session_attention, inline).

### 11. Same-script tests that should be tables (medium, duplicate-tests)

- `AttentionFollowUpRequiresReport` (115) and `AttentionGoalContinuationRequiresReport` (1154): same script, differ by Enqueue or SetGoal. Two rows. `CommittedAttentionStartRefusesASecondTurn` (217) adds the hand-off seam: keep it, share setup.
- Rollback re-drive trio 770 / 853 / 939, 70-85 lines each on one skeleton: three rows.
- `SubagentStopRunsAfterFinishAndBeforeContinuation` (2710) and `SubagentStopBlockingStartsOneContinuation` (2717) run the identical scenario: fold with 2724 into a two-row table asserting hook order and output.
- `delegate_resource_create_test.go` 61 and 154: same `new_session` fault, one asserts the commit is durable before construction, the other the closed aggregate. One test with both assertions.
- Creation `max_wait_ms` absence and alias absence: tools 48-74 and create 1580, 1609. Keep the registered-tool versions in create; tools 52-74 marshals a hand-built struct.
- `delegate_resource_watch_test.go:1189` repeats `delegate_legacy_state_covtest_test.go` `TestFirstLegacyDelegateWatch_WatchTarget` one for one. Keep one in a behavior-named file.

### 12. Quiet watchdog overlap (low, duplicate-tests)

`WaitsForOwnerTurnBoundary` (3373) is contained in `DeferredClaimReadmitsIdenticalContent` (3017): both hold the receiver processing, expect no append, idle it and expect the same identity; 3017 also checks the frame. `SuppressesRepeatWithinWindowAndRearmsOnActivity` (2888) is contained in `RepeatsEachWindowWhileSilent` (2913), which checks the mid-window tick and the activity rearm with exact IDs. Mutations: drop the processing check; drop the activity reset.

### 13. Close-drain topic scattered over 11 files (medium, organization)

1,489 lines, 15 tests, one to three per file. The counting Notification hook (runner, `printf 'hit\n'` command, log read) is copied in warning:132, hookrecord:77, incompletehookbound:45, expiredhook:40, incompletehook:42. `expiredhook` calls `emitCloseDrainWarnings` with the same expired cutoff and live cascade as `incompletehookbound`; its only extra step is `retryCloseDrainWarnings`. `hookbound`'s two tests are two rows. Comments narrate earlier fixes, which AGENTS.md sends to the commit message.

Plan: `installCountingNotificationHook(t, s) func() int`; move the retry assertion into `incompletehookbound` and delete `expiredhook`; merge into `delegate_close_drain_test.go` and `delegate_close_drain_hooks_test.go`. Mutation: make the retry re-dispatch the hook.

### 14. Assertions weaker than the test's name (medium, weak-oracle)

- `delegate_delivery_test.go:1347` `DeliveryReceiptBeforeStopDrainsAndCleans` ends after the final `Reconcile` without checking `result.done` or the durable completion. A stop that never completes passes.
- `delegate_resource_watch_test.go:1110` `TerminalFramePrecedesEndNotice` never looks for an end notice or an order; `indexWatchEvent(...) < 0` is only a presence check.
- `delegate_resource_watch_test.go` 180, 207, 1111, 1134 call `requireDelegateWatchArgs` and discard the result.
- `delegate_inline_test.go:2112` is named `...AndUnblockOnStop` but has only the shared-result subtest; 2054 covers stop.

Plan: assert `<-result.done` and `SubtreeStopCompleted`; assert the notice event and its index or rename; drop the discarded calls; rename 2112.

### 15. Fixed sleeps stand in for "the wait has started" (medium, flaky-risk)

`delegate_inline_test.go:2095` and `:2159` sleep 30ms so that `Wait` is probably parked; `supervision_test.go:4348` sleeps 50ms. If the goroutine is late the test passes without exercising the race. `testing.md` bans fixed sleeps for this. The inline handle state already has a `waiting` flag (`delegate_inline.go:119`, set at 689).

Plan: `testwait.Until` on `state.waiting`, reached through `sessionCodeAgentHost.byID` as 458-468 does. 4348 goes with finding 3 or uses a refusal counter.

### 16. Human-readable text used as an oracle (medium, weak-oracle)

Error text: supervision 2400, 2479, 2490; inline 957, 960; delivery_branches 737; bootstrap 269; shell 181; effort_alias 92. Rendered prose: runtime 1368, 1371 (structured fields already asserted at 1355-1362); retention_stop 206-218, 246, 268, 279-283; disposal_hint 21, 140, 151; watch 1180; supervision 4715, 4777; create 1690-1698. `legacy_delegate_activation` (tools:345) and `invalid_request` (default_grant:29) are machine codes embedded in text and can wait.

Plan: drop the prose lines where typed state is asserted beside them. Where no typed signal exists, use a sentinel in the production error (`jobs.go:1034`, `jobs.go:1708`, `sandbox_delegate.go:98`, `delegatestore/store.go:325`) and `errors.Is`. For the disposal hint use `metadata.Worktree.DisposalHint != ""`, which disposal_hint already does for the nested case.

### 17. Eval-tagged unit tests never run (medium, never-runs)

`delegate_update_live_test.go:1` is `//go:build eval`. One of its 10 tests is live; the other nine (from 303) are deterministic tests of its own classifiers. The Make and CI hits found for the tag are vet and lint (`make/linting.mk:85`, `ci.yml:432`), so nothing executes them, and they are tests of test-only helpers.

Plan: delete the nine, or move the classifiers to an untagged file if they are worth trusting. Deleting matches the policy.

### 18. Bundled scenarios (low, organization)

Second, unrelated scenarios appended to the same test: supervision 3280 (nested arm failure starts at 3308), delivery 591/609, 632/657, 1016/1072, watch 206/230 (session receiver, then delegate receiver), watch 758/819. Terminal-metadata fixture duplicated at runtime 1110-1178 and 1970-2040. Give each scenario its own subtest and share one finish builder.

### 19. A one-second wait on the passing path (low, slow)

`parentCloseColdRestoreJoinWindow` (runtime:545, used at 639) always burns its full second when the code is right, because it proves absence by waiting. The window is deliberate and documented, and the final assertion at the join is sound. Try running the test under `testing/synctest`, as the draining-coordinator tests in `delegate_update_test.go` do, so the window costs no real time; leave it alone if the restore's file work does not settle in a bubble.

### 20. Plan-stage names and one-test files (low, organization)

`task6...` identifiers in `delegate_resource_create_test.go` (27 lowercase hits: 1806, 1823, 1836, 1865, 1898, 1929, 1938 define them) name a plan step. AGENTS.md bans sprint and round labels in tests. `delegate_attention_{head_of_line,parent_chain,state,single_authority,delivery_ack,evidence}_test.go` hold 12 tests on the attention queue. `TestDelegateWatch_LaterCoalescedUpdateSurvivesEarlierAck` (watch:422) only calls `jobstore.FoldWatchSends` and belongs in `internal/jobstore`. Rename and move when those files are next touched.

`delegate_attention_guard_test.go` parses production source to pin a shared predicate. It states why no behavior test can do it and follows an existing guard convention, so no change is proposed.

## Recommended sequence

1. Oracles first: 2, 14, 15 (small, and they make later removals safer).
2. Deletions with mutation proof: 3, 5, 12, 17.
3. Folds and helpers: 6, 7, 8, 9, 10, 11, 13, 16.
4. Pure-move splits: 4, then 18 and 20 as files are touched.
5. `t.Parallel()` per file with `-race` repeats: 1 and 19. It can start earlier on files the steps above leave alone (retention_stop, worktree, causes, ancestor_fence, held).

Each removal PR lists its named survivors, runs the seeded mutation above, and attaches `go run ./cmd/evener-dev/bin dev test-redundancy` and `scripts/ops/test-inventory.sh` output.

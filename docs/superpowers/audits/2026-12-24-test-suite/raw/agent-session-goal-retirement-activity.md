# agent session: goal, retirement, activity, drain, lifecycle, restore

Slice: 78 files, 34,336 lines, 524 tests and fuzz targets, all in `agent/`. Paths below are relative to `agent/`, and the `session_` prefix and `_test.go` suffix are dropped (`retirement_evidence:561` is `agent/session_retirement_evidence_test.go:561`).

**What was read.** In full: 42 files, covering goal (all 14), lifecycle, the drain family except backoff and report, retirement evidence / admission / prepare / preservation / parked attention / release race, `activity`, activity delegate wait, activity report capture budget, fail_closed, recovered_turn_start, stop_and_queued_work, warm_counts, resume hooks / integrity, start_reinjection, close warning / policy / race, lifecycle_tail_coverage_fuzz. In part (5): drain_backoff, activity_report_preview, and the fuzz files lifecycle_slots, resume_turn_program, restore_close_status. The other 31 files were checked by test name and grep only: the remaining activity files, restore_* (seven files), start_{tools,environment,access}, startup_*, cold_evidence, residency_wake, scratch_lease, recovered_turn_order, failure_count, failed_turn, drain_report, close_lock_order, resume_turn_seed.

Nothing was built, run or mutated. Line deltas are estimates. Every removal needs its seeded-mutation proof at PR time (`dev test-redundancy unique|pairs|mutate|proof`, `scripts/ops/test-inventory.sh`). Runtimes come from the audit's shared measurement log, taken on a busy host while it was still running, so use them for ranking only. That log had no result yet for some parallel tests.

## Inventory

| Area | Files | Lines | State |
|---|---|---|---|
| Retirement | evidence, preservation, admission, prepare, scratch_lease, cold_evidence, residency_wake, parked_attention, release_race | 6,746 | Strong oracles on real state. Large repeated ceremonies. `evidence` alone is 3,709 lines. |
| Goal | classifier, dependents, handoff, goal, progress, ask, gate, par, persist, live, race, loop, fix, transcript | 7,077 | Good behavior tests. Two monoliths, scattered helpers, about 20 near-clones. |
| Job-tree drain | drain, stopped_delegate, undisposed, stall, terminal, backoff, seed100_more, serve_lifecycle, report | 4,817 | Strong. 50 ms sleeps as an oracle, leftover one-row tables. |
| Activity | 15 files | 5,749 | The best part of the slice: structured wire oracles. Only scaffolding repeats. |
| Lifecycle, close, turn start, queue | lifecycle, recovered_turn_*, stop_and_queued_work, fail_closed, close_*, failure_count, failed_turn | 5,554 | Good, but `lifecycle` is a grab bag and `close_warning` checks prose. |
| Restore and start | resume_*, restore_*, start_*, startup_* | 3,345 | Good. The reinjection setup is copied. |
| Coverage-style fuzz | lifecycle_tail_coverage_fuzz, lifecycle_slots_fuzz | 1,048 | `tail_coverage` should go. `slots` has real oracles. |

## Findings

### 1. Coverage-label fuzz file, and the production fault seam it keeps alive (high, dead-code)
`lifecycle_tail_coverage_fuzz` has six targets (26, 105, 172, 210, 248, 325). Four ignore the input (`_ = seed`, one `f.Add(byte(0))`). Teardown's discard and close cases assert nothing, PromptHook asserts only that there was no error, and PhaseFault asserts only `err != nil`.

It is also the only caller of 11 of the 16 fault points that `sessionLifecycleFault` puts in production code: `inject_watch_notification`, `settle_watch`, `round_cancel`, `abort_after_log`, `abort_after_usage`, `emit_assistant`, `post_tool_steer`, `abort_before_tools_cancel`, `abort_before_tools`, `persist_tools`, `after_action` (`session_notifications.go:50,324`; `session_lifecycle.go:1674,1898,1912,2006,2065,2119,2122,2171,2225,2242`). Other tests use `append_notification`, `panic`, `abort_after_model`, `yield_observer` and `exec_tools`.

Plan: move the `selectDrainNextAction` rows, the durable-already-injected check and the delivery-fault checks into ordinary tests. Delete the file, its rows at `scripts/fuzz/fuzz-targets.txt:517-522`, and the 11 seam points. For `persist_tools` and `after_action`, first check whether a fault-injecting transcript or strategy already covers the error return. If not, add one ordinary behavior test. About -330 test lines and -12 production lines.

### 2. Real drain contracts run only under the fuzz build tag (medium, never-runs)
`jobtree_drain_seed100_more:14` (113 lines, no test of its own) is called only from `jobs_seed100_fuzz_test.go:37`. It holds unique checks: `waitDrainWake` contracts, store and kick faults, and a stop-gated child being neither drained nor outstanding. Plain `go test` never runs them.
Plan: move them to `jobtree_drain` as table tests and delete the file. Coordinate with the slice that owns `jobs_seed100_fuzz_test.go`. About -20.

### 3. `assertParked` sleeps 50 ms and can pass wrongly (high, weak-oracle)
`drain_stall:185-197` proves "still parked" by waiting 50 ms and seeing no return. A drain that returns late passes. It is called 19 times in `drain_stopped_delegate`, and also in `drain_stall` and `drain_serve_lifecycle`. The first and last of those are fully serial, so each wait adds directly to package time.
Plan, preferred: run these driver tests in a synctest bubble, as `drain_backoff:212` already does. `assertParked` then becomes `synctest.Wait()` plus a non-blocking check of `done`, and call sites stay as they are. Try it on one fixture first, since the fixture builds real sessions.
Fallback: a completed send on the unbuffered `recheck` channel proves the drain is back in its wait (`drain_terminal:204-207` relies on this). Each such send starts another pass, so call sites would have to change, and the driver's kick would have to honor its context.
Mutation: make the drain return early after a short delay. Today's check misses it. About -20.

### 4. The two-level real-git preservation fixture is built three times (high, slow)
`retirement_preservation:816`, `:979` and `:1071` are among the slowest tests in the slice (5.3 s, 5.5 s and 2.2 s in the shared log), and all three are serial. 979 is 816 without the primary-record checks. Its only addition is `branchExists` per delegate. 1071 needs only resident children, not worktrees.
Plan: move `branchExists` into `foreignSweep`, delete 979, and give 1071 a shared-workspace child. Survivor: `TestRetirementPreservationNestedColdRestore`. Mutation: make the sweep delete an occupied lane's branch. About -35.

### 5. Retirement release ceremony is written out nine times (medium, duplicate-helpers)
NewRetirementController, AttachRoot, TryClaim, Prepare, Commit, DrainReaders: `retirement_preservation:68-92, 172-192, 230-250, 281-301, 637-652, 1005-1025, 1078-1089`, `parked_attention` (ending at 50) and `scratch_lease` (ending at 178). `retirementPrepareFixture` (`prepare:21`) already returns the first half.
`NewRetirementController(` appears 25 times in the retirement files, although `retirementEvidenceController` (`evidence:1532`) exists.
Plan: add `committedRetirement(t, root) (*RetirementController, *RetirementPreparation)` and use the existing controller helper elsewhere. Also replace the `time.Sleep(1ms)` poll at `preservation:942` with `testwait.Until`. About -150.

### 6. Retirement evidence: repeated setup blocks (medium, duplicate-helpers)
- Attention-retry setup (create delegate, wait, join emitters, read fold, one pending): `evidence:241-257, 356-372, 490-506, 569-585, 717-733`. The provider-failure half repeats at 258-268, 373-377, 507-517, 586-596. The settled-fold check repeats at 297-305, 389-396, 526-533, 639-646.
- "Hold TryClaim in preparing": 599-627, 1173-1212, 2583-2612.
- Notification source arming: 2273-2293, 2362, 2475, 2562-2581, 2799-2826.
- Hand-written blocker checks where `assertRetirementEvidenceBlocked` (1544) exists: 17 places, e.g. 284-292, 306-314, 677-690, 815-828, 864-880, 1958-1967, 2331-2348, 2933-2947, 3421-3437.

The four RefusedRearms tests (561, 1068, 1122, 2553) cover different retry owners. Keep all four.
Plan: three file-local helpers plus the existing assert. No tests removed. About -330.

### 7. Claim-first refusals should be one table (medium, duplicate-tests)
`evidence:893, 1816, 1846` (claim-first arm)`, 1908, 1932` (claim-first arm)`, 1973` each claim, call one mutator, expect a refusal (`ErrRetirementUnavailable`, or `false` from the two begin calls) and abort.
Plan: a table of (name, mutate, unchanged). Keep 924 separate because it also checks persisted metadata and events. Every mutator stays as a row. About -90.

### 8. Retirement evidence: tests of seams, and one weak blocker check (medium, over-testing)
- 1627 tests a test helper (`retirementClaimAfterFirstTurn`), not product code.
- 712 checks that the test-only `delegateAttentionArmFault` seam keeps the refused arm and schedules the paced retry. 655 already checks the same retention and retry on the production path, through a failed attention read.
- 771 checks only the predicate that `TestRetirementParkedRootAttentionDoesNotBlock` (`parked_attention:21`) covers through park, claim, release and restore.
- 849 accepts "environment or admission", so it passes for the wrong blocker, while 1895 is exact.
- 421 and 449 observe production early returns (stale generation, parked rail) through a test-only callback. They can catch real regressions, so keep them unless mutating each early return shows that another test fails too.

Plan: delete 1627. Delete 712 if skipping the arm-retry bookkeeping makes 655 fail. Drop 771. Tighten 849 to one blocker. Mutation for 771: make a parked rail count as a blocker. About -110.

### 9. `retirement_evidence` needs splitting (medium, organization)
At 3,709 lines it is over the 2,500-line guide.
Plan: after findings 6 to 8, make a pure move into attention retry, notification retry, environment and worktree, watches and questions, and cold evidence files, plus `retirement_helpers`. Add `t.Parallel()` where missing (53, 994, 1068, 1122, 1239, 1816, 1846, 3054) after checking each for shared state. 1239 took 4.8 s in the shared log and builds four real repositories one after another. Replace the hand-written 5 s and 10 s selects (1039, 1308, 1340, 1459, 1509, 2968, 3566, 3619) with `retirementAwait`. About -40.

### 10. Retirement prepare and admission clones (medium, duplicate-tests)
`retirement_prepare`: ten tests corrupt one input, expect Prepare to fail, abort, and expect the session to stay resident (45, 99, 117, 149, 197, 260, 300, 349, 375, 403).
Plan: one table with a corrupt function. Keep the event and close checks from 260 and the reopen check from 45 as shared assertions, so every row gets stronger. Replace the message match at 334 with a typed or state check.
`retirement_admission`: `TestRetirementAdmissionEnqueue` (602) repeats the enqueue row of DirectEffects (203) plus a queue-depth check. Move the check into the table. Fold 180 and 247 into it. About -200.

### 11. Goal classifier monoliths (medium, organization)
`TestGoalProgressClassifier_InterruptibleAndRespectsQueuedFollowUp` (1211) is a 936-line test with 13 unrelated subtests, and `TestBuildGoalProgressPromptStructureAndBounds` (239) is 381 lines.
Plan: promote the subtests to named tests by topic (interrupt, hook stop, notification ordering) and split the prompt test by section. Fold these groups:
- Hook trio 1461, 1558, 1644 (85 to 100 lines each) into one table. Keep the reply assertions in the rows that have them.
- In-flight deferral trio 1289, 1927, 2008 into one table over the arriving event.

`newGoalClassifierSession` (93) should accept a custom evaluator, so the hand-wired clients go away. About -280.

### 12. Goal progress breaker clones (medium, duplicate-tests)
`goal_progress:268, 332, 396` differ only in the failing tool and environment. The turn loop is identical, and the loop at 83 has the same shape. The tool-use response is written by hand each time, although `agenttest.ToolCallResponse` exists.
Plan: rows for shell launch failure, shell wait failure and delegate construction failure. Keep the `stubCalls > 0` guard. All behaviors survive as rows. About -130.

### 13. Goal gate and error blocking tested in several files (medium, duplicate-tests)
- Persistent stall blocks: `goal_gate:107`, `goal_par:35`, `classifier:805` (strongest), `dependents:671` (unique: exactly one system turn).
- `terminateGoalOnError`: `gate:204, 277`, `par:71, 96, 172`, `goal:105`.
- `goal_fix:15, 37, 66` overlap `gate:69` and `dependents:494-565`.
- `goal_persist:71` copies fields into `goal.PersistedState` by hand and then checks its own copy. Production restore is covered by `persist:126` and `par:119`.
- Compaction: `goal:473` and `:489` repeat states that 511 checks on the helper. Keep 446 and 511.
- `goal_ask:199` is 138 on a restored session. Its first kick check cannot fail, because the callback is installed on the line before. Make it a row of 138 with a restored fixture.

Plan: one error-classification table that also checks persistence, plus the named survivors. Mutations: drop the persist call, drop the terminal guard in `goalCompactionSteering`, drop `NoProgressStreak` from restore. If the last one survives, move that field check into `persist:126` first. About -260.

### 14. Goal helpers and file names (medium, organization)
Session constructors are repeated at `goal:244, 425`, `gate:18`, `par:18` and `handoff:252`, with inline copies in `goal`, `loop`, `transcript` and `race`. `seedProgressWatch` (`dependents:132`) is `seedProgressWatchState` (272) with fixed arguments. Fifteen hand-written 30 s contexts (`dependents:609, 643, 692, 800, 860, 912, 958, 994, 1024, 1106`; `classifier:725, 775, 833, 890, 925`) should be `tripwireCtx(t)`. The hold tests at `dependents:165-475` share one shape and fit a table. `goal_par` and `goal_fix` are named after review rounds.
Plan: create `goal_helpers`, fold the hold tests, move `par` and `fix` tests into `gate` and `persist`. About -230.

### 15. Drain tests: leftover one-row tables and unused helpers (medium, duplicate-helpers)
Seven one-row "shell" tables: `drain:399, 594, 672, 717, 790`, `drain_stall:124, 201`. Durable-pending event blocks are written by hand at `drain:559-586, 607-615, 635-643` although `seedOwnedDurablePending` (75) and `seedForwardedChildPending` (`stopped_delegate:1056`) exist. Running-shell setup at `drain:377-387, 408-418` and `drain_stall:212-221` repeats `seedRunningBackgroundShell` (`stopped_delegate:1090`). `requireNotificationState` (`drain:758`) and `forwardedPendingNotifyState` (`stopped_delegate:1075`) do the same job.
Plan: flatten the tables, move the seeders to `jobtree_drain_helpers`, and add one `awaitDrain`. About -190.

### 16. Stopped-delegate drain near-clones (medium, duplicate-tests)
`stopped_delegate:813` and `:870` share about 40 lines. The two-window ladder repeats at 680, 754, 783, 801 and 874, and the advance, recheck, release, assert-parked stanza about 15 times.
Plan: a table over the phase for 813 and 870 with both fence checks kept, plus `f.completeTwoWindows` and `d.step`. Move the retry-activity tests (89, 127, 167) out of the fixture code. About -130.

### 17. Copy used as an oracle (medium, weak-oracle)
- `close_warning:109-275, 346-371`: 16 failure checks on Message and Hint sentences.
- `drain_undisposed:524-545`: the whole test checks prose. 111-116, 157, 234, 624 and 681 do it in part.
- `lifecycle:89, 110, 127` ("stuck"), `599, 674, 715` ("session is closing"), `1420` ("no active turn").
- `start_reinjection:62, 65, 122, 125, 191, 238, 241`: counters parsed from a log summary.
- `retirement_prepare:334`, `lifecycle_slots_fuzz:270`, `lifecycle_tail_coverage_fuzz:69`: error strings.

Plan: check warning code, session-log action and outcome, `SteeringKindLoopDetected`, sentinel errors, and injected history. For the undisposed hint, check which remedy tools the final request offers. Where production has no structured field, stop and decide on that field instead of keeping the string. About -60.

### 18. `lifecycle` is a grab bag (medium, organization)
It holds 36 tests on queueing, close, session-end events, loop detection, images and environment joins, with 30 of the slice's `llm.NewClient()` calls.
- 24 is covered by 1256, which checks more.
- 504 is covered by 813: same adapter and close, plus events.
- 49 and 1029 share setup and can be one test with the effort check added.
- 246 and 305 share setup. Keep both oracles in one test.
- 168, 199, 385, 454 and 1552 each write their own SESSION_END count loop, though `countKind` exists (`fail_closed:60`). Make them a table of (turn outcome, close kind, expected ends).
- 137 says its own comparisons "cannot be made to fail". Keep only a literal wire check for `closed`.

Plan: move queue tests (1256-1550) to a queue file and close and session-end tests to a close file. Mutations: skip the queue drain, skip cancel on close, emit a second end. About -330.

### 19. Mutex wait "proved" with `runtime.Gosched` (medium, weak-oracle)
`lifecycle:1316` calls `runtime.Gosched()` and then checks a channel with `default`. If Enqueue stopped taking `queueEventsMu`, the test could still pass whenever the goroutine had not run yet. `awaitParkedOnAMutexIn` (`close_lock_order:105`) already solves this.
Plan: use it here. Mutation: remove the lock in Enqueue and expect failure every time. About -5.

### 20. Close-warning tests wait real time (low, slow)
`close_warning:220` sleeps `2 * budget`, and 165 spends a real close budget. `TestCloseBudgetWarningSkippedAfterSharedCutoff` (323) copies the holds in `expireCloseAndReadCloseBudgetWarning` (32).
Plan: give the helper a deadline parameter and use an elapsed deadline where the elapsed case is what is tested. About -20.

### 21. Tests that are serial for no visible reason (medium, slow)
None of these files calls `t.Parallel()`, and no test in them changes a global: `fail_closed` (17 tests), `scratch_lease` (4), `start_tools` (3), `startup_listing` (2), `restore_measurement`, `restore_export`, `start_environment`, `start_access`, `parked_attention`, `activity_report_capture_budget`. Ten of 13 `warm_counts` tests are also serial.
Must stay serial: `drain_stopped_delegate` and `drain_serve_lifecycle` (`shortenCloseCascadeBudget`), `retirement_release_race`, and `preservation:169, 1001, 1071` (`setRetirementReleaseFault`). The `testing.md` rule asks for a comment saying so.
Plan: add the calls in one PR, check helpers for hidden globals, and let the race lane confirm. `report_capture_budget` (3.2 s) could also use fewer than 200 delegates if a smaller count still hits the bound. About +35.

### 22. Activity scaffolding (low, duplicate-helpers)
The WireError unwrap appears 13 times (`activity` 11, `warm_counts` 2). The rename-to-`.held` fault appears at `activity:1190, 1389`, `warm_counts:307`, `activity_partial:191` and `delegate_tree_retirement_test.go:483`. Page-until-complete loops are at `activity:130-155, 370-395, 637-655`. `summaryRefreshPending` (`warm_counts:20`) round-trips JSON to read a field that later tests read directly. `activity_delegate_wait` rebuilds the session and recorder that `newDrainHoldFixture` builds, and repeats each frame search after waiting for it (720-740, 757-785).
Plan: `requireActivityWireError`, `blockJournal(t, path) (restore func())`, a page-walk helper, and `awaitHoldFrame` that returns the frame. No tests removed. About -190.

### 23. Turn start, queue and fail-closed folds (low, duplicate-helpers)
- `recovered_turn_start`: the claim-inherited-turn block repeats in about nine tests, and `recoveredTurnSession` (20) and `recoveredIncorporatedTurnSession` (56) share a body.
- `stop_and_queued_work`: queue, interrupt, stop setup repeats in 108, 449, 561, 592, 620 and 700. 108 and 592 can merge. 496 and 542 are two rows. 726 checks a getter after a setter, and 620 reads the same value through behavior.
- `fail_closed`: the writer swap is copied near 176, 214, 501 and 610, and the "disk full" transcript closure near 105, 232 and 334.

Plan: `stopWithQueued`, `attachTranscriptFS` and one session constructor. About -190.

### 24. Restore and reinjection setup (low, duplicate-helpers)
`start_reinjection:80, 134, 201` rebuild `restoredSessionWithResumeHook` (`resume_hooks:54`). 287 is the direct-call half of 80. The same four-line comment appears five times in `resume_hooks`. `resume_integrity:15, 42, 69` are three rows of one table.
Plan: optional metadata edits on the helper, one table, and drop 287 if its mutation is caught by 80. About -130.

### 25. Request and history text helpers (medium, missing-kit, cross-cutting)
Twelve helpers do three jobs:
- Join text: `requestText` (`resume_hooks:88`), `rttRequestText` (`resume_turn_program_fuzz:401`), `task6RequestText` (`delegate_resource_create_test.go:1929`), `sessionHistoryText` (`resume_hooks:96`), `rttHistoryText` (`resume_turn_program_fuzz:447`).
- Contains: `requestTextContains` (`goal_handoff:108`), `requestContainsText` (`communicate_test_helpers_test.go:40`), `requestsContain` (`notification_test.go:30`), `requestContainsUserMarker` (`codemode_agents_test.go:111`), `conversationRequestContains` (`conversation_provenance:148`).
- In order: `requireRequestContainsInOrder` (`resume_hooks:106`), `rttAssertRequestOrder` (`resume_turn_program_fuzz:423`).

Plan: keep `requestText`, `requestContainsText`, `requestsContain`, `requireRequestContainsInOrder` and `sessionHistoryText` in the shared test kit file. Keep the user-only and hydrating variants if they really differ. About -60.

### 26. History in comments (low, docs)
A grep for issue numbers, kata names, review rounds and `file.go:line` references matches in 20 files. Most hits: `drain_stopped_delegate` 10, `drain_terminal` 9, `stop_and_queued_work` 8, `retirement_evidence` 8, `lifecycle` 8. Line references such as `serve.go:662-673` go stale without notice.
Plan: rewrite each as the invariant while editing that file for another finding. No separate PR. About -40.

## Checked and left alone
- `goal_race` and `close_race` skip without `-race`. CI runs the agent package with `-race`, so they do run.
- `goal_live` is properly opt-in.
- Fuzz targets in `lifecycle_slots`, `resume_turn_program` and `restore_close_status` have real seeds and oracles. Their names (`FuzzLcyc_*`, `FuzzRfz*`) are opaque, which is cosmetic.
- `goal_handoff` (about line 745) has a comment saying a lossless consumer can wedge a live-only session, "reported, out of scope here". I did not verify it, so it is not listed as a defect.

## Recommended sequence
1. Oracles first: 3, 19, 17.
2. Runtime: 4, 21.
3. Coverage-label files and the production seam: 1, 2.
4. Retirement: 5, 6, 7, 8, 10, then the pure move in 9.
5. Goal: 12, 13, 14, 11.
6. Drain: 15, 16.
7. Lifecycle: 18, 20.
8. Folds: 22, 23, 24, 25. Do 26 along the way.

Estimated net: about -3,500 lines, with every removal subject to mutation proof.

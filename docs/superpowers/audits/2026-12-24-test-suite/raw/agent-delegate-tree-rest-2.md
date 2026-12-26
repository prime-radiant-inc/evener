# agent-delegate-tree-rest-2: delegate controller, subagent and fork tests

53 files, 24,392 lines, 583 top-level tests, all in `agent/`. Paths below are relative to `agent/`. Read-only audit: no test, build or benchmark was run, so every removal still needs its seeded mutation and coverage comparison in the PR.

## Reading coverage

- Read in full or nearly so: `subagent_owned_job_drain`, `subagents_branches`, `subagents_covtest`, `subagents_cov`, `subagent_manager_covtest`, `retained_apilog_covtest`, all `delegate_tree_*_covtest*`, `delegate_tree_work`, `delegate_tree_start_branches`, `delegate_tree_watch_branches`, `subagents_classify_run_end`, `subagent_policy_program_fuzz`, `subagents_fuzz`, `worktree_porcelain_cache_covtest`, `retained_output_size_acc`, `subagent_intent_report`, `subagent_tally`, `delegate_user_stop`, `delegate_tree_stop_unix`, `delegate_tree_stop_close_budget`.
- Read in large part: `delegate_tree_{stop,start,restore,retirement,steer,stop_branches,restore_branches}`, `fork`, `retained_output_read`, `subagent_teardown_unix`, `subagent_start_hook`, `subagent_model_selection`, `subagents`, `delegate_waiter_deadlock`.
- Index or grep only: `fork_at`, the two wire fixtures, the surface tests, `worktree_scripted_lane`, `worktree_porcelain_cache`, `subagent_json_excerpt`, `delegate_visibility`, `delegate_tree_restart_fuzz`, `fork_launch_prompt_first_read`, `fork_turn_sequence`.

## Inventory by group

| Group | Lines | Health |
|---|---|---|
| Delegate controller behavior (`delegate_tree_{start,stop,restore,steer,work,retirement}` and small siblings) | 7,382 | Strong scenarios with real stores. 107 tests are serial without a stated reason; reopen and reserve/commit setup is copied. |
| Delegate controller coverage-wave files (`*_branches`, `*_covtest*`) | 2,640 | Mostly single-row tests of one predicate, with constant checks and near-copies of behavior tests. |
| Subagent coverage-wave files | 1,275 | The same helpers tested up to four times. |
| Subagent behavior (`subagents`, `owned_job_drain`, `teardown_unix`, `model_selection`, `start_hook`, `intent_report`, surfaces, wire fixtures) | 9,147 | Good behavior tests. One file is over the size cap; waits and setup are hand-rolled. |
| Retained output | 1,213 | Sound; the coverage-wave file repeats the option validation. |
| Fork | 1,781 | Healthy. |
| Worktree harness and porcelain cache | 954 | Healthy; one mislabelled file. |

Thirteen files (about 4,440 lines) carry a coverage label in their name. No row in `testing-budget.json`, `scripts/coverage/*.txt` or `scripts/fuzz/*.txt` names them.

## Findings

### 1. Admission tests exercise a finish batch production never builds (high, weak-oracle)
`AdmitStartInput` (`delegate_tree_start_test.go:21`) is a test method on the production controller. It fills the failure from `inputPersistFailureBatch`, which exists only at `wrappers_for_tests_test.go:183`. Production passes `delegatePermanentStartFailure(err, "input_persist_failed")` (`delegate_create.go:291`) into `CompleteStartInput`, then `startInputFailureBatch` (`delegate_tree_start.go:903`). Three tests at `delegate_tree_start_branches_test.go:445,480,494` test the test-only batch, including its own 512-character truncation.
Fix: pass `delegatePermanentStartFailure` in the adapter, delete the batch and its three tests. Survivors: `TestDelegateControllerInputPersistFailure*` (`delegate_tree_start_test.go:379,408,452`); production truncation is covered at `delegate_runtime_branches_test.go:68`. About -75 lines.

### 2. Subagent policy helpers are tested up to four times (high, duplicate-tests)
`hasString`, `removeStrings`, `ensureRecoveryReader`, `frozenSubagentToolNames`, `localEnvPolicyName`, `restoreFrozenSkillBodies` and `subagentNeedsCommunicateNudge` have tests in `subagents_branches_test.go` (:29,:85,:119,:128,:239,:293,:330,:357) and `subagents_covtest_test.go` (:19,:33,:98,:128,:137,:327,:344). `cov_s5_subagents_helpers_test.go:34,67,96` and `subagent_policy_program_fuzz_test.go:106` repeat several, and `subagents_test.go:131,196` already hold the real behavior tests for two. The "returns copy" case in branches (:99-107) mutates the result and asserts nothing.
Fix: one table per helper in `subagents_test.go`, keeping covtest's aliasing checks and `TestS5Cov_SameEnvironment`. About -650 lines, cross-slice.

### 3. Tests of functions that exist only in test code (medium, over-testing)
`isRootOnlyJobPresenceTool` and `localEnvPolicyFromName` live at `wrappers_for_tests_test.go:77,81`. They are tested at `subagents_branches_test.go:142,304,511,519,527,535`, `subagents_covtest_test.go:353`, `cov_s5_subagents_helpers_test.go:55` and in the fuzz helper. testing.md forbids testing test-only helpers. Delete them with their tests. About -150 lines.

### 4. The hook tests launch second runs through a copy of a deleted production method (medium, weak-oracle)
`startOrSteerSubagentRun` (`subagent_start_hook_test.go:721`) is a 40-line reimplementation; its comment says main deleted the original. Tests at :290, :365 and :469 use it. The same file already drives runs through production with `delegateRuntime{owner: root}.send` (:522, :686). Move the three calls to `send` and delete the copy. About -45 lines.

### 5. Single-row controller predicate tests (medium, duplicate-tests)
`delegate_tree_stop_branches_test.go` has 38 tests, mostly one input each for `stopReceiptIntersectsMembersLocked` (:14-40), `delegateDepthLocked` (:53-87), `classifyDelegateStopAdmission` (:103-149), `stopCoversLocked` (:166-184), `deliveryIntersectsMembersLocked` (:198-224), `subtreeMembersLocked` (:237-267) and `delegateStopDone` (:321-337). `delegate_tree_watch_branches_test.go` does the same for `validateWatchReceiptLocked` (:15-95), `stopIntersectsWatchLocked` (:107-139) and `exactUnacknowledgedStableWatchSends` (:299-470). `delegate_tree_start_branches_test.go` does so at :554-623.
Fix: one table per function, every distinct row kept, moved to the topical file. About -750 lines.

### 6. Steer and work coverage files repeat behavior tests with weaker oracles (medium, duplicate-tests)
`Steer_AppendFailure` in `delegate_tree_steer_covtest_test.go` checks only `err != nil`; `delegate_tree_steer_test.go:87` covers the same failure and its state. `Steer_Success` is a subset of steer_test :23 and :114. In `delegate_tree_work_covtest_test.go`, abort-not-found overlaps `delegate_tree_work_test.go:198` and closing overlaps :136.
Fix: keep the unique refusal rows (closing, stale lease, empty job, nil cancel, unknown token, double commit, abort after commit) in one table in `delegate_tree_work_test.go`. About -170 lines.

### 7. Retained output validation is tested twice (medium, duplicate-tests)
`retained_apilog_covtest_test.go:61-91` repeats `TestReadRetainedPageValidatesEOFAndLifetimeOffsets` (`retained_output_read_test.go:67`), and :114-161 repeats `TestSearchRetainedValidatesOptionsAndBoundsWindowReads` (:572). The coverage file has the better oracle (the `jobstore` sentinels). Move the sentinels into the tables first, then delete. `TestRetainedMatchesSerializedSize` (:293) asserts `> 0` and is superseded by the parity test in `retained_output_size_acc_test.go`. Keep nil reader, read error, short read and window rows. About -200 lines.

### 8. Run classification has a second oracle for a finished refactor (medium, over-testing)
`subagents_classify_run_end_test.go:110-186` rebuilds the removed "legacy sites" logic and compares production with it. `TestClassifyRunEnd` (:28) already states the expected values. `subagents_covtest_test.go:223,253` cover the same projections a third time. Delete both; the table survives. About -130 lines.

### 9. Tests that cannot fail or only restate a constant (medium, weak-oracle)
`subagents_branches_test.go:18,412,418,428,448,455,466,473,495`; `delegate_tree_start_branches_test.go:19,411,425`; `delegate_tree_stop_branches_test.go:288,308,412,429`; `delegate_tree_watch_branches_test.go:226,235`. `:286` in the watch file is named for a root runtime and never installs one, so its body matches :277. `delegate_tree_restore_branches_test.go:404-406` holds `var _ =` lines that keep unused imports. Delete, or give the nil-safe ones a row in a table. About -200 lines.

### 10. 176 tests run serially without a stated reason (high, slow)
179 of 583 tests lack a top-level `t.Parallel()`: stop 31 of 31, start 21 of 23, restore 21 of 23, steer 17 of 18, watch_covtest2 14 of 15, teardown_unix 13 of 13, start_hook 10 of 11, work_covtest 9, steer_covtest 9, intent_report 7, work 6, user_stop 5, tally 4, waiter_deadlock 3, `subagents_test.go` 3, fork_turn_sequence 2, and one each in retirement, retained_apilog_covtest, stop_unix and close_budget. testing.md requires parallel unless process-wide state is reached. `newDelegateControllerTestHarness` (`delegate_tree_controller_test.go:760`) uses `t.TempDir` and a per-instance store, and no slice file calls Setenv or Chdir. I confirmed two real exceptions: `delegate_tree_stop_test.go:906` stores the package hook `observeDelegateStopWait`, and the close-budget test shortens a package budget and replaces `ObserveCloseStopJoinBudget`. Neither says so in a comment. A third case needs care: `subagent_teardown_unix` starts real shells.
Fix: add `t.Parallel()` file by file, checking each test's helpers for package state; comment the exceptions. About +175 lines.

### 11. Fixed 30-second guards where the shared wait exists (medium, flaky-risk)
The slice has 51 `case <-time.After(` guards, 30 of them in `subagent_owned_job_drain_test.go`. `waitForTestSignal` (`job_watch_test.go:87`) exists because a fixed 30s guard can lose to the test binary's deadline and report a goroutine dump. Local copies: `retirementAwait` (`delegate_tree_retirement_test.go:854`), `waitSubagentRun` (`subagent_intent_report_test.go:135`), `waitForChildRunComplete` (`subagent_start_hook_test.go:164`). `waitForOwnedShellFinalized` (`subagent_owned_job_drain_test.go:1611`) is a private poll loop with a 2ms sleep, which testing.md bans; use `testwait.Until`. About -190 lines.

### 12. Two fixed sleeps wait for real time (medium, flaky-risk)
`subagent_intent_report_test.go:256` sleeps 1200ms to pass the activity publish interval. `subagents_test.go:693` sleeps 50ms so the resume timestamp differs. testing.md bans fixed sleeps. Drive both from the session clock (`withClock`), then advance it. About -10 lines.

### 13. The owned-job drain file is over the size cap (medium, organization)
`subagent_owned_job_drain_test.go` is 2,724 lines against the 2,500 cap. The quiet-yield group starts at :1729 and includes a 738-line table test at :1986. Move :1729-2724 to `subagent_owned_job_quiet_yield_test.go` as a pure move, then share its repeated shell and pre-drain step literals. The comment at :1435 describes fixed code as "current (buggy)". About -120 lines after the follow-up.

### 14. Drain tests rebuild session setup by hand (medium, missing-kit)
Five `NewSession(` blocks repeat the same test config although `newSession` in `testkit_test.go` is used in the same file. About seven sites decode `TranscriptRef` and look up the child, though `delegateResult.ChildSessionID` already carries the id (the retirement tests use it). `subagent_intent_report_test.go:45` and :104 repeat both patterns. Adopt the kit and one `childOf(t, root, result)` lookup. About -150 lines.

### 15. Delegate store reopening has three helpers and nine inline copies (medium, duplicate-helpers)
Helpers: `reopenDelegateController` (`delegate_tree_restore_test.go:773`), `restartDelegateDeliveryController` (`delegate_delivery_test.go:1299`), `reopenDelegateControllerForTest` (`delegate_attention_consume_on_present_test.go:77`). Inline: `delegate_tree_start_test.go:140-237` and seven close/open/`c.store =` stanzas (stop 6, start 1), plus six in sibling files. The body of `startDelegateSuccessorGeneration` (`delegate_tree_stop_test.go:1255`) is repeated inline at :249.
Fix: keep `reopenDelegateController`, add `swapDelegateStore(t, c, path)`, put both in the controller helpers file. About -130 lines, cross-slice.

### 16. A few stop and restore scenarios are subsets of others (low, duplicate-tests)
`delegate_tree_stop_test.go:423` is a subset of `delegate_tree_restore_test.go:747`. `delegate_tree_stop_test.go:520` and :539 share the same setup and stop; :539 adds only the `PendingStopSeq` check, which should move into :520. `delegate_tree_steer_test.go:312` is a weaker subset of :411. The rescan pair (stop :443, restore :364) pins different layers; keep both. About -90 lines.

### 17. Error text used as an oracle (medium, weak-oracle)
Sites: `subagents_covtest_test.go:147,153,159,165`; `delegate_tree_start_branches_test.go:40,55`; `delegate_tree_watch_branches_test.go:490`; `delegate_tree_watch_covtest2_test.go:223`; `delegate_tree_restore_branches_test.go:370,383`; `subagent_model_selection_test.go:683`; `fork_at_test.go:253`; `worktree_scripted_failures_test.go:70,83,86`. Several nil-controller sites are duplicates and can go. The prune pair needs a typed way to tell the two listings apart, or a state assertion. `subagent_model_selection_test.go:716,719` check that model ids appear, which is data, and can stay. About -40 lines.

### 18. Useful tests hidden under coverage names (low, organization)
`subagent_manager_covtest_test.go`, `subagents_cov_test.go` and `worktree_porcelain_cache_covtest_test.go` hold real behavior (running-children checks, dispose gate, which git commands keep the listing). Fold them into `subagent_manager_test.go`, `subagents_test.go` and `worktree_porcelain_cache_test.go`. The default-limit test duplicates `subagent_manager_test.go:210`; the three closing tests become one table. Remove comments that cite old line numbers. The nil-session tests at `subagents_covtest_test.go:281-314` belong with session attention. About -110 lines.

### 19. Fork tests repeat parent-metadata edits and malformed records (low, duplicate-tests)
The load/modify/save stanza repeats at `fork_test.go:203,355,396,685,760`. Malformed-record tests at :473,:567,:588,:605,:616 share one shape. Add `editSessionMeta(t, stateDir, id, func(*schema.SessionMeta))` and one table. About -80 lines.

### 20. Scratch and lease setup repeats in the teardown tests (low, duplicate-helpers)
`subagent_teardown_unix_test.go` repeats "run `true`, read the scratch dir, register removal, check the lease" in at least four tests, and "scratch kept, lease released" in at least five. Add `mintScratch(t, env)` and `assertScratchKeptAndReleased(t, dir)` beside the file's existing helpers. About -70 lines.

## Checked and left alone

- Steering interleavings at `delegate_tree_steer_test.go:342,378,411,495` pin different orders.
- The delegate tally, user-stop and wire-fixture tests are small and distinct.
- `drainStop` in `delegate_tree_stop_testhelper_test.go` is a thin adapter over the production drain.

## Recommended sequence

1. Fix the start-input adapter and remove tests of test-only code (findings 1, 3, 4).
2. Prune the subagent coverage files together with `cov_s5_subagents_helpers_test.go` (2, 8, 9, 18).
3. Fold the delegate controller coverage files into tables in topical files (5, 6, 9, 16, 17).
4. Fold the retained-output coverage file (7).
5. Add `t.Parallel()` to what remains, one file per commit (10).
6. Split the drain file as a pure move, then adopt the wait and session kits (13, 11, 14, 12).
7. Unify store reopening, then the small fork and teardown folds (15, 19, 20).

Estimated net: about -3,200 lines. No product defect was found.

# agent-jobs-watch-transcript-1

Scope: 99 files, 41,683 lines, 835 Test/Fuzz functions in `agent/`. Every path below is under `agent/` unless it says otherwise.

## How this was read

- **Full, or all but a short stretch:** the `jobs_activity_incremental_fold`, `jobs_activity_past`, `jobs_activity_past_covtest`, `jobs_activity_cov`, `job_watch_covtest2`, `job_watch_branches`, `job_watch_cov`, `job_watch_core_config_fuzz`, `job_watch_events_output_fuzz`, `job_stop_live_watches`, `job_watch_hub`, `job_watch_hub_outage`, `_rebind`, `_transient`, `_terminal_delivery`, `job_delegate_covtest`, `job_delegate_resolve`, `job_watch_config` and `job_watch_test` files.
- **Sampled (large sections read):** `jobs_activity_branches` (to 1200, plus the trim comparison), `job_watch_events` (to 700), `job_notify` (110-420, 900-1260), `job_watch_loopguard` (to 300), `job_watch_hub_roster` (to 330), `_roster_rebind` (to 200), `job_transcript_read` and its covtest, `job_shell_seed100_fuzz`, `job_watch_timer_args`, `history_stub_mint`.
- **Function list or grep only:** the remaining files, including `job_shell`, `job_long_running_reminder`, `job_watch_breaker`, `job_watch_coalesce_receipt`, `job_notify_consume`, `jobs_activity_caps`, `_joblist`, `_delegate_creator`, `job_reconcile`, most `history_stub_*`, most `job_watch_timer_*`, `job_output_digest*`. No finding claims a defect inside a test body from this group.

Nothing was run. Timings come from the shared measurement run (`data/go/agent.test.json`) while it was still in progress on a loaded host: 146 of the slice's functions had finished, all in the serial phase. Read them as relative weights.

## Inventory

| Group | Files | Condition |
|---|---|---|
| Activity tree and folds (`jobs_activity_*`) | 8 | Strong behavior tests; heavy fixtures, repeated page walks, one file over the 2,500-line guide |
| Hub watches (`job_watch_hub*`) | 24 | Strong behavior tests; no shared fixture, 15 fake types over 7 files |
| Other watches (`job_watch_*`) | 29 | Good core; coverage-wave files and prose oracles on top |
| Notifications, reminders, stop, supervision | 8 | Good; copy assertions and repeated delivery steps |
| Shell jobs, delegates, reconcile, output digest, fixtures, other | 18 | Good fakes and fake clock in the shell tests |
| Transcript reads | 6 | Good main file; covtests are weak |
| History stubs | 6 | Healthy in the part read |

Of the untagged tests, 676 call `t.Parallel()` and 146 do not. A script looking for package-variable swaps, `Setenv`, synctest, allocation counts and stated reasons found none in 86 of those 146. Three of the 86 read or may depend on shared counters, so this is a candidate list, checked per test at PR time.

## Findings

### 1. Two activity tests build about 2,000 sessions each and dominate the serial phase (slow, high)
`jobs_activity_past_test.go:477` and `:554`. Observed 12.75 and 13.62 of the slice's 40.1 serial seconds. Each loops about `activityMaxWorkUnits` (2000, `jobs_activity.go:25`) times over `s1cov_writeJobLog` (mkdir, store open, append, close) and `SaveSessionMeta` (cross-process lock, temp file, rename). Both are serial because they swap `scanJobJournal`.
Fix: the continuation test asserts that no wide sibling is scanned and the token revision is echoed. The walk it guards against is gone, so three siblings catch its return as well as 1,999 do. The budget test does need more children than the budget; write its fixture with plain files (`writeRawSessionMeta`, `:1171`, already exists) and measure.
Survivor and mutation: the same two tests. Recompute revision by a tree walk on resume; remove the load-phase budget check. Net about -10.

### 2. Deterministic behavior tests hide behind the `evenerfuzz` tag, so `make test` never runs them (never-runs, high)
`job_watch_events_output_fuzz_test.go:22` switches over 21 fixed scenarios. `job_watch_core_config_fuzz_test.go:17` uses its input only for one letter of a job ID, and says every iteration runs all contracts. `job_shell_seed100_fuzz_test.go:21` ignores its input. `job_watch_drain_render_fuzz_test.go:20` uses one bit for ordering. `job_watch_seams_fuzz_test.go:13` ignores its input. `job_watch_timers_observe_fuzz_test.go:17` switches over 10 scenarios. The fuzz engine has nothing to explore. Several arms assert nothing: events_output cases 1, 2, 10, 13 and 14.
Fix: move arms with an assertion into ordinary tables in the topical watch and shell tests, drop arms with none, and delete rows 283, 528, 529, 531, 533 and 534 of `scripts/fuzz/fuzz-targets.txt`. Keep the real fuzzers: `FuzzWatchdelWatchOps`, both `FuzzShfz_*`, `FuzzJobRuntimeRecoveryProgram`. Take before and after coverage as DECISIONS Q2 requires. Net about -350.

### 3. `FuzzCovJobShellSeed100` re-runs 18 ordinary tests (duplicate-tests, medium)
`job_shell_seed100_fuzz_test.go:24-42` calls `TestRunShellForegroundEphemeral` and 17 others through `t.Run`. They already run in the default lane, and no input reaches them. `FuzzJobManagerErrorRecoveryProgram` (`job_manager_error_recovery_fuzz_test.go:22`) similarly calls `runAgentJobsSeed100`, a 16-step deterministic coverage script (`jobs_seed100_fuzz_test.go:24`, plus six `session_tools_jobs_seed100_*` files, 708 lines, outside this slice), on every input.
Fix: delete the 18 calls; survivors are the same-named tests in `job_shell_test.go`. Take the seed100 call out of the error-recovery fuzzer and leave its replay comparison. Net about -25 here.

### 4. Tests that cannot fail, and stale line-number comments (weak-oracle, high)
`jobs_activity_past_covtest_test.go:99` and `:501` end in `t.Logf` when the expected error does not occur; the second says "we just verify no panic". `:481` says it exercises the normal path. `:438` checks only `err == nil`. The file has 23 comment lines citing production line numbers; `job_transcript_read_covtest_test.go` has 14 and `job_delegate_covtest_test.go` 11.
Fix: make `:99` require an error. Give `:501` an attention-eligible delegate and require one, or delete it. Fold the ref-validation and corrupt-journal pairs into tables over both loaders. Keep `:261`, `:290`, `:318`. Move survivors to `jobs_activity_past_test.go`. Mutation: swallow the stat error in `loadHistoricalActivityBase`. Net about -250.

### 5. No shared hub-watch fixture (missing-kit, medium)
In `job_watch_hub*_test.go` the `appwire.ManagerView{Ref: "local:manager"...` literal appears 31 times in 10 files, `cfg.Manager = true` 41 times, `managerRecoverClient{` 11 times and the locked `base.offline =` toggle 13 times. The four outage tests (`job_watch_hub_outage_test.go:23,109,180,250`) and `job_watch_hub_transient_test.go:51` share about 35 lines of setup. `managerRejectedRebindClient` (`job_watch_hub_test.go:26-42`) and `failingRebindClient` (`_outage_test.go:164`) differ only in the error. Helpers exist but are scattered: `job_watch_hub_affordances_test.go:25-93`, `_payload_test.go:26,33`, `_resync_test.go:124`, `_setup_cancel_test.go:21`, `job_watch_hub_test.go:901,1033`.
Fix: collect them in `job_watch_hub_testhelpers_test.go` (now 9 lines). Add one recovery fixture returning root, client and watch ID, a `setOffline(bool)` method, and a rebind-error field. Net about -400.

### 6. Roster tests repeat registration and delivery (duplicate-helpers, medium)
`job_watch_hub_roster_test.go` registers with `configureHubRosterWatch(t.Context(), "local:manager", "")` 13 times and drains with the `filterDeliverableJobNotifications(root.drainJobNotifications())` triple 18 times, usually followed by a length check and settle (`:154`, `:200`, `:270`, `:313`). `rosterFrameNotification` and `rosterDeliveryFixture` (`job_watch_hub_roster_rebind_test.go:99,117`) do this already. The raw flag decode is written twice (`:47`, `:129`).
Fix: move both helpers to the hub helpers file, add `settleRosterFrame`, adopt. Assertions stay. Net about -120.

### 7. Page-walk loops are written out nine times (duplicate-helpers, medium)
`jobs_activity_past_test.go` advances a hand-written loop at `:1098, :1220, :1293, :1368, :1444, :1511, :1652, :1753, :1914`; the queue walkers at `:1652` and `:1914` are the same 25 lines. `pastActivityWalk` and `collectPastActivityPage` (`:1553-1590`) cover collection but not the walk.
Fix: one `walkActivityPages(t, stateDir, root, maxPages, perPage)` that fails on repeated tokens and overruns, plus one exactly-once assertion. Fold the 20-job size-trim test (`:1198`) into the 60-job, 3-page one (`:1345`) after moving its encoded-bytes check there. Mutation: mint a page-relative ResumeIndex. Fold the out-of-order tests (`:379,:389,:406`) into a table; keep `:428` as the false-positive guard. Net about -220.

### 8. Real-time waits (flaky-risk, medium)
`job_watch_hub_outage_test.go:250` depends on real backoff timing plus `time.Sleep(200ms)` at `:306` "with margin for a loaded runner"; observed 2.57s. `job_notify_test.go:723` sleeps 50ms to show a timer did not fire. `job_watch_hub_test.go:1223` polls every millisecond. `job_stop_live_watches_test.go:212` asks for 50ms but `minJobBlockTimeoutMS` (`session_tools_jobs.go:25`) raises it to a real second; observed 1.06s.
Fix: run them in `testing/synctest`, already used on the same session fixture at `job_watch_hub_roster_rebind_test.go:151`. The production loop uses `time.After` and `time.Now`, which synctest controls. Prove the outage test by removing the deadline-capped re-read. Net about -15.

### 9. Serial tests with no reason (slow, medium)
22 in `job_stop_live_watches_test.go`, 15 in `job_watch_coalesce_receipt_test.go`, 13 in `job_watch_hub_test.go`, 13 in the fold file, and 23 elsewhere. The stable watch fixture (`delegate_resource_watch_test.go:1360`) and its controller harness (`delegate_tree_controller_test.go:760`) use temp dirs and per-instance state; 4 tests already use them in parallel against 68 serial. `newMessagingRoot` has 96 parallel users.
Fix: add `t.Parallel()` file by file, or state the reason. The fold tests that read `activityJobDurableVisits` (`:1603`, `:1722`, `:2498`) must stay serial. CI runs the race lane. Net about +75.

### 10. Watch-clear permutations (duplicate-tests, medium)
`job_stop_live_watches_test.go` has ten clear tests (`:233, :262, :322, :408, :427, :446, :583, :677, :768, :795`) that differ in topology, actor and verdict. `:238` and `:271` hand-build the session `runtimeSessionFor` (`:362`) returns. The dlg_a/dlg_b topology is copied three times (`:749, :768, :795`).
Fix: one end-to-end table of topology, actor, receiver and allowed. Every topology stays a row; the authority matrix at `:468` stays as the unit test. Mutation: allow siblings in `watchClearAuthority`; pick any anchoring delegate. Net about -140.

### 11. Coverage-wave watch files (over-testing, medium)
`job_watch_covtest2_test.go` (723 lines, all `TestCov*`), `job_watch_cov_test.go` (241), `job_watch_branches_test.go` (668), `job_delegate_covtest_test.go` (150). Many set a private field and read it back (covtest2 `:77`, `:592`, `:707`). `TestErrWatchTargetNotFound` (branches `:658`) asserts a constant's text; `:668` keeps an unused import alive. The matching and non-matching cases of `job_watch_cov_test.go:185` make the same assertion.
Fix: follow DECISIONS Q2. Move real behavior to topical files: covtest2 `:238, :283, :333, :388, :642, :680`; cov `:15, :66`. Fold `job_delegate_resolve_test.go`'s six tests into one table. Delete the rest only with a named survivor and mutation each. Net about -900.

### 12. Watch validation is tested at two levels (duplicate-tests, medium)
`TestValidateWatchEventArgs` (`job_watch_branches_test.go:327`, 13 subtests) repeats at the private helper what `job_watch_config_test.go:166, :304, :552, :618, :725` proves through `configureWatch` with `watchCount() == 0`. `:409` repeats config `:595`. In the config file, 12 one-shot rejection tests (233 lines) share one shape.
Fix: one rejection table through `configureWatch`. Carry over the rows unique to branches: ok, error and empty status accepted, and event_filter on job.notification. Mutation: drop each validation branch and see its row fail. Net about -230.

### 13. Tests match human-readable copy (weak-oracle, medium)
88 lines in the slice match `err.Error()` text, 33 of them in `job_watch_config_test.go`, 15 in branches, 8 in timer_args. Message copy is pinned at `job_watch_branches_test.go:42-108` and `job_notify_test.go:287` (three full sentences), `:986`, `:1032`. `docs/developing-evener/testing.md` forbids this.
Fix: assert the stable prefixes (`target_not_found:`, `target_terminal:`, `invalid_request:`) and side effects. For notifications assert attributes, refs and tool arguments. Where a rule has no code, assert rejection plus no state change rather than adding one. Do it with 12. Net about -60.

### 14. Activity fold file: size, copied setup, review labels (organization, medium)
`jobs_activity_incremental_fold_test.go` is 3,120 lines: historical cache (90-436), live fold (440-2940), benchmark (2945-3120). The job-store guard and session setup appear 20 times; the scan swap 12 times although `spyLiveActivityScans` (`:448`) exists; first-line truncation at `:1038, :1253, :2039, :2131`. Comments carry review labels ("pins H1" `:2456`, "medium 2" `:2511`, "Medium 4" `:2572`, "pins M5" `:2722`, "pins M3" `:2770`, "Jesse's ruling" `:29`). One test's doc comment is stranded above another (`:2442-2456`).
Fix: split along those boundaries with `scripts/ops/test-inventory.sh` as the no-loss check, add `newLiveFoldSession` and `truncateToFirstLine`, and rewrite comments as invariants. Fold `:2676`, `:2733`, `:2781` into a rewrite table with generation 0 and 7 as separate rows. Net about -350.

### 15. The paging-epoch test never checks the epoch (weak-oracle, medium)
`jobs_activity_incremental_fold_test.go:2591` says a verification read at an unchanged boundary must not advance the epoch. It does no such read; it compares the internal `pagingSum` and repeats a row count. Its `vouched` argument is always true. In `:2824` the final trusted reads check only the error. In `:2020` the boundary assertion is skipped when no scan happened.
Fix: do the unvouched read and compare the returned epoch; assert the trusted read's result; require one scan in `:2020`. Mutation: read the contribution after `ApplyJob`. Net about +10.

### 16. Transcript lookup covtests accept any error (weak-oracle, medium)
`job_transcript_read_covtest_test.go:312, :343, :369, :403` define four reader types and copy the serial seam swap, then assert only `err == nil` fails. They cannot tell which guard refused. `localJobDirReader` (`job_transcript_read_test.go:357`) is a fifth reader.
Fix: one table with a scripted `func(int) ([]fs.DirEntry, error)` reader, asserting the injected error with `errors.Is` where there is one, and read counts otherwise. Mutation: remove each guard in turn. Net about -75.

### 17. Coverage-label helper and hand-built job events (duplicate-helpers, medium, cross-cutting)
`s1cov_writeJobLog` (`cov_s1_job_log_helpers_test.go:15`) has 63 calls in this slice, 48 in the past file. The started-shell event is spelled out 54 times there and 28 in the fold file; 283 `EventJobStarted` literals in the package.
Fix: rename to `writeJobLog`, move it to `jobs_activity_helpers_test.go`, add `shellStarted(owner, id, at)`. Adopt in the activity files with 7 and 14. The other owner should move the four `TestS1Cov_*` tests. Net about -180.

### 18. Smaller duplicates (duplicate-tests, low)
- `job_watch_hub_test.go:1090` (one failed append) is contained by `:1309` (six), except that `:1090` uses the default retry delay. Make a {1, 6} table with the default delay on the first row. Keep `:1141` and `:1257`.
- `job_notify_test.go:1171` and `:1196` deliver the same "all done" output; merge them. Thirteen sites repeat write, process, read text; add one helper.
- `appendPendingJobNotificationRecord` (`:313`) is close to `...WithProvenance` (`:356`); let one call the other.
Net about -130.

## Left alone on purpose

- The two deadline tests in `job_watch_test.go:113,151` guard helpers used across the package.
- `TestTrimActivityTreeToFit_SkippedMeasurementsLandOnTheSamePage` (1.48s) compares two algorithms and earns its cost.
- `TestHubCompletionFromRecordedRootReplies` (2.72s) has six distinct cases. Its cost was not explained by reading; profile before touching.
- Output-offset tests in `job_watch_events_test.go` look alike but pin the threaded offset, the real append path and the regression guard separately.
- A `notified = append(...)` capture helper: 44 sites, one line saved each.

No product defect was found.

## Sequence

1. Finding 1, alone.
2. Findings 4, 15 and 16: repair oracles before deleting anything.
3. Findings 2 and 3 together, with the coverage report and target rows.
4. Finding 5, then 6, then 8 and 9 on the new fixtures.
5. Finding 17, then 7, then the split in 14.
6. Findings 12 and 13, then the wave pruning in 11.
7. Findings 10 and 18 whenever convenient.

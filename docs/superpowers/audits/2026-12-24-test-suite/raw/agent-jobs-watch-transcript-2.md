# agent jobs, watch, transcript, retirement (slice agent-jobs-watch-transcript-2)

86 files, 40,669 lines, 755 `Test` functions, 18 `Fuzz` targets, all in `agent/`. Paths below are relative to `agent/` unless they start elsewhere.

Nothing was run: no tests, builds, benchmarks or mutations. Line deltas are estimates. Every removal below still needs its seeded-mutation proof and equal `go test -cover` at PR time. The shared timing run had results for only 10 of this slice's 773 test and fuzz names when this was written, so no finding rests on measured time.

## What was read

- Closely: `transcript_tools_test.go` (all but about 1972-2560), `transcript_lookup_test.go`, every `*cov*` and `*seed100*` file, `jobs_test.go` (most), `jobs_testhelpers_test.go`, `jobs_panel_test.go`, `jobs_panel_page_test.go`, `transcript_read_tools_exact_fuzz_test.go`, `watch_projection_lock_scope_test.go`, `watch_status_descendant_test.go`, `transcript_only_{model_history,render,attention}_test.go`.
- Sampled (function index plus selected bodies): `transcript_test.go`, `transcript_render_test.go`, `transcript_render_job_test.go`, `transcript_range_user_test.go`, `jobs_panel_owner_authoritative_test.go`, `retirement_test.go`, `retirement_timer_test.go`, `watch_status_projection_test.go`, `watch_status_descendant_row_test.go`, `watch_batch_seam_test.go`, `watch_next_fire_test.go`, `transcript_authorship_test.go`, `transcript_only_{public,writes}_test.go`, `jobs_output_visible_test.go`, `transcript_range_fuzz_test.go`, the four watch program fuzz files, `transcript_render_fuzz_test.go`, `transcript_render_lookup_exact_fuzz_test.go`, `lifecycle_seqfuzz_test.go`, `lifecycle_covfuzz_test.go`.
- Function index only, bodies not reviewed: the rest, including `retirement_attempt`, the three `retirement_manual_*` files, `watch_delivery`, `watch_progress_coalesce`, `watch_live_cap`, `watch_teardown_persist_failure`, `watch_observer_fuzz`, `watch_seqfuzz`, `transcript_structured_gen`, `transcript_identity`, `jobs_activity*`, `jobs_nested_recovery`, `jobs_output_*_align`, `lifecycle_ops`, the benchmarks. No finding here should be read as clearing them.

## Inventory

| Group | Main files (lines) | State |
|---|---|---|
| Transcript find and project names | transcript_tools (4,669) | 61 `ProjectName` tests are 57% of the file, each hand-building buckets and git repos. |
| Transcript lookup | transcript_lookup (2,197), lookup_covtest (301) | Good security intent, cloned fixtures, some misleading names. |
| Transcript writer, reader, expansion | transcript_test (3,830) | About 1,050 lines test an unreachable API-log reader; writer tests repeat `agent/transcript`. |
| Transcript render | render (2,702), render_job (901), range_user (562), render_budget (274) | Strong structural tests mixed with wording checks. |
| Transcript-only entries | 7 `transcript_only_*` files (34-330 each) | Sound; very small files, mostly serial. |
| Jobs core | jobs_test (1,532), jobs_cov, jobs_covtest2, jobs_pure_covtest | Core file sound. Coverage files repeat it and test helpers that exist only in tests. |
| Jobs panel | owner_authoritative (1,510), panel (401), page (187), three covtests (350) | Strong assertions, verbose event literals, repeated cases. |
| seed100 scripts | 6 files, 1,066 lines, no `Test` functions | Mostly discarded calls run once per fuzz input. |
| Watch | status_projection, delivery, batch_seam, next_fire and others | What was read is good; a few comparisons restate the implementation. |
| Watch program fuzz | restore_clear_history (789), config_validation (748), attach_terminal (220), pending_frame (199) | Largely fixed scenarios that only run in the fuzz lane. |
| Retirement | 6 files (2,913) | Good clock harness; repeated setup and wall-clock absence windows. |
| Lifecycle | lifecycle_seqfuzz (1,193), covfuzz (98), ops (187) | Real shared oracle. Keep. |

## Findings

### 1. Unreachable API-log transcript reader is kept alive by tests (dead-code, high, cross-cutting)
`execReadTranscript` (`session_tools_transcript.go:349`) rejects `source`, `attempt_id`, `body` and `max_bytes`, then is the only production caller of `execReadSessionTranscript` (`:399`). The `apiLogSource` branch at `:851-871` therefore cannot run. That leaves almost all of `apilog_read.go` (782 lines) without a production path. Tests reach it by calling the inner function: `transcript_test.go:1986-3125`, plus `transcript_lookup_test.go:948, 997, 1159, 1759`.
**Plan:** delete the branch, its argument parsing and the reader. Move `apiLogBodyContinuation` and `defaultExpansionBytes`, which have other users. Keep `executeReadSessionTranscript` (`transcript_test.go:2037`), used by the expansion tests. Keep the placeholder handling for old transcripts. `TestReadTranscriptPublicSurfaceOmitsLegacyReaderAndPrivateOptions` (`transcript_tools_test.go`) stays as the guard. Also delete `apilog_read_covtest_test.go`, `apilog_envelope_size_test.go`, `apilog_page_bench_test.go` (668 lines, another slice). Jesse should confirm the removal. About -2,600.

### 2. Tests assert on functions that exist only in test files (weak-oracle, high, cross-cutting)
`test_only_helpers_test.go` (400 lines) and `wrappers_for_tests_test.go` hold helpers no production code calls, attached to production types. testing.md forbids testing them. In this slice:
- `noteJobActivity`: `jobs_cov_test.go:15`, `jobs_pure_covtest_test.go:160`
- `readOutputHead`, `outputDropped`, `headOutput`: `jobs_cov_test.go:55, 105, 129, 223`
- `abandonRunningJob`: `jobs_cov_test.go:264`
- `createJobOutputForID`: `jobs_test.go:302`, `jobs_covtest2_test.go:163, 192`
- `liveWorkHandles`: `watch_pure_covtest_test.go:592`
- `aggregateWatchStatuses`: all of `watch_status_descendant_test.go`
- `grepOutput`: parts of `jobs_test.go:629, 685` and `jobs_output_visible_test.go:46`

The cost is real: production reads job heads through `readOutputFromHead` (`jobs.go:1417`, used at `job_notify.go:164`), and no test calls it by name. The symlink and grown-file refusals are asserted on the test-only `readOutputHead` instead.
**Plan:** point the head tests at `readOutputFromHead`; point the descendant tests at `LiveWatchRowsForSessions`; delete the rest with their helpers once other users are gone. About -330.

### 3. `createShell` is a test-only copy of the shell start path (weak-oracle, high, cross-cutting)
`jobs_testhelpers_test.go:16` reimplements `newDelayedShell` plus `commitDelayedShell` (`job_shell.go:534, 668`), and 54 test files use it. It has already drifted: it registers the run after the durable append, skips the delegate receipt and owner evidence, and does not return `errDelayedShellStartForwardTerminalFailed`. Failure tests that go through it prove only the copy: `jobs_test.go:227` (first two subtests), `jobs_test.go:286`, `cov_s1_createshell_test.go`, `job_manager_error_recovery_fuzz_test.go:200`.
**Plan:** make `createShell` call `newDelayedShell` then `commitDelayedShell`, discarding on failure as production does. The two duplicate subtests and the `cov_s1` file then fold into the delayed-shell subtests. About -100.

### 4. 61 project-name tests hand-build the same world (missing-kit, high)
`transcript_tools_test.go` has 2,686 lines of `TestFind_ProjectName_*`, with 64 `newNamedCheckout` calls (each a real `git init` and commit), 79 `SaveSessionMeta` calls and 36 `t.Setenv` calls that force serial runs. `projectNameResolver.stateRootCache` (`session_tools_find.go:2209`) already lets a fixture supply roots without the environment. `TestFind_ProjectName_FallbacksAndOrdinaryDirectories` (`:489`) is one 340-line function with 20 numbered cases that stops at the first failure.
**Plan:** move the cluster to its own file with one small fixture; table-fold; use a bare `.git` directory where history does not matter; keep one test through the real environment. About -1,100.

### 5. Exact repeats inside the project-name cluster (duplicate-tests, medium)
- `RowAnswersIndependentOfOrder` (`:2959`) is a subset of `CacheKeyedByEligibility` (`:1264`).
- `LegacyBucketOriginOnlyNeedsMatchingProjectID` (`:3167`) repeats the first assertion of `LegacyBucketKeepsOriginOnlySiblingFallback` (`:3077`).
- `MovedParentCheckout...` (`:4545`, `:4584`) are two rows of one table.
- Second halves at `:1065-1075` and `:3685-3691` repeat the assertion above them.

**Survivors:** the named supersets. Mutation: drop `needProjectID` from the sibling evidence key. About -150.

### 6. Lookup tests are entry point by layout clones (duplicate-tests, medium)
`transcript_lookup_test.go` builds a symlinked `evener/` at 7 sites, a symlinked `sessions/` at 5 and a symlinked bucket at 3. `:1414` and `:1851` have the same fixture, call and assertion. `:707` is a subset of `:843`; `:476` equals `:509`; `:737`, `:771`, `:805` are one table over format.
**Plan:** entry-point by layout tables with small layout helpers. Keep each entry point as a row. About -550.

### 7. Lookup assertions that cannot fail, and names that say the opposite (weak-oracle, medium)
"Absent" is checked as `ref, ok := ...; ok && ref == ""`, so a wrong non-empty ref passes. `:560` and `:628` wrap assertions in `if ref != ""`, which never runs today. `:1518` and `:1691` end in `ReturnsTrue` and assert false; `:1465`, `:1089`, `:1125` also name the opposite of what they assert. There are 19 `strings.Contains(err.Error(), ...)` checks although `errSymlinkedLayoutPrefix` is already matched with `errors.Is` at `:1401`.
**Plan:** assert absence outright, rename, use sentinels. About -20.

### 8. `transcript_lookup_covtest_test.go` mostly repeats the lookup file (duplicate-tests, medium)
21 tests with stale source line numbers. `:12, :64, :81, :92, :102, :113` repeat cases in `transcript_lookup_test.go`. Unique arms to keep: invalid session and project IDs, bad ref, glob error, malformed glob root, non-directory filter, `parentBucketAndID` arms.
**Plan:** two tables in the main file, delete this one. About -200.

### 9. Writer tests repeat the `agent/transcript` package (duplicate-tests, medium, cross-cutting)
`transcript_test.go:56-435, 650-816, 1628-1767` cover header, append, sequence, close, nil safety, concurrency and reopen. Matching tests: `transcript/format_v2_test.go:18`, `record_test.go:24`, `shared_file_test.go:158`, `header_only_reopen_test.go:13`, and `cov_s4_transcript_fault_test.go:527, 562, 700, 776`.
**Plan:** move nested-directory creation and append-after-header-only into the owning package, delete the rest. The `cov_s4` tests are the survivors, so that file must not be pruned as a coverage file first. About -600.

### 10. seed100 scripts discard most results and slow a real fuzz target (over-testing, medium, cross-cutting)
The six files (1,066 lines) contain 135 discarded calls. `FuzzJobManagerErrorRecoveryProgram` runs all the fixed scripts on every input, and only two of them see any fuzz input. A prior audit kept them because the coverage exists only in the fuzz lane. That argues for moving asserted cases to ordinary tests; calls that check nothing catch nothing.
**Plan:** move asserted cases to untagged tables where not already covered, delete the rest, keep the target. Coordinate with the slices owning the other seed100 files. About -750.

### 11. Coverage-labelled jobs and watch files (organization, medium)
Eight files, 2,745 lines excluding the lookup covtest: `jobs_cov`, `jobs_covtest2`, `jobs_pure_covtest`, `jobs_panel_covtest`, `covtest2`, `covtest3`, `watch_pure_covtest`, `transcript_render_covtest`. Repeats confirmed by reading both sides:
- arm-pending: `jobs_covtest2_test.go:339` vs `jobs_test.go:1360, 1421`
- record total: `jobs_covtest2_test.go:438` vs `jobs_cov_test.go:286`
- structured result: `jobs_covtest2_test.go:206` vs `jobs_cov_test.go:247`
- output page live, stored, missing: `jobs_cov_test.go:164, 187, 212` vs `jobs_test.go:470, 551`
- unknown turn kind: `transcript_render_covtest_test.go:55` vs `transcript_render_test.go:699`

`watch_pure_covtest_test.go` mixes watch, jobs, subagent and session topics.
**Plan:** prune repeats, move real behavior to topic files, delete the labelled names and any matching registry rows in the same PR. About -900 beyond findings 2 and 17.

### 12. Deterministic scenarios that only run in the fuzz lane (never-runs, medium)
`FuzzTranscriptReadToolsExactCoverage` ignores its input (`transcript_read_tools_exact_fuzz_test.go:20`). `rleLookupEdges` takes no input. The config-validation program uses input for note text in four places across 748 lines; attach-terminal uses it to pick one of four words. These checks are asserted and useful, but `make test` never compiles them.
**Plan:** move asserted fixed scenarios to untagged table tests, dropping what `transcript_lookup_test.go` and `TestToolInputSummary` already cover; keep fuzz targets only where input drives behavior; remove matching rows in `scripts/fuzz/fuzz-targets.txt` (83-85, 300-301). About -700.

### 13. Twenty byte-cursor readers in package `agent` (duplicate-helpers, medium, cross-cutting)
Six are in this slice, for example `watch_restore_clear_history_program_fuzz_test.go:42`, `watch_config_validation_program_fuzz_test.go:49`, `watch_attach_terminal_program_fuzz_test.go:45`, `watch_pending_frame_program_fuzz_test.go:54`, `watch_observer_fuzz_test.go:47`, `lifecycle_covfuzz_test.go:41`.
**Plan:** one package reader with `next`, `intn`, `bool`, `pick`. The restore program wraps around instead of returning zero at the end; preserve that or accept a changed corpus meaning. About -200.

### 14. Watch projection tests that restate the implementation (weak-oracle, low)
`watch_status_projection_test.go:560` compares `liveWatchSummaries()` with the exact expression that is its body (`watch_projection.go:326`). `:496`, and `watch_projection_lock_scope_test.go:97, 186, 218` do the same in part. Only their row counts and ordering checks can catch a formatter bug.
**Plan:** keep the lock and private-copy checks as one table; assert concrete rows. About -110.

### 15. Production functions called only by tests (dead-code, medium)
No production caller for `jobManager.liveWatchStatuses` (`watch_projection.go:353`), `grepOutputFile` (`jobs.go:2491`), `feedJobOutput` (`watch_fire.go:559`), `drainJobTree` (`session_jobtree_drain.go:1272`), `delegateContextEntries` (`delegate_fork_context.go:79`) and `watchKeyForConfigLocked` (`watch_clear.go:224`). `finalizeWithRunMode` (`jobs.go:1861`) takes `armNotification`, which production always passes as true; the false path is tested at `jobs_covtest2_test.go:20, 59, 83`.
**Plan:** point tests at the function production uses, delete these, drop the parameter. About -230.

### 16. Render tests match wording where structure is available (weak-oracle, medium)
`transcript_render_test.go` has 157 `strings.Contains` calls and `transcript_render_job_test.go` 47. Pure copy checks include `:70`, `:77` and the "lines elided" and "Tool results without a shown call" phrases. `transcript_range_user_test.go:541-561` already parses headings and recovery addresses.
**Plan:** delete copy-only subtests, use those parsers for turn structure, keep checks on user data, refs and enum tokens. About -150.

### 17. Jobs panel fixtures and repeats (missing-kit, medium)
`openJobJournal` and `appendJobEvent` (`jobs_panel_owner_authoritative_test.go:21, 33`) and `newSavedPageJob` (`jobs_panel_page_test.go:135`) exist, yet `jobs_panel_test.go:72, 125, 164, 257, 294` and `jobs_panel_covtest2_test.go:18, 58, 98, 136` build journals by hand. The owner file spells out 41 event literals in 199 lines. Repeats: `jobs_panel_covtest_test.go:55` vs `jobs_panel_test.go:194`; `:66` vs `:59`; missing file `jobs_panel_covtest2_test.go:98` vs `jobs_panel_test.go:164`.
**Plan:** adopt the existing helpers, add start and finish event builders in the owner file, fold repeats. About -330.

### 18. Paired finalize tests and a wall-clock bound in `jobs_test.go` (duplicate-tests, low)
`:1158` and `:1263` share about 60 lines and differ only in whether the held append fails. `:1509` checks elapsed real time under 6 seconds although `closeGrace` is a field and the manager has a clock.
**Plan:** one two-row table; drive the close deadline with the fake clock. About -85.

### 19. Retirement timer setup and absence windows (slow, low)
`retirement_timer_test.go` repeats controller, run, root and attach setup in most tests, and has 13 fixed absence windows (100 or 200 ms). Several precede an `awaitArm` that already orders the stale tick (`:651-654`).
**Plan:** one attached-harness constructor; drop windows where a later acknowledgment proves the same thing. Windows with no later acknowledgment stay. About -80.

### 20. Oversized and undersized files (organization, medium)
Three files exceed the 2,500-line guide: `transcript_tools` (4,669), `transcript_test` (3,830), `transcript_render` (2,702). Seven `transcript_only_*` files are 34 to 330 lines, and the jobs panel has eight files.
**Plan:** after the removals, split by topic as pure moves, as already ruled. Merge the small `transcript_only_*` files into public-view and history files. About 0.

### 21. Review history in comments (docs, low)
Examples: `transcript_lookup_test.go:503, 1965-1975, 2017-2025`; `transcript_tools_test.go:1758, 2788, 2844, 3252, 3320, 3383`; `watch_batch_seam_test.go` ("roborev on head 68a473c"); `jobs_panel_owner_authoritative_test.go:192` ("round-two medium").
**Plan:** restate the invariant while each file is open. About -60.

### 22. Sequence fuzz over a three-boolean function (over-testing, low)
`jobs_fc2_seqfuzz_test.go:36` (112 lines, skipped by default) tests `keepIncomingDescendantRow`, whose cases `watch_pure_covtest_test.go:736` already enumerates. It never calls `collectDescendantJobs`.
**Plan:** delete it with its registry row; keep the table. About -112.

### 23. Expansion tests repeat transcript setup (duplicate-helpers, low)
`transcript_test.go:3197, 3282, 3335` each create the directory, write one turn, save metadata, execute, and decode the same envelope. `transcript_tools_test.go` also carries near-identical envelope decoders at about `:350-400` and `:2190-2230`.
**Plan:** one `writeOneTurnTranscript` and one decode helper used by these and the other expansion tests. About -90.

## Recommended sequence

1. Finding 3, then 2: tests stop asserting on test copies before anything else is pruned against them.
2. Finding 1, after Jesse confirms the reader goes. It removes the most lines and shrinks two of the three oversized files.
3. Finding 15.
4. Finding 9, moving the two unique cases first.
5. Findings 5 and 4.
6. Findings 6, 7, 8.
7. Findings 17 and 11.
8. Findings 10, 12, 13, 22, coordinated with other fuzz owners.
9. Findings 14, 16, 18, 19, 23.
10. Finding 20 as pure moves; finding 21 rides with each file.

No product bug was found. The nearest is an untested path: production head reads (finding 2).

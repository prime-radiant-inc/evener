# agent session: dod, model, memory, compaction, frontier (slice 1)

Slice: 48 files, 26,763 lines, all in `agent/`. Paths below are relative to `agent/`. Short names: DOD = `session_dod_definition_test.go`, MODEL = `session_model_test.go`, MEM = `session_memory_test.go`, REFRESH = `session_memory_refresh_test.go`, QUEUE = `session_model_switch_queue_test.go`, IMAGES = `session_model_switch_images_test.go`, WITHHELD = `session_compaction_withheld_marker_test.go`, ALLOC = `session_model_call_alloc_test.go`.

## What was read

- Read in full: DOD, MODEL, MEM, REFRESH, QUEUE, IMAGES, WITHHELD, ALLOC, both small dod files, the namer hook, covtest and program-fuzz files, phase8, unhealthy, availability, the tail-coverage and round-contract fuzz files, compaction lifecycle fuzz, retained, partner-carry and ask, frontier (except the wire file, below), request phases, change events, history projection, round config, unknown window, fallback source, env, build bench.
- Partly read: `session_model_stream_fuzz_test.go`, `session_model_authored_frames_test.go`, `session_frontier_wire_test.go`, `session_memory_writes_test.go`, `session_model_switch_marker_test.go`, `session_compaction_redisclosure_test.go`, `session_memory_preservation_test.go`, `session_memory_search_paths_test.go`.
- Counted only: `session_memory_continuation_test.go`, `session_compaction_replay_transcript_test.go`. No finding rests on them.

Nothing was run: no tests, builds, benchmarks or mutations. Line deltas are estimates. Every removal still needs its seeded-mutation proof at PR time (`dev test-redundancy unique|pairs|mutate|proof`), and every split needs `scripts/ops/test-inventory.sh`. Timings come from the shared measurement run, which was still in progress and had results for only 32 of this slice's 434 tests.

## Inventory

| Topic | Files | State |
|---|---|---|
| Session loop, limits, events, provider errors | DOD, dod_test, dod_endturn, MODEL | Real behavior, worst organization in the slice. Setup pasted, several subset tests. |
| Memory | MEM, REFRESH, writes, preservation, search_paths, continuation | Strong behavior through real tools. Oversized file, serial git fixtures, a few vacuous escapes. |
| Model switch | QUEUE, IMAGES, marker, change_events, availability | QUEUE and IMAGES pin real races and leaks well. Repeated fixtures. |
| Model call | phase8, unhealthy, unknown_window, fallback_source, history_projection, round_config, alloc, bench | Good. Sprint name on one file, meta-tests in ALLOC. |
| Compaction | WITHHELD, retained, redisclosure, replay, partner_carry, ask | Strong contracts. One fixture pasted five times, two tests that always wait out a timer. |
| Execution frontier | eight `session_frontier_*` files | Healthiest part. Deterministic barriers, typed checks, tables. |
| Namer | hook, covtest, program_fuzz | hook is good. covtest is a coverage-wave file. |
| Fuzz | stream, lifecycle, namer program, round contract, tail coverage | First three have real oracles. The last two are coverage drivers. |

Reproducible counts: 80 inline `context.WithTimeout(context.Background(), 30*time.Second)` calls and 41 literal `Kind: llm.ContentToolCall` parts in the slice, against existing `tripwireCtx` and `agenttest.ToolCallResponse`.

No product defect was found.

## Findings

### 1. Three files exceed the size guide and mix unrelated topics (high, organization, 0)
DOD (3,184 lines, 67 tests), MODEL (2,845, 52 tests), MEM (3,630, 54 tests) are over the ~2,500-line guide. "dod definition" is a process label. DOD:3019, 3036, 3078 carry "GAP-2.x" and `session_dod_endturn_test.go` carries "WS2b/WS2c". `session_dod_test.go` has no tests, only fakes.
Plan, after the folds below: pure moves. DOD to limits, interrupts, provider errors, tool results, shell timeout, subagents. MODEL to meta flush, pause turn, in-flight boundary, stream retry, provider-error cause. MEM to context projection, root recovery, delegates, binding and resume, tool authority. Shared MEM helpers (`memorySeedPage` 1331, `memoryGitFixture` 1379, `memoryExec` 2391, `memoryCallResponse` 1263) go to `session_memory_helpers_test.go` because REFRESH and writes use them.

### 2. Seven tests cover three limit contracts (high, duplicate-tests, -165)
- Round limit: DOD:3020 repeats DOD:75 (two rounds, typed exhaustion, last text).
- Turn limit: DOD:3079 is a strict subset of DOD:339. DOD:3037 (MaxTurns 2, third input refused) is covered by DOD:1850. `session_dod_endturn_test.go:59` adds only `State() == SessionIdle`.
Plan: delete the four; add the idle assertion to 339. Survivors: DOD:75, 94, 339, 1850. Mutations: `>=` to `>` in the turn check (1850), drop partial output (75), skip the idle transition (339 after its new assertion).

### 3. Vacuous or prose read-before-write tests (high, weak-oracle, -120)
DOD:2479 and 2553 loop over write_file end events and assert the word "WARNING" is absent. Neither requires a write_file event, so both pass if the write never runs or if the wording changes. DOD:2415 matches "WARNING" and "not been read".
Plan: one three-row table that requires exactly one successful write_file end event, checks the file bytes, and compares with the structured guard `s.fileReadGuard(env).ReadBeforeWriteWarning(path)` already used at MEM:2872-2884.

### 4. `TestProcessInput_ToolChoiceIsNeverForced` cannot fail if no request is sent (medium, weak-oracle, 0)
DOD:1681 asserts inside the adapter closure and discards ProcessInput's error at its last line. Plan: check the error and assert on `f.Requests()` after the turn.

### 5. Image-orphan switch tests recompute the count instead of reading the marker (high, weak-oracle, -45)
IMAGES:190 and 222 call `SetModel`, then call `orphanedToolResultMediaCount` themselves. The production use at `session.go:2928` is never observed: replacing it with 0 leaves both green. The arithmetic is already tabled at IMAGES:135-164 and the text at 169. `lastMarkerTurn` is used by no test in IMAGES.
Plan: replace the two with one table that compares `lastMarkerTurn(t, sess)` text with `buildModelSwitchMarkerText` for the expected count (1 and 0). Mutation: pass 0 at `session.go:2928`.

### 6. Two fold-window tests wait out a two-second timer on correct code (medium, slow, +15)
WITHHELD:571 and 714 park the fold in `beforeFoldTranscriptCommit` until a release or `time.After(2 * time.Second)`. The fold holds `attentionMu` at that point, and correct code makes the request take that lock (`session_model_call.go:288`, `delegate_tree_steer.go:491-494`). The release depends on the request progressing, so by reading, the timer is the only exit. The comment at 573 says so ("the timeout ends the park for both"); the comment at 710-713 says the release takes milliseconds. The shared run had not reached these tests, so there is no measured time.
Plan: signal from a test hook just before each `attentionMu.Lock()`, then keep only a short grace period after the signal. The grace is still needed: a snapshot that skips the lock must have time to land inside the window. A short grace can miss a broken build under load but cannot fail a correct one. Prove red with the lock removed in each path. Both tests are parallel, so the gain is per-test time and not necessarily wall time.

### 7. The withheld-fold fixture is pasted five times (medium, duplicate-helpers, -95)
WITHHELD tests at 91, 245, 333, 435 and 945 each close the transcript, wrap `foldTailFaultFS`, reopen with `OpenWriterForSessionWithFS`, set `SyncInterval = time.Hour` (117, 279, 365, 464, 976) and attach. The one-shot `fs.arm(2)` hook appears at 149, 288, 372 and 473. The "no marker was published" loop appears at 168, 299, 484, 1002 and 1022.
Plan: local `installFoldTailFault(t, s)` and `requireWithheldFold(t, s, fs, dir)`. `installFrontierTestWriter` (`session_frontier_producers_test.go:114`) is the existing model.

### 8. Two retained-note tests are the same scenario (medium, duplicate-tests, -30)
`session_compaction_retained_test.go:18` (`NoteOrder`) and `:209` (`NoteOrdering`) both record 20 inputs, pin a note, compact, and compare the retained order. 209 also restores for real and checks the provider request. 18 compares every retained turn kind; 209 filters to input and steering.
Plan: use `retainedTailTexts` in 209 and delete 18. Mutation: reorder the retained tail during replay. 209 and 299 also lack `t.Parallel()` with no reason given.

### 9. Two memory escape checks point at files that do not exist (medium, weak-oracle, +10)
MEM:1466 reads `../personal/MEMORY.md` from project scope. Personal memory lives at `<root>/memory`, so that path never exists and the read fails even if escapes were allowed. In `TestMemoryPathAuthority` (MEM:2758, loop at 2785) `../data` resolves to `projects/fixture-project/data`, which does not exist, so its read and edit rows fail for the wrong reason. The write and delete rows would still catch an escape, and the absolute, `leaf` and `middle/data` rows have real targets.
Plan: seed a real file at each `../` target and assert its bytes are unchanged. Mutation: allow lexical `..` in the memory environment; the read and edit rows must go red.

### 10. One memory row runs twice (low, duplicate-tests, -1)
MEM:1933: `{"saved-omitted", true, false}` and `{"saved-false", true, false}` have identical inputs, so a full session, compaction and resume runs twice. Delete `saved-false`, or make it exercise the persisted form its name suggests.

### 11. Memory subtests rebuild git repositories serially (medium, slow, -15)
`memoryGitFixture` (MEM:1379) runs three git commands through raw `exec.Command`. `TestMemoryResumeAdoptsProjectBinding` (2204) builds two per mode for seven modes, 14 repositories. `TestMemoryDelegateRestore` (1418) builds seven. The subtests do not call `t.Parallel()`.
Plan: use `gittest.Run` (`primeradiant.com/evener/gittest`, already used by other agent tests such as `session_env_swap_test.go:20`), share the repository where a mode only reads it, and run independent modes in parallel. Keep one repository per mode where it is written, such as `worktree-binding`.

### 12. Frontier wire subtests run one after another (medium, slow, +4)
`session_frontier_wire_test.go:159` runs three modes and `session_frontier_resolutions_wire_test.go:16` runs four, each with its own harness and session, with no subtest `t.Parallel()`. In the shared run they took 12.92 and 11.49 elapsed, among the slowest finished agent tests. The figures were recorded on a loaded host.
Plan: add `t.Parallel()` to both subtest bodies. Coverage is unchanged.

### 13. Three-second tripwires in memory tests (medium, flaky-risk, -10)
MEM:594, 1116, 1128, 1208 and 1217 use `time.After(3 * time.Second)`. The package convention is 30, and REFRESH:434 already uses `awaitWithin`.
Plan: adopt `awaitWithin` or `tripwireCtx`.

### 14. QUEUE is serial with no reason and repeats its fixture (medium, missing-kit, -190)
Fifteen tests, no `t.Parallel()`, no "Serial" comment. The same `testConfig{skipGitSnapshot, minimalSystemPrompt, noSyncJobStore}` literal appears 15 times, the "two requests, second ran on model X" check 8 times, and a hand-rolled lossless collector 3 times although `captureEvents` is used in the same file.
Plan: a file-local session constructor and `requireQueuedTurnModel(t, adapter, want)`; one lossless collector; `t.Parallel()` on all but `TestQueuedPickAnnouncementCarriesTheLiveListedReasoningLadder`, which registers a process-global protocol. The two quota-wait tests at the end of IMAGES are serial for no stated reason too. Keep every interleaving: each test pins a different race.

### 15. Eight meta-flush tests are one table (medium, duplicate-tests, -230)
MODEL:232, 371, 414, 507, 549, 585, 643 and 702 repeat session setup and the persisted-meta check for different exit paths. Some comments cite stale source line numbers.
Plan: a table of exit path and expected turn count. Keep the panic and cancellation cases as rows that delete `meta.json` first. Each row must fail when its own exit path skips the flush.

### 16. The in-flight boundary family repeats its ground truth (medium, duplicate-tests, -170)
MODEL has three drivers (1421, 1568, 1653) behind seven one-line tests (1470, 1475, 1610, 1615, 1731, 1743, 1755), plus a fourth near-copy test (1781), each recomputing the boundary after a fold.
Plan: one driver with rows for entry point, strategy and injected steering, plus one shared assertion. `TestTurnBoundaries_FoldAdjustments` (`session_model_request_phases_test.go`) keeps the arithmetic. Mutation: omit the injected-turn correction per strategy.

### 17. DOD clone groups that fold into tables (medium, duplicate-tests, -480)
- Effort on the first request: 2611, 2789, 2828. Keep 522 and 2645.
- Tool-result aggregation: 2030, 2090, 2152.
- Tool-name mapping and intent: 2197, 2284, 2357.
- Shell timeout: 1539, 1573. 1611 matches prose (1658-1659) beside the machine field `timed_out=true` (1657): keep the field, drop the prose.
- Subagent nudge: 1469, 3142.
- Provider errors: 1304, 1329, 1360, 1379, 1397. 1342, 1343 and 1368 match titles and messages; use `Source` and the structured cause.
- The blocking "slow" tool is copied in 403, 522, 768, 905 and 991: one local helper.
Keep 991 and 1091 as separate rows, they take different cancellation branches.

### 18. Subset tests in DOD and MODEL (medium, duplicate-tests, -170)
- DOD:380 is close to 229 (two sequential inputs with turn index). Add the two output checks to 229 before deleting it.
- MODEL:2374 is covered by DOD:188 (nil error and output, plus event order).
- DOD:1992 checks a non-empty state and a turn count; move both into `TestSession_SessionEnd_AfterProcessInput` (`session_dod_endturn_test.go:91`).
- MODEL:914 is covered by 959 (three pauses under a two-round cap).
- MODEL:2398 and 2664 make the same assertion for a stream error and a 403: two rows of one test.

### 19. `session_namer_covtest_test.go` is a coverage-wave file (high, over-testing, -165)
Thirteen tests, several citing production line numbers in their comments. `TestPtrString` (11) calls the built-in `new` and no production code. Its quoted-name case (89) accepts any non-empty result. The file ends with `var _ = llm.Kind` to keep an import alive.
Survivors: `cov_s2_trivia_test.go:61` (sanitize, exact values), `:82` (trim), `:97` (source labels), `:110` (nil guards), and `session_namer_test.go:268, 344` (schema choice). Move those four cov_s2 tests into `session_namer_test.go`. Keep the whitespace-trimmed source row (in the test at 40). Move the closing and state tests (165, 184) to the lifecycle tests: their only other coverage is behind `evenerfuzz`. `session_engine_coverage_fuzz_test.go:38-41` calls the cov_s2 tests by name, so update it in the same PR.

### 20. Two fuzz files are selector-driven unit tests (medium, over-testing, -250)
`session_model_call_tail_coverage_fuzz_test.go` (258 lines) and `session_model_round_contract_fuzz_test.go` (214) build only under `evenerfuzz`, so `make test` never compiles them. A selector byte picks fixed scenarios; the fuzzer explores little. About 30 lines discard results. They do hold real assertions, for example the disabled-continuation entry (tail:75), the system-as-user request (tail:82), compaction expansion (tail:106), effort override (tail:129) and full-history materialization (round:88).
Plan: port each asserted case to an ordinary test unless a named default test already covers it, then delete the targets and their rows at `scripts/fuzz/fuzz-targets.txt:250, 514, 515` in one PR. Keep the stream, compaction lifecycle and namer program targets, which have real oracles. No gate tooling is deleted.

### 21. phase8 file: sprint name, repeated chain setup (medium, organization, -70)
`session_model_call_phase8_test.go` repeats about 45 setup lines at 15, 85 and 156. 156 is serial with no reason. 241 (image tool-result persistence) is off topic. `communicate_preview_cleanup_test.go:217` uses its helpers, and `session_engine_coverage_fuzz_test.go:26-28` calls its tests by name.
Plan: rename to `session_model_call_continuation_fallback_test.go`, make a three-row table, rename the `phase8*` helpers and update both callers. In `session_model_call_unhealthy_test.go:161, 218`, the reset and no-reset tests differ by one adapter field and one count: two rows.

### 22. ALLOC tests its own measuring code (low, over-testing, -120)
Of six tests, `AttributionIgnoresSparseBackground` (454) allocates only its own buffers and exercises no production code, and `BudgetIgnoresConcurrentBackground` (511) re-proves the same estimator with a churner. The latter's doc comment is detached and sits above the former (lines 411-428). The two `CeilingCatches` tests keep the ceilings honest and should stay.
Plan: keep the budgets and the ceiling tests. Keep the deterministic attribution test as the one estimator guard for #6086. Delete the churn test and `measureWithChurnRounds` (560). Move the dated calibration history out of the comments.

### 23. Existing kit is bypassed (medium, missing-kit, cross-cutting, -330)
In this slice: 80 inline 30-second contexts for `tripwireCtx`; 42 `NewSession(c, withTestSessionNamer(...` blocks for `newSession(withConfig(...))`; 41 tool-call literals for `agenttest.ToolCallResponse`; six hand-rolled event collectors each in DOD and MODEL. The package has near-identical collectors: `drainEvents`, `captureSessionEvents`, `captureEvents`, `collectEvents`, `recordEvents`, `recordAttachmentEvents`, `drainEventsLossless`. `session_model_availability_test.go` repeats the same client, adapter and model-list setup in most of its 13 tests.
Plan: adopt while folding each file, no separate sweep and no new kit. Reduce the collectors to one best-effort and one lossless; the difference matters because `Events()` can drop.

## Recommended sequence

1. Oracle fixes first, since they can expose real failures: findings 3, 4, 5, 9.
2. Exact subsets, each with its mutation proof: findings 2, 8, 10, 18.
3. Coverage-wave pruning with registry updates in the same PR: findings 19, 20.
4. Table folds, adopting the existing kit in each file as it is touched: findings 15, 16, 17, 21, 22, then 7, 14 and 23.
5. Speed and flake work: findings 6, 11, 12, 13.
6. Pure-move splits and renames last (finding 1), so moved code is already slim.

Estimated net change: about -2,650 lines, before any overlap between finding 23 and the per-file folds.

# hub-app-threads-relay-auth-2

Scope: 63 `cmd/evener-hub/app_*_test.go` files, 23,908 lines, 421 `Test`/`Benchmark` functions. All paths below are in `cmd/evener-hub/` unless stated. Read-only audit at `e07fce9ff7`; no tests, builds or benchmarks were run. Net line figures are estimates.

## Coverage of this audit

- Read in full: app_threadread_test, app_threadstart_idempotency_test, app_restart_required_test, app_restart_test, app_threadread_cold_replacement_test, app_resume_alias_test, app_threadread_failures_test, app_threadread_usage_test, app_threadread_stable_turn_id_test, app_threadread_window_test, app_threadlist_metadata_test, app_threadstart_source_test, app_threadstart_source_dispatch_test, app_threadread_gaps_test, app_threadlifecycle_shield_test, app_threadstart_not_accepted_test, app_threadread_live_retry_test, app_threadread_source_retry_test, app_resume_reuse_read_test, app_resume_recovery_escape_test, app_session_resume_recovery_test, app_threadread_tasks/notes/effort/access/kind/derived_totals_test, app_threadfork_phases_test, app_threadread_live_fallback_test, app_restart_unix_test, app_restart_fifo_unix_test, app_turn_start_resume_only_test, app_threadlifecycle_plugin/memory/sandbox_floor_test.
- Read almost in full: app_threadread_repair_test (from line 25), app_session_delete_test (from line 26).
- Sampled: app_session_activity_relay_test (20-60, 189-744), app_session_activity_test (20-330), app_threadread_index_test (25-330).
- Not opened, only listed and counted with grep: the other ~24 files, mostly under 200 lines. Findings make no claim about them beyond the counts.

## Inventory (files over 400 lines)

| lines | file |
|---|---|
| 2660 | app_threadread_test.go |
| 2041 | app_threadstart_idempotency_test.go |
| 1750 | app_threadread_repair_test.go |
| 1706 | app_restart_required_test.go |
| 1274 | app_session_delete_test.go |
| 1073 | app_threadread_cold_replacement_test.go |
| 1057 | app_resume_alias_test.go |
| 1039 | app_threadread_index_test.go |
| 1017 | app_restart_test.go |
| 744 | app_session_activity_relay_test.go |
| 582 | app_session_activity_test.go |
| 530 | app_resume_reuse_read_test.go |
| 454 | app_turn_start_resume_only_test.go |

29 files match `app_threadread*_test.go`.

Pattern counts, by regex (slice / whole package):

| pattern | slice | package |
|---|---|---|
| save, swap, `t.Cleanup` restore of a package variable | 90 in 15 files | 266 in 75 files |
| `dialHubRPC` followed by hand-written `Initialize` | 15 in 4 files | 62 in 22 files |
| uses of `dialHubRPCInitialized` | 50 | 336 |
| hand-written daemon `thread/read` handler | 23 in 11 files | 132 in 48 files |
| `wire.Data.(map[string]any)` | 13 | 24 in 11 files |

## Findings

### 1. Package-variable swaps are hand-written 90 times (high, missing-kit, cross-cutting)
app_restart_test.go has 61 of the 90, e.g. 28-30, 40-49, 73-119, 147-199, 392-428, 508-523, 540-555, 573-594, 617-636, 663-685, 755-774. app_restart_unix_test.go:26-35 and 59-69 repeat the same three seams. A grep for generic `func x[T any](t ...)` helpers in the package found no swap helper.
Plan: add `swapForTest[T any](t testing.TB, target *T, value T)` to a hub helpers file. Replace the three-line form. Add one `restartOnlyFixture` for the six tests that call `scheduleHubRestartOnlyAfterResponse` (507-709, 754-794), which share delay, exec, stderr, mutex, probe script and pin setup. Do the slice first, the package in later mechanical PRs. Estimate -250 in the slice.

### 2. Restart install-lock test is subsumed (medium, duplicate-tests)
`TestHubRestartOnlyUsesManagedInstallLock` (app_restart_test.go:539-570) checks that `.install.lock` exists after a restart. `TestHubRestartOnlyHoldsManagedInstallLockAcrossExec` (572-614) proves another installer cannot take that lock in the same share dir during exec; `...AbortsWhileAnotherInstallerHoldsTheLock` (662-709) proves the contended side.
Plan: delete the first. Mutation: skip the install-lock acquisition in the restart path; both survivors must fail. -32.

### 3. Restart tests wait on log wording (medium, weak-oracle)
Six tests wait for `newSyncWriter("restart failed")` or `("restart aborted")` (app_restart_test.go:516, 548, 587, 629, 678, 767). The production text is at app_update.go:669, 681, 686. Rewording a log hangs the bare `<-stderr.done` waits until the package timeout. This is also copy as an oracle.
Plan: wait on the state the abort path leaves (hubUpdateMu released) through `testwait.Until`. If that cannot separate abort from exec failure, count calls to the swapped `execHubBinary`. app_update_test.go:675, 720 use the same writer and should move too.

### 4. thread/read tests: one 2,660-line file plus misplaced shared helpers (medium, organization)
app_threadread_test.go is over the 2,500-line guide and holds unrelated topics: skill catalog (117-505, 1989-2067), delegates (41-115, 313-402, 1113-1175), cost (585-643, 922-1066), paging (1204-1254, 1321-1899, 2229-2292), image URLs (1918-1987), communicate replay (2136-2616). Meanwhile small single-scenario files sit beside it, and app_threadread_failures_test.go:221-302 holds four skill/diagnostics tests that have nothing to do with failures.
Helpers used across files live in topical files: `seedPastJournal` and `execution` (app_threadread_index_test.go:29-137), `indexPastTranscriptForTest` (app_threadread_test.go:1186), `readSeededThread` (app_threadread_usage_test.go:73), `wireErrorData` (app_threadstart_not_accepted_test.go:25), `liveClaimRoster` (app_restart_required_test.go:1704).
Plan: move helpers to `past_session_helpers_test.go` and `wire_error_helpers_test.go`, then move whole tests by topic (skills, delegates, cost, paging, communicate). Check with a `scripts/ops/test-inventory.sh` diff. About +20.

### 5. Past-session seeding is re-written around existing kits (high, duplicate-helpers)
`seedPastProjectState`, `seedPastJournal`, `seedIndexedPastSession` and `newRebuiltPastIndex` exist. Hand-written setup, in whole or in part, remains in app_threadread_test.go at 433-460, 725-774, 791-832, 852-899, 922-948, 1120-1148, 1204-1254, 1266-1289, 1862-1899, 2145-2188, 2307-2354, 2452-2515, 2624-2641; app_threadread_window_test.go:14-59; app_threadread_stable_turn_id_test.go:62-95. The slice has 21 direct `transcript.NewWriter` calls and 12 `NewPastIndex` + `Rebuild` pairs.
Plan: port each to `seedIndexedPastSession` with `execution`/`completedExecution`. Tests that need raw or legacy bytes keep their writer. -250.

### 6. One-row communicate table with a dead branch (low, dead-code)
`TestPastEntryTurnsRendersACommunicateDeliveryLikeTheIndex` (app_threadread_test.go:2442-2551) is a one-row table whose `wantMessage` branch never runs, with its own copy of the `execution` identity helper. The test after it (2557-2616) shows the short form.
Plan: rewrite on `seedIndexedPastSession` plus `indexLatestWindow`. -65.

### 7. Usage and failure totals are tested twice through one function (medium, duplicate-tests)
app_threadread_usage_test.go (8 tests) and app_threadread_failures_test.go (7 tests at 96-219) run the same matrix: full transcript, fork prefix excluded, legacy transcript absent, missing transcript absent, window independent, list path does not derive. Both values come from one call, `pastDerivedTotalsScan(path, ordinal) (usage, failures, err)` (app_threadread.go:2615, 2633). The seeders (usage 29, failures 35) differ only in the recorded turns.
Plan: one seeder that takes per-turn usage and tool results, and one table asserting both totals. Keep separate the persisted-usage-wins test (usage 135), the unopened-fork test (161) and the measured-zero test (failures 115). Mutations: ignore the divergence ordinal; return 0 instead of absent on a scan error; call the scan from the list projector. app_threadread_live_fallback_test.go:23, 55 also use the failures seeder. -170.

### 8. Git-origin list tests are one table written five times (medium, duplicate-tests)
app_threadlist_metadata_test.go:96, 139, 179, 213, 246 each load meta, set `GitOriginURL`, save, rebuild, list, and read tree metadata. Only the URL and the expectation change. `TestSanitizeGitRemote` (app_git_head_test.go:165) already tables the sanitizer and `TestNormalizeRepository` (identifier/repository_test.go:7) the normalizer. These rows add the wiring from saved meta to list row to tree.
Plan: one table with {raw, wantListed, wantIdentity}. Keep the merged-live-row assertion (125-135) as a separate step. Add the two extra SSH account comparisons (171-176) to the identifier table. Mutation: drop sanitizeGitRemote at app_threadread.go:2432. -115.

### 9. Idempotency tests rebuild the same daemon, remote hub and partial-error decode (high, missing-kit)
app_threadstart_idempotency_test.go: daemon with thread/read and turn/start at 546-565, 771-788, 883-897, 1053-1066, 1758-1775; remote thread/start handler at 1325-1354, 1414-1450, 1572-1600, 1683-1702; `ThreadStartPartialErrorData` marshal/unmarshal at 703-722, 812-814, 1503-1510, 1809-1811, 1835-1837; spawned-record seeding at 900-921, 968-988, 1212-1228.
Plan: `startCreationDaemon`, `startRemoteCreationHub`, `requirePartialStartError`, `seedSpawnedCreation` in a `threadstart_idempotency_helpers_test.go`. Each has at least three callers in this file. -250.

### 10. Idempotency mega-tests stop at the first failure (medium, weak-oracle)
`TestThreadStartIdempotencyPreSpawnAndPreExecRefusals` (137-313) runs six scenarios over four hubs in one body; `...PayloadConflictAndTargetDeleted` (1157-1283) uses three hubs. The first `Fatal` hides the rest.
Plan: a subtest per scenario after finding 9. About 0.

### 11. Restart-required tests multiply a dimension production ignores (medium, over-testing)
`TestHubProtocolUpgradePreservesTranscript...` (app_restart_required_test.go:34-42) runs v3/v4 x cleared x cached: eight fixtures, each with about ten RPC subtests. Every protocol check found in production compares with `appwire.ProtocolVersion` (v7) for equality, e.g. app_threadlifecycle.go:308, 437, 1174, 1714, hubcore/prober.go:154, roster.go:1595. No non-test code names v3 as a value, so v3 and v4 take the same path.
`TestHubUpgradeClassifiesUncachedDaemonOwnership` (394-441) overlaps the uncached rows: same read, queue, rename, effort and escalation calls. It differs by setting `RunDir`, refreshing the roster empty first, and asserting `retryDisposition`.
Also here: 12 `wire.Data.(map[string]any)` casts and 10 hand-written dial+Initialize pairs, where `wireErrorData` and `dialHubRPCInitialized` exist.
Plan: use one old version, giving four combinations. Move the RunDir and roster setup plus the retryDisposition assertion into the uncached rows, then delete 394-441. Adopt the two helpers. Mutations: accept any non-empty protocol in the roster check; drop retryDisposition from the refusal. -120.

### 12. Resume-lock recovery staging has no shared helper (high, missing-kit)
The BeginForceStop / PersistForceStop / Finish / Confirm sequence is written out about 14 times in app_resume_alias_test.go (36-43, 138-145, 313-321, 359-368, 393-400, 502-519, 672-682, 701-720, 744-767, 990-1000, 1018-1028). app_turn_start_resume_only_test.go has two near-identical stagers, `stageResumeOnlyFence` and `stageResumeOnlyFenceConfirmedExit`; app_resume_recovery_escape_test.go:29 has a third. The counting or sentinel resume spawner is rebuilt in each test (13 "spawn sentinel" copies in the slice).
Five refusal tests in app_resume_recovery_escape_test.go (110, 139, 188, 220, 269) repeat config, resume call and three assertions. Three deletion-fence tests in app_resume_alias_test.go (424-460, 468-496, 544-583) form one table.
Plan: `stageForceStop(t, locks, opts)` and `newCountingResumeSpawner(err)` in a resume-recovery helpers file; table the refusals with columns for claim, process result and owner proof; table the deletion fences. Mutations for the refusal table: treat an unconfirmed claim as exited; treat a live process as exited; skip the no-proof check; drop the process Close. -290.

### 13. Reuse-read tests repeat daemon, entry and relay setup (medium, duplicate-helpers)
app_resume_reuse_read_test.go builds six daemons and six `rendezvous.Entry` literals (PIDs at 76, 87, 231, 336, 422, 433). The relay lease set-up appears twice (in the tests at 45 and 389). `newUnreadableOwnerResumeFixture` (215) covers only two of the four tests.
Plan: `startReadDaemon(t, handler)`, `ownerEntry(...)`, `establishRelay(t, sources, ref)`, and widen the fixture. -170.

### 14. Session-delete tests repeat project and index seeding (medium, duplicate-helpers)
app_session_delete_test.go repeats a 10-13 line project, state, session and index block at 178-196, 245-263, 318-336, 370-388, 428-439, 457-468, 493-507, 542-556, 612-623, 661-679, 763-774, 793-809, 834-850, 913-924. Four input-rejection tests (712-760) are one table. `TestSessionDeleteConfiguredStateGlobWithoutHTMLStore` (43-172) covers glob config, fork dir, deletion and preview in one body.
Plan: `newSessionDeleteFixture(t, sessions...)`; one rejection table; split the glob test into subtests. project_delete_test.go mentions the same glob 29 times, so check it for the same fixture before naming the helper. -190.

### 15. Cold-replacement fixtures and client plumbing are duplicated (medium, duplicate-helpers)
app_threadread_cold_replacement_test.go repeats root/state/source/index setup at 53, 201-223, 320, 674, 827-847. `dispatchColdRPC` (65-79) reimplements `dispatchAppwire`. The in-process client setup is inlined again at 934-967 and 1040-1053. The poll loop at 987-997 repeats `awaitSubscriberCount` (1018-1031).
Plan: one fixture constructor with options, use `dispatchAppwire`, one client constructor. -110.

### 16. Hand-written poll loops and fixed timeouts (medium, flaky-risk)
docs/developing-evener/testing.md says not to write package-local poll loops. Sites: app_threadread_repair_test.go:1304-1314 (2s ceiling) and 1658-1674; app_threadread_cold_replacement_test.go:987-997, 1018-1031; app_threadstart_idempotency_test.go:1646, 1655; app_restart_test.go:654, 703; app_restart_unix_test.go:43, 75; app_restart_fifo_unix_test.go:48, 77; app_threadlifecycle_shield_test.go:120.
Plan: `testwait.Until` or `testwait.Budget`. The poll at repair 1658-1667 can go, because the recorded callback after it already orders the read. For the four FIFO selects, merge the unix file into the fifo file with one `withinDeadline` helper. -60.

### 17. The slow-failure retry test sleeps the real budget (medium, slow)
app_threadread_live_retry_test.go:258 sleeps `liveReadRetryBudget + 50ms`. The budget is a 2s constant (session_tools.go:964), so the test spends at least 2.05s asleep.
Plan: drive `liveThreadRead` (session_tools.go:975) directly in `testing/synctest` with a read that sleeps the budget and fails; assert one call and that error returned. The saved-transcript fallback after an exhausted read stays covered by `...DoesNotRetryTerminalFailure` (276) and `...DoesNotRetryDeadSession` (295). Mutation: remove the `remaining <= 0` break. About -5.

### 18. `app_threadread_gaps_test.go` is a coverage-gap file (low, organization)
Five tests (10-46) each check one input to `outputImageDescriptorKey`. The file name describes coverage, not a topic.
Plan: one five-row table in output_images_test.go, delete the file. Keep the priority row. -30.

### 19. thread/start routing and refusal tests overlap (medium, duplicate-tests)
`TestHubThreadStartDispatchesANamedSourceCreate` (app_threadstart_source_dispatch_test.go:26-56) and `TestHubThreadStartRoutesExplicitSource` (app_threadstart_source_test.go:32-52) both prove a named source receives the start. The dispatch test adds CWD and Model forwarding. Its local-default half is covered by `TestHubThreadStartHarnessNeverRoutesToHost` (85), which checks zero remote starts with no Source.
`TestThreadStartRefusalsBeforeTheSpawnSayNotAccepted` (app_threadstart_not_accepted_test.go:49-107) and `TestEveryThreadStartRefusal...` (198-291) are two tables for one rule.
Plan: move the CWD and Model assertions into the explicit-source test and delete the dispatch file. Fold the first refusal table into the second with optional code and info columns, keeping one row through RPC. Mutations: forward empty params to the source; omit the not-accepted mark for the no-model refusal. -90.

### 20. Two plugin-dir launch tests share a 60-line body (low, duplicate-tests)
app_threadlifecycle_plugin_test.go:101, 162: `TestThreadStartPreservesExplicitPluginDirsInChildArgs` and `TestThreadStartPassesPluginRootToChildWithoutLeakingRegistryDirs` seed the same registry and launch the same request. The second adds `PluginRoot` and checks the argv from `buildSpawnArgs`.
Plan: one test asserting on `buildSpawnArgs`, plus the first test's `--enabled-plugins=alpha` and `EnabledPlugins` checks. Mutation: add installed plugin directories to PluginDirs. -55.

### 21. Lane-hold setup is repeated five times (low, duplicate-helpers)
app_threadread_repair_test.go: 1074-1091, 1122-1141, 1167-1184, 1208-1225, 1263-1280. Unused `last` / `_ = last` at 349-350.
Plan: `holdRepairLane(t, feed) (release func())`. -45.

### 22. Copy used as an oracle (low, weak-oracle)
app_threadstart_source_test.go:61 compares a full error message; 115 and 184 match the `hostRoutingOriginBridge` constant imported from production; app_restart_required_test.go:530 matches `context.Canceled.Error()` in a wire message. AGENTS.md forbids matching hard-coded copy or constants imported from the code.
Plan: drop the message checks at 61, 115 and 184; the code and zero-start assertions beside them hold the behavior. For 530, assert the typed code and that the mutation did not run. Sentinel strings that a fixture itself injects (e.g. app_resume_reuse_read_test.go:293-311) are fine. -10.

### 23. The relay activity test is one 413-line body (low, organization)
`testSessionActivityRelay` (app_session_activity_relay_test.go:189-601) repeats `callCtx, cancelCall = ...; call; cancelCall()`; `cancelCall()` appears 26 times in the file.
Plan: a `call(func(ctx) error)` wrapper on the fixture and named phase functions. Keep one real run, because the phases share live state. -45.

### 24. Comments carry history and issue ids (low, docs)
A grep for kata, issue, RoboRev, spec-section or round references in slice comments finds 60 lines: app_threadread_test.go 15, app_threadread_repair_test.go 9, app_threadturns_bench_test.go 5, app_session_delete_test.go 4, the rest scattered. The regex is approximate. Examples: app_threadread_failures_test.go ("THE KATA (hw2n)"), app_resume_recovery_escape_test.go ("The Medium RoboRev reported").
Plan: strip these only in files another PR already touches. -40.

## Healthy parts

app_threadread_live_retry, source_retry, effort, kind, sandbox_floor and live_fallback use real servers or real disk state, clear tables and typed assertions. No product defect was found in what was read. No tests that only exercise a mock were found in what was read.

## Recommended sequence

1. Finding 1's `swapForTest`, with findings 2, 3 and the FIFO part of 16, in the restart files.
2. Finding 4's helper moves, then 5, 6 and 7. The helper files have to exist first.
3. Finding 12, then 13, in the resume files.
4. Findings 9, 10 and 19 in thread/start.
5. Findings 8, 14, 15, 11, one PR each.
6. Finding 4's topic split, last, so the moves carry the slimmer tests.
7. Findings 17, 18, 20-24 with whichever PR touches the file.

Findings 2, 7, 8, 11, 12, 19 and 20 remove or fold tests, so each needs its named mutation run red against the survivor, a coverage comparison and an inventory diff in the PR.

Estimated total for the slice: about -2,370 lines (overlapping edits will lower it).

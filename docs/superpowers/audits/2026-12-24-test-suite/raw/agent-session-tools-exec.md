# agent session tools (exec, shell, jobs, watch, tasks, code mode, files)

Slice `agent-session-tools-exec`: 40 files, 21,267 lines, 321 top-level tests, all `agent/session_tools_*_test.go`. Paths below are relative to `agent/` and drop the `session_tools_` prefix where the file is obvious.

## Method and limits

- Read-only. No test, build or fuzz run happened, so every mutation below is a plan for the PR.
- Read in full: shell, jobs_covtest2, jobs_cov, covtest, covtest2, the six seed100 files, all task files, file_state, file_media, file_bundled, find_filters, find_owner_origin_unix, find_worktree_unix, jobs_list, jobs_timer, jobs_labels, jobs_test, job_status, jobs_env, job_watch_roster, jobs_lifecycle_fuzz, jobs_contract_program_fuzz, core_exact_fuzz.
- Read mostly: jobs_watch, codemode, codemode_nodefs, file_edit, file_ctx, with some long lines clipped.
- Sampled: shell_program_fuzz (1-275 of 808), jobs_fuzz (49-125 of 535), dispatch_fuzz (1-330 of 595).
- No timings. The shared `agent.test.json` holds no row for any of the 321 tests and no result line for the main `agent` package. Nothing here is claimed to be measured as slow.
- Survivors outside the slice were found by grep unless stated. Confirm each with `go run ./cmd/evener-dev/bin dev test-redundancy unique` and a seeded mutation.

## Inventory

| Area | Files | Lines | State |
| --- | --- | ---: | --- |
| Shell | shell | 2,785 | Good behavior coverage; mixed topics, repeated call boilerplate, copy assertions |
| Code mode | codemode, codemode_nodefs | 4,796 | Strong contracts; worker and hook fixtures copied; some huge tests |
| Jobs and watches | jobs_watch, jobs_labels, jobs_timer, jobs_list, jobs_test, jobs_env, job_status, job_watch_roster | 3,241 | Good; several watch tests are remnants of removed shapes |
| Coverage-wave files | jobs_covtest2, jobs_cov, covtest, covtest2, six seed100 | 2,257 | seed100 asserts almost nothing; the rest mixes real behavior and accessors |
| Tasks | task, task_* | 2,414 | Strong; helpers and overlaps spread over six files |
| Files and find | file_*, find_* | 2,963 | Healthy; one PDF duplicate |
| Fuzz | shell_program, dispatch, jobs, core_exact, jobs_lifecycle, jobs_contract_program | 2,811 | Two targets mostly replay fixed unit contracts |

Healthy, leave alone: file_state's structured `PatchMismatchError.FileState` checks, the task placeholder class table, nodefs' `fsOp`/`fsReaddir`/`fsErrCode` kit, find_owner_origin's cost assertions, jobs_labels' budget tests, find_filters' validation table.

## Findings

### 1. seed100 files run code and assert almost nothing (high, over-testing, -435)

Files `jobs_seed100_{final,more,range_a,range_b,range_c,range_d}_test.go`, 429 lines. Nearly every statement is `_, _ = f(...)`; range_c contains `_ = wt`, range_d contains `_ = new(int64(1))`. They are called from `jobs_seed100_fuzz_test.go:39-44` inside `runAgentJobsSeed100`, which `job_manager_error_recovery_fuzz_test.go:35` calls for each fuzz input. `more` and `range_a` re-run ordinary tests such as TestJobWatchListAndInspectReturnWatchIDs.

Plan: delete the six files and six calls. Survivors are the asserting tests in jobs_watch, jobs_cov and jobs_covtest2. The existing pruning ruling covers this. Keep the asserting parts of `jobs_seed100_fuzz_test.go`; its other `jobs_seed100_*` siblings belong to another slice. No ledger row names these files.

### 2. Tests of helpers that only tests use (medium, dead-code, -175)

`test_only_helpers_test.go:192,196,217` define `clearDescendantReceiverWatchByID`, `watchSendArg` and `isEmptyWatchSend`. `session_queue_entrypoints_test.go:323` defines `SteeringQueueSnapshot`. All live in `_test.go` files, yet jobs_covtest2:20, :496, :533 and :851 test them. `jobs_contract_program_fuzz_test.go` also fuzzes `watchSendArg` and calls it "a compatibility boundary", though the public schema rejects `send`.

Plan: delete the four tests, the fuzz block with `jobtoolsSameWatchSend`, then the three watch helpers once their last uses go (finding 1 and `jobs_seed100_fuzz_test.go` hold some). Keep `SteeringQueueSnapshot`, which other tests use as an observer.

### 3. appendSteeringTurnDurably has no production caller (medium, dead-code, -5)

`session_queue.go:1430` is a wrapper whose comment names `acceptNotificationInput` as its production caller. That path calls `appendSteeringTurnDurablyForOwner` (`session_notifications.go`, the `errors.Join` after line 103). The only callers of the wrapper are jobs_covtest2:1247 and :1276 and `session_go_tail_coverage_fuzz_test.go:167`.

Plan: delete the wrapper, point the tests at the ForOwner function with an explicit owner, and correct the stale comments in session_notifications and session_queue. Assert `OwningTurnID` too, since that is what the real function adds.

### 4. Coverage tests that restate another test (medium, duplicate-tests, -140)

- covtest:8 and :17 make the same `resultToolName` claims as covtest2:143. Delete `session_tools_covtest_test.go`.
- jobs_cov:69 `TestMarshalBoundedJSON` is weaker than jobs_covtest2:61, which checks exact output and the marshal error. Delete the former.
- jobs_covtest2:279 overlaps jobs_watch:98, :115, :457 and :601. Unique rows: job_id refusal, receiver_session_id and receiver_delegate_id refusals, list with source or watch_id, unsupported operation, full valid-create decode. Fold those into one parser table in jobs_watch.
- jobs_watch:299 is covered by the :334 matrix except for the decoded-zero assertion. Move it and delete :299. jobs_watch:510 checks only `err == nil`; the valid-create decode row covers it.

### 5. jobs_covtest2 is a coverage-named mix of subjects (medium, organization, -60)

1,295 lines and 33 `TestCov*` tests cover watch parsing, steering queues, hook context, delegate args and projections. AGENTS.md forbids coverage labels in names.

Plan: move and rename the behavior tests by subject: :180, :240, :407 and :468 to job args; :652, :712, :828, :1170, :1198, :1220 to the session queue tests; :963, :1131 to delegate tests; :1064 to notifications. Compare :652 with `events_queue_covtest_test.go:55-71`, which has the same blank-receiver cases, and :1170 with `session_queue_cov_test.go:31-60`. Drop one-line accessor tests :785 and :906 after the redundancy check: `hasPendingSteering` appears in 9 test files and `queueDepth` in 21. Keep :888, because no other test file calls `pendingQueueDepth`.

### 6. Progressive-truncation test cannot detect wrong order (medium, weak-oracle, -70)

covtest2:11-140. Each of five copied subtests checks only that its own field is gone. Dropping every optional field at once would pass, though the names claim an order. Fold into one table over the ordered field list that asserts both dropped and retained fields. Mutation: drop all optional fields on the first overflow.

### 7. Five watch tests now prove one schema rejection (medium, duplicate-tests, -110)

jobs_watch:1188, :1209, :1230, :1253 and :1283 all assert that `target` or `send` is not an allowed property. Their names promise "target not found", "required" and "is omitted". Survivors: the "legacy target rejected" and "legacy send rejected" rows of :601. Mutation: re-add either property to the schema.

### 8. Tool-call boilerplate lacks one shared pair of helpers (medium, missing-kit, about -500)

`reg.ExecuteCall(` occurs 51 times in shell and 39 in jobs_watch; `json.Unmarshal(toolResultJSON(` occurs 25 and 21 times; the idle background shell call occurs 23 times across agent. Private variants already exist: file_state:19, jobs_list:193, jobs_labels `executeJobListLabels`, jobs_timer `decodeJobWatchToolState`, lifecycle_fuzz `jtlpExecute`/`jtlpDecode`. jobs_watch:686-790 shows the full 20-line shape repeated.

Plan: beside `toolResultJSON` in the job helpers, add one registry call returning ExecResult, one success call decoding into a type, and one background-shell starter that registers stop cleanup. Convert shell and jobs_watch first and remove the private variants. Keep `execSessionTool` separate: it goes through `s.execTool`, which adds hooks and the read rail.

### 9. Large-output behavior is split over five runs, and one can skip itself (medium, duplicate-tests, -110)

shell:1236, :1340, :1374 (second half), :1421 and :2151 run a 9,000 or 70,000 byte producer and each check one or two fields. shell:2170 calls `t.Skip` when no job_id comes back, so the regression it depends on is hidden there; only its siblings catch it.

Plan: one kept-output test checking job_id, mode, status, exit code, total and dropped bytes, output_status, peek size and NotifyState. Keep :1201, :1283 and the all_retained half of :1374. `shell_program_fuzz_test.go:93-94` calls two of these by name, so change it with finding 21. Mutations: arm notification on synchronous completion; report the window size as total_bytes.

### 10. Human-readable copy used as an oracle (medium, weak-oracle, 0)

testing.md forbids this. Examples: shell:2185 ("do not relaunch or poll"), :2224, :2376, :2406, :306, :1157; jobs_watch:559-644; jobs_timer negative-bounds test (exact error sentences); task:1063 and :1203; task_placeholder:99; jobs_list offset and slot sentences; jobs_covtest2 error phrases. task_load_regression:184 matches "unavailable" while :111 and :143 in the same file use `errors.Is(..., taskpkg.ErrTaskStoreUnavailable)`.

Plan: fix task_load_regression at once. Elsewhere assert structured fields, state and error identity. Tool tokens such as job ids, `transcript_ref`, `job_watch(operation=...)` and numbers are contract and stay. jobs_labels' footer check, which compares only numbers, and shell:2692, which uses `errors.Is`, are the models. Do not add sentinels solely for tests; assert rejection plus no side effect.

### 11. Task tests repeat phases (medium, duplicate-tests, -175)

- task:197, :233 and :271 repeat the first phase of three rows in :509. Unique: the output carries the injected error, and state is durable after the first mutation. Move both into the table.
- task:471 is the first phase of :391 plus `autoAdvanceAttempts != 0`.
- task:1104 overlaps :638 and the first subtest of :664.
- In :749, "terminal reassertion is not a settle" is a subset of "terminal reassertion neither settles nor steers".

Mutations: roll back or stop publication when steering fails; auto-advance while another task is active.

### 12. Task helpers live in topical files (low, organization, -20)

`newTaskToolHarness` (task:41), `newDependentTaskHarness` and `taskByID` (task_placeholder:17,25), `thirdCallParked` (task_normalize:24) are used across files. Move them to `session_tools_task_helpers_test.go`, merge the three placeholder and normalize files, and move task_normalize:253 (a read_transcript fingerprint test) to the transcript tests.

### 13. Scripted code workers are hand-built beside an existing stub (medium, duplicate-helpers, -120)

`newTestCodeWorkerPoolStub` (tool_mode_test.go:34) wraps `spawnAgentTestCodeWorker` (codemode:33) and closes the pool. Pools are still built by hand at codemode:133, :233, :337, :383, nodefs:963, :1088 and delegate_inline_test.go:48, :1338, :1458. The hand-built ones set CPU and worker limits to 2; the defaults are 4 and 16 (`internal/codemode/pool.go:21-22`).

Plan: move both helpers to a code mode helpers file, adopt the stub where the limit does not matter, and add a host-call and a cell-done frame builder.

### 14. Hook fixture lives in a file due for pruning (medium, duplicate-helpers, -80)

`intg_hookSession` is defined at `cov_intg_hooks_test.go:28` and used by codemode, codemode_nodefs, codemode_transparent_results, session_codemode_nested, hook_continue_false and session_awaiting. Pruning that cov file first breaks them. Move it to a helpers file, add one builder for a single command hook, and use it for the nested `"hooks": map[string]any{` literals (8 in codemode, 7 in nodefs).

### 15. Two ordering tests depend on a 40 ms window (medium, flaky-risk, 0)

nodefs:1006 and :1125 release a gated write after `time.Sleep(40 * time.Millisecond)`. A scheduler that wrongly lets the read start early passes if the read takes longer than that. The failure is a missed regression, not a red build. Replace the sleep with a recorded read-start in the gated environment and assert that no read began before the write finished. Mutation: skip the write barrier.

### 16. Short tripwires and elapsed-time checks (low, flaky-risk, -10)

shell:196 and :206 use 2 s where the file otherwise uses 30 s. codemode:1190 and :1346 assert elapsed time under 5 s on real processes although `timed_out` already proves the kill. Use `tripwireCtx(t)` and drop the elapsed checks.

### 17. A cap test writes 9,999 real files (low, slow, 0)

nodefs:295-348 creates `codeFSMaxReaddirEntries` files. Cost was not measured. `largeReaddirStubEnv` (nodefs, about :1387) already serves synthetic entries, and `execenv/list_dir_budget_test.go:295` covers the real walk cap with a lowered limit. Serve 9,999 and 10,000 synthetic entries, and keep the 9,999 assertion, since it ties the cap to the lister's 10,000 clamp.

### 18. Very large multi-scenario tests (medium, organization, -100)

shell:1595-2139 is one test of about 545 lines whose buffered subtest packs eight status scenarios. codemode:504-1143 is 640 lines. codemode:118-502 holds four numbered scenarios in one subtest. Fold the eight shell statuses into a table and split the rest by scenario.

### 19. shell_test.go mixes topics and carries dead Windows branches (low, organization, -75)

2,785 lines, above the 2,500 guide. Move list_dir (:29-:168), grep (:168), cwd (:1022-:1157, :2437-:2599, :2692) and footers (:2185-:2437) to their own files. Fold the three accepted-cwd clones :1022, :1049, :1080 into a table. Delete the eight `runtime.GOOS == "windows"` branches (:472, :1024, :1051, :1082, :1988, :2439, :2486, :2694); Evener ships for Linux and Darwin only.

### 20. Each fuzz target defines its own byte reader (low, duplicate-helpers, about -200, cross-cutting)

`stpReader` (shell_program_fuzz:227), `jobtools_reader` (jobs_fuzz:52) and `jtlpReader` (jobs_lifecycle_fuzz:151) have identical `next` and `intn` bodies. About 20 more reader types match by name across agent; those bodies were not read. Embed one cursor with `next` and `intn` in the package's fuzz helpers. Keep each `bool` and text method: `booln` is true for even bytes and `jtlpReader.bool` for odd, so unifying them would change what saved corpora mean.

### 21. Two fuzz targets are fixed unit tests in disguise (medium, never-runs, -60)

`FuzzSessionToolsCoreExactCoverage` (core_exact_fuzz:31) takes one byte, which only reaches the session fixture's seed. Its body is five fixed contract functions with real assertions, such as rejecting a malformed raster, and its own comment says the file is outside `make test`. `FuzzShellToolsBufferedProgram` replays twelve ordinary test calls when the input is empty (shell_program_fuzz:89-100), including the same streaming test twice at :95 and :96.

Plan: move the core_exact contracts to untagged tests grouped by file, vision, compaction and registry; drop calls with no assertion; remove `scripts/fuzz/fuzz-targets.txt:527`. Delete the replay list from the shell target and keep its unique registration-failure cases as an ordinary test.

### 22. PDF page slicing is proven twice (low, duplicate-tests, -75)

file_media:259-310 and :358 read pages 1-3, 4-6 and 1-3 again and make the same page-count, ReadPages and repeat assertions. :358 goes through `Session.execTool` and is the stronger test. Move the media type assertion there, delete the :259 subtest and `readFilePDFPages` (:189). Also move the check that a successful PDF read marks the path as read. Keep :233 and :312. Mutation: key repeat tracking on path alone.

### 23. Temp-directory guard watches a name nothing creates (low, weak-oracle, -20)

file_bundled:114-129 scans the shared temp directory for `evener-skills-` entries. No non-test Go file contains `evener-skills`, so the check cannot fail unless the exact old name returns. `skill/discovery_test.go:205-220` has the same guard. Delete both guards and keep the content and rejection assertions.

### 24. Read-only directory test has no privilege check (low, flaky-risk, +5)

file_edit:685 makes a directory 0555 and expects the write to fail. A run as root ignores that mode and the test goes red. `sandbox/mcp_oauth_mask_test.go:501` shows the probe other packages use. Block the write with a structure that also stops root, or use that probe.

### 25. Stale test comments (low, docs, -15)

jobs_watch:1365 and :1370 carry the same comment twice; it says `Fired=false` omits the field while the test requires `"fired":false`. The comment before jobs_watch:925 is also doubled. shell has a leftover comment for a missing test (:997) and one giving the ride-whole limit as 8 KB (:1233) while :1283 pins 6 KiB.

## Recommended sequence

1. Finding 14's move, so cov-file pruning cannot strand the fixture.
2. Deletions: 1, 2, 3, 4, 7, 23, 25.
3. Oracle repairs: 6, 9, 10 (sentinel case first), 15, 16, 24.
4. Contracts out of the fuzz lane: 21, after 9 settles the test names.
5. Folds: 11, 22, 18, 17.
6. Kits: 8 and 13, then 20.
7. Pure moves last, each in its own PR: 5, 12, 19.

The per-finding line estimates sum to about -2,550. They overlap slightly, mainly 8 with 9 and 18.

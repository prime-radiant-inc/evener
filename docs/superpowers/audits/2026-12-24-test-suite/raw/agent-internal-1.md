# agent-internal-1

Slice: 159 files, 42,290 lines, under `agent/internal/`. Paths below are relative to that directory unless they start with another top-level directory. Line counts are estimates of the diff. Nothing was run: every claim comes from reading and grep.

## Inventory

| Package | Slice lines | Production lines | Test/Fuzz/Benchmark funcs | `t.Parallel()` calls |
|---|---:|---:|---:|---:|
| agenttest (includes the kit itself) | 2,701 | 1,073 | 55 | 1 |
| artifactstore | 793 | 247 | 22 | 12 |
| atif | 2,366 | 619 | 32 | 0 |
| bucketref | 171 | 203 | 5 | 5 |
| cappedoutput | 237 | 127 | 8 | 10 |
| clock | 186 | 75 | 9 | 0 |
| contextmgr | 16,607 | 4,988 | 353 | 92 |
| delegatestore | 6,365 | 2,719 | 188 | 22 |
| foldcache | 1,371 | 855 | 26 | 0 |
| frontmatter | 742 | 266 | 24 | 13 |
| globpattern | 512 | 247 | 25 | 10 |
| goal | 784 | 537 | 13 | 6 |
| hooks | 4,509 | 1,684 | 146 | 11 |
| installid | 786 | 357 | 21 | 0 |
| jobstore (part; the rest is agent-internal-2) | 4,160 | 6,096 | 58 | 1 |

## What was read

- Closely: hooks, artifactstore, globpattern, installid, goal, clock fuzz, frontmatter, the agenttest doubles and their tests, the jobstore `cov_*` files and program fuzz, the delegatestore `cov` files, `read_events_test.go`, and in contextmgr the compact, checkpoint, compaction-kind, unknown-window, `cov_*`, strategy and fuzz files.
- Mostly: `atif_test.go` (about 80%), `compaction_partner_messages_test.go`, `manager_lifecycle_program_fuzz_test.go` (about 85%), `foldcache_test.go` (first half).
- Sampled: `summary_retry_test.go`, `summary_failure_test.go`, `pressure_test.go`, `fork_summarize_test.go`, cappedoutput, bucketref, the live eval files.
- Function lists only: `summary_framing`, `summary_reply`, `summarize_fold`, `render_elicit`, `saved_usage`, `compaction_policy`, and delegatestore's attention-held, acp, fold-replay, read-page, retirement, intent, append-sharing and fuzz files.

## Health

The core is good. Compaction with partner messages, the envelope kind table, foldcache's concurrency tests, installid's fault injection and the jobstore fault tests check real behavior. The drag is around that core:

1. Six fixed scenarios registered as fuzz targets, about 3,600 lines. Five carry `evenerfuzz`, so `make test` never compiles them, though they mostly repeat tests it does run.
2. Coverage-wave files with one function per branch, comments citing line numbers that have moved, and a few tests that never reach the branch they name.
3. One function per input row in hooks, atif, frontmatter, globpattern and delegatestore, where a table would do.
4. 435 lines of tests plus three fuzz programs that test the test doubles.

## Findings

### 1. The hook concurrency test cannot detect serial execution (high)

`hooks/hooks_test.go:394-431`. Two hooks each `sleep 0.1`; the test fails only when `elapsed > 350ms`. Its own message says "serial would be ~200ms", so a serial runner passes. A slow shell spawn on a loaded host can still fail it.

Plan: rendezvous. Each hook signals arrival and waits for the other, with the hook timeout as the bound. Use the existing `commandHookRuntime` seam (`hooks/command_runtime.go:60`), as `hooks_covtest_test.go:25` does. Assert both completed. Proof: make the runner serial; the new test must fail and the old one must pass.

### 2. The dead-block-entry guard covers only four fixed events (low)

`hooks/exitcode_test.go:39-76` claims "every event the table marks BlockOnExit2" but iterates four hardcoded events and `continue`s when the flag is false. `hooks/exitcode.go:29-31` tells maintainers this test protects a future flip of UserPromptSubmit or PreCompact. It would not: the edit trips `TestExitBehavior_PerEvent` (`:17`), and once that list is updated nothing requires a runner that enforces the block. A newly fired event is in neither list.

Plan: replace both tests with one table of (event, blocks, run), where a blocking row must supply a runner and the runner must block. That makes the flip and its enforcement one edit. The plugin package exports no event list (`agent/plugin/hooks.go:127` is unexported), so full exhaustiveness would need a production change; do not add one for this. Proof: mark PreCompact blocking in table and test without a runner; it must fail.

### 3. `FuzzJobstoreLifecycleProgram` is a 1,402-line unit test hidden from `make test` (high)

`jobstore/jobstore_program_fuzz_test.go:32`, `evenerfuzz`, row 57 of `scripts/fuzz/fuzz-targets.txt`. It runs a fixed scenario, repeats `cov_s4_jobstore_test.go`, `cov_w2tail_output_test.go`, `cov_w3sub_output_test.go` and the output tests, brings a third set of filesystem fault doubles, and often checks only `err != nil`.

Plan: move what looks unique into untagged tests: the Tail/Head/Grep seek, read and close fault table; the prune-through-hook table; the AppendBatch unmarshalable event; the short-write store case. Then delete the file and row. Confirm "unique" with `dev test-redundancy unique` before deleting.

### 4. Three contextmgr fuzz files are fixed scenarios (high)

- `contextmgr/manager_lifecycle_program_fuzz_test.go:29,375` (722 lines): input becomes a hex token (`cmgpToken`, near `:625`). Rows 147 and 148.
- `contextmgr/global_tails_fuzz_test.go:19` (206 lines): discards results at `:73,:79,:150,:154-157`.
- `contextmgr/task8_strategy_fuzz_test.go:32` (304 lines, untagged): three bytes steer a near-fixed program.

Move to untagged tests first: the summarizer prompt contents (`cmgpCheckSummarizerBehavior`), strategy constructor error on a blocked log path, best-effort AfterAction append, no second route after a non-fallback error, log persistence across a strategy restart, a single orientation marker, cheap-model routing. Then delete all three files and rows 147, 148, 317 and 448. Keep `FuzzCheckpointExtract`, the `FuzzCtxmgr*` and `FuzzFc1*` targets and the three rapid models; they have real inputs and oracles.

### 5. `FuzzHookRunnerProgram` repeats the hooks unit tests (medium)

`hooks/runner_program_fuzz_test.go:38`, 872 lines, `evenerfuzz`, row 150. A mode byte picks a scripted scenario. Unique: environment scrub and command plan, canceled-context hook, unmarshalable ToolInput, `NewRunner` through the public client, blank SessionStart kind meaning startup. Move those, delete the file and row. Keep rows 149 (`FuzzParseHookOutput`) and 369 (`FuzzMatchTarget`).

### 6. Test doubles are tested method by method, twice (medium)

`agenttest/env_deny_test.go` (435 lines, 20 tests) and `agenttest/program_fuzz_test.go:20,242,348`, `agenttest/global_tails_fuzz_test.go:12`. `DenyEnv` is widely used and stays. Its tests at `:183-435` re-derive the double's own hash rule and then assert it. The fuzz programs do it again for DenyEnv, the scripted adapters and FakeClock.

Plan: keep determinism (`:13`), touches-no-filesystem (`:65`), rune boundary (`:167`), and all FakeClock and Script unit tests. Delete the rest and rows 160-163.

### 7. Smaller fuzz programs in goal (low)

`goal/lifecycle_program_fuzz_test.go:15` (113 lines, row 173): input is used only as strings; it repeats `goal/goal_test.go:11,48,143,273,297`. Delete after a uniqueness check. Fold `goal/goal_covtest_test.go:8,35` into `goal_test.go`. Keep `FuzzGoalStoreTerminalPersistence`.

### 8. `hooks_test.go`: about 60 one-row tests (medium)

2,276 lines, no `t.Parallel()`. Most tests are "add one shell hook, run one event, check one routed field". Fold by runner:

| Table | Current sites in `hooks/hooks_test.go` |
|---|---|
| PreToolUse decisions | 534, 559, 976, 991, 1006, 1022, 1036, 1051, 1069, 1086 |
| Output routing | 1101, 1118, 1130, 1144, 1156, 1366, 1381, 1396, 1411, 1422, 1506 |
| `continue:false` | 524, 1617, 1627, 1642, 1656, 1761, 1776 |
| Matcher subject | 460, 479, 1672, 1792, 1819, 1844, 1878, 1897, 1923, 2142, 2185, 2199, 2227 |
| PostToolBatch | 1998, 2010, 2024, 2040 |
| Summary and Validate | 2056, 2069, 2082, 2120, 2130 |

Direct duplicates:

| Remove | Survivor |
|---|---|
| `:976` deny with reason | `:534`, same JSON and assertions |
| `:1506` tool failure feeds the model | `:1381` |
| `:681` PreToolUse deny parse | `:702` |
| `:352`, `:377`, `:1170`, `:1185` matcher behavior | `matcher_test.go:5` plus one integration row |
| `:1244` invalid matcher | `recursion_test.go:62` and `:91` |
| `cov_s5_hooks_test.go:88` ("must not panic", no assertion) | `:1819` |
| `clientadapter_test.go:17` (asserts nothing) | `:32` |

Also fix `:101`, `:1477` and `:1494`, which match message text; assert the timeout or failure state.

### 9. delegatestore: tests that never reach the branch they name (high)

`delegatestore/store_covtest_test.go`:

- `TestStoreRecoverReadFailure` (`:507`) closes the handle, so `initializeOrRecover` fails at `Stat` (`store.go:175`) and never reaches `ReadFile` (`:183`). Its `chmod 0` does nothing.
- `TestStoreRecoverSeekEndFailure` (`:480`) also stops at `Stat`; the body accepts any error as "also acceptable coverage". The `Seek` at `store.go:219` is untested.
- `TestOpenStatFailure` (`:334`) tests opening a directory. Its comment says the stat failure is hard to reach.
- `:620` claims a cloneState failure and checks only for no error. `:647-651` documents a test that does not exist.

Plan: rename `:334` to what it proves. Replace `:507` with a live handle plus an unreadable path (`testperm.RequireUnreadablePathEnforced`). Replace `:480` with a real seek fault only if one can be injected without a new production seam; otherwise delete it and leave the arm visibly uncovered.

### 10. `store_covtest_test.go` as a whole (medium)

745 lines, 34 tests. `:362,:390,:412,:433,:457` share one setup and differ by the failing operation: one fault table. `:78,:95,:712`: one closed-store table. `:17` and `:729` both test short write: merge. `:112,:178` overlap `store_test.go:276`. `:266-:324`: one decode table. Move survivors to `store_test.go`; keep `:147` (truncate failure during rollback) and `:565`.

### 11. Dead parameter in `decodeLog` (medium)

`delegatestore/store.go:301` takes `tolerateUnterminatedTail`. Production passes `false` at `:77` and `:204`; only `store_covtest_test.go:287,:655,:680` pass `true`. Drop the parameter, the tolerant branch and those three tests. Real torn-tail recovery is covered by `store_test.go:350,:396,:443`. Update the comment at `read_events.go:276`.

### 12. Test-only production symbols in jobstore (low)

- `OutputMatcher.Regexp()` (`jobstore/watch.go:112`): callers are `jobstore_covtest_test.go:11,:20` and the program fuzz `:334`.
- `writeOutputMetaFile` and `writeOutputMetaFileFs` (`jobstore/output.go:1134,:1138`) and `readValidOutputMeta` (`:1428`): only tests call them; the comment at `:1425` says so.

Delete `Regexp` and its test. Move the wrappers to a `_test.go` helper; the move is about even in lines and takes them out of the product.

### 13. Fold rejection tests (medium)

`delegatestore/fold_covtest2_test.go` (399 lines, 28 tests) checks one rejected event per function by error substring. None checks that state is unchanged. The package has 72 `strings.Contains(err.Error()` sites. `:171,:240,:262,:296,:314,:392` repeat cases in `fold_test.go`; `:360` repeats `fold_cov_test.go:78`.

Plan: one table in `fold_test.go` of (setup, event). Each row asserts an error and deep-equal state before and after. Each row must be one mutation away from a valid event, otherwise dropping the text match would let a row pass for the wrong reason. Keep the rows for `:194` and `:217`.

### 14. Per-kind clone tests (low)

`delegatestore/store_test.go:17` and `:522` are covered by `envelope_kind_table_test.go:286` `TestCloneEventIsolatesEveryKind`, which populates every kind and rejects shared storage at any depth. Delete both. `store_clone_covtest_test.go:10` is a real AppendBatch test under a wrong name; move it to `store_test.go`.

### 15. contextmgr compaction tests: adopt the helpers that exist (medium)

- `emitSpy` (`contextmgr/unknown_window_default_test.go:29`) and `bulkHistory` (`:64`) exist, yet 25 `emitFn := func` closures are written by hand in the package. There are three no-op emitters.
- `compact_test.go:29` and `:56` are the same below-trigger test. `:283,:326,:360,:408,:439,:458` each run ForceCompact and check one facet. `:83,:124,:162` and `compaction_kind_test.go:111` overlap the same way.
- Comments are stale: `context_strategy_test.go:32` and tests in `compact_test.go` cite an 80% threshold; the default trigger is 90% (`compaction_policy_test.go:58`).

Plan: move `emitSpy`, `noopEmit` and `bulkHistory` to `testhelpers_test.go`, use them everywhere, fold the ForceCompact group into one table over client/no client and history shape, and fold below-trigger into one test asserting unchanged history and no events. Keep the row "a pre-existing short summary is not reported" (`:458`).

### 16. Checkpoint duplicates and a weak assertion (medium)

- `compaction_kind_test.go:14` repeats `checkpoint_test.go:14` with the same history.
- `checkpoint_test.go:45` is covered by `:435`; `:774` is covered by `:410`.
- `checkpoint_test.go:59` includes an apply_patch edit of a test file but never checks that file is listed. `:596` covers the patch path; delete `:59`, or assert all files.
- `:926-:1140`, the shed-order tests, share one shape and can be a table.

### 17. Digest tests that never look at the digest (medium)

`contextmgr/cov_w3sub_context_manager_test.go:30` says it drives the communicate, truncation and steering arms; `:66` says it drives the 80k cap marker. Both assert only that a SUMMARY turn came back. Breaking any digest arm leaves them green. The prompt assertion exists only under `evenerfuzz` (finding 4).

Plan: capture the request in the scripted client. Assert that the two message tokens and steering token are present, that the 300-character result is shortened, and that the capped prompt stays under its limit and drops later content. Do this before finding 4's deletion.

### 18. Partner-message setup repeated (low)

`contextmgr/compaction_partner_messages_test.go` builds a client by hand 26 times although `partnerTestManager` (`:47`) exists. `:242,:265,:282` differ only by the older summary string. Let the helper take an adapter and profile; fold the three into a table. Keep every behavior.

### 19. atif: 1,898 lines around one function (medium)

`atif/atif_test.go`, 32 tests, none parallel. Fold system-kind steps `:624,:687,:782,:1621,:1785` into a table; merge WebSearch `:902` and `:1485`; table the provider-handle tests `:1528,:1566`; share a builder between `:172` and `:393`. Add small call and result entry builders and compare whole expected steps. `cov_s5_atif_test.go:43` repeats the tool-result cases; fold `:11,:23` into `atif_test.go`.

### 20. artifactstore covtest repeats store_test (medium)

`artifactstore/store_covtest_test.go`, 154 lines, 8 tests. `:14,:106` are covered by `store_test.go:15`; `:41` by `:148`; `:57,:71,:133` by `:53` (`:71` and `:133` are the same unregistered-ref case); `:86` by `:67`. Move `TestNewStore_MkdirTempError` (`:27`) and delete the file.

### 21. globpattern: three files for one table (low)

`expand_classtest_test.go` (211 lines) is rows for `TestExpand` (`expand_test.go:8`), each with its own loop. `expand_covtest_test.go` (130 lines) tests private scanners; `:60` "NestedBraces" uses input without braces. `:167` repeats `expand_test.go:54`. Fold as Expand rows; keep depth limit (`:151`).

`expand_fuzz_test.go:9-24` documents a "confirmed behavior gap" that `Expand("*.[{a,b}]")` expands. `expand_test.go:23` pins the opposite. Correct the comment.

### 22. installid contention test cannot fail on contention (medium)

`installid/lock_unix_covtest_test.go:76`. When `contended` is false it only calls `t.Log`. The caller uses that flag to choose waiting over failing. Make it `t.Fatal`: the file is Unix-only and both supported platforms report contention. Also `:11` is covered by `:57`, and `:70` ignores the Release error. The fault doubles in `installation_id_covtest_test.go:36,:84,:112,:129` are worth keeping; rename the files and remove afero from them as part of G7.

### 23. jobstore coverage-wave files (medium)

`cov_s4_jobstore_test.go` (656 lines) is good fault coverage under a wave name; `:568,:638` check only `err != nil` and should use `errors.Is` against the injected error. `cov_w2tail_output_test.go` (189) and `cov_w3sub_output_test.go` (240) overlap on pending-metadata validation (`:106,:136` against `:46`); the empty-path case is at `cov_s4:264` and `w2tail:177`. Split s4 into `store_fault_test.go` and the output tests; merge the others into one output-metadata table.

### 24. A 129 MiB journal line in the default suite (medium)

`delegatestore/journal_line_test.go:15` writes, folds, scans and pages one 129 MiB batch. Its comment says the width exceeds the largest budget the scanners have used. The sibling `jobstore/journal_line_test.go` uses 25 MiB for the same contract. `DefaultMaxLineBytes` is now `math.MaxInt` (`read_events.go:22`), so the width guards against a cap returning at exactly 128 MiB.

Plan: assert the default limit is unbounded, and use a line a few times wider than the 4 MiB page budget for the carry-across-reads behavior. Trade-off: a new hard-coded cap between the two widths would no longer be caught by the data test. Measure before deciding.

### 25. Parallelism (medium)

testing.md requires agent tests to be parallel by default. atif, clock, foldcache and installid have none; hooks_test.go has none; contextmgr has 92 calls for 353 functions. The state is local, apart from the `t.Setenv` tests (`hooks/hooks_test.go:218`, `hooks/sandbox_test.go:23-26`) and the opt-in evals. Add it package by package after the folds, checking package-level seams first.

### 26. Names and comments (low)

Files named by coverage wave: `cov_*`, `*_covtest*`, `*_coverage_test.go`, `task8_*`, `global_tails_*`. Test names such as `TestCov_*`, `TestW3Sub_*`, `TestW2Conc_*`. `delegatestore/store_covtest_test.go` has about 35 comment lines citing production line numbers. `context_manager_coverage_test.go` and `forcecompact_doublelayer_seqfuzz_test.go` cite `context_manager.go`, which does not exist. Rename in the same PR as each fold:

| File | Destination |
|---|---|
| `context_manager_coverage_test.go:16-101` | `pressure_test.go` |
| `:111-:221` | `elicit_test.go` |
| `:276,:286` | `fork_summarize_test.go` |
| `cov_s5_strategies_test.go` | strategy tests |
| `cov_w3sub_context_manager_test.go` | `summarize_fold_test.go`, `checkpoint_test.go`, `manager_test.go` |

### 27. Three rapid models repeat one another (low)

`contextmgr/compaction_seqfuzz_test.go:82`, `maybecompact_fc1_seqfuzz_test.go:48`, `forcecompact_doublelayer_seqfuzz_test.go:117`. The user, note, edit, read and communicate operations and the marker, orphan-result, dangling-call and token-survival invariants are copied, about 100 lines per model. Embed one history model that owns the shared operations and `checkInvariants`; each test keeps its compact step and extras (measurement op and pressure bound; layer-1 checks and token pruning). Three real callers. Keep the test names and rows 389-391.

### 28. frontmatter and foldcache cleanup (low)

`frontmatter/frontmatter_test.go:9,:30,:44,:249,:295,:309,:324,:342,:355,:373` are single-input Parse tests: one table. `:91,:112` match error text. `foldcache/foldcache_test.go:82,:117` hand-write `indexByte` and `itoa`; use `bytes.IndexByte` and `strconv.Itoa`.

## Recommended sequence

1. Oracle fixes: findings 1, 2, 9, 17, 22.
2. Fuzz programs: move the unique cases, then delete with registry rows (3, 4, 5, 6, 7). One PR per package. Finding 17 lands before 4.
3. Dead code: 11, 12.
4. Duplicates and tables per package: 10 with 13 and 14; 8; 15 with 16 and 18; 19; 20; 21; 23; 28. Rename files in the same PRs (26).
5. Parallelism (25), then 24 and 27.

Every deletion PR runs `dev test-redundancy` on the removed tests and shows one seeded mutation per named survivor. Fuzz removals update `scripts/fuzz/fuzz-targets.txt` in the same PR, and any matching ignore, floor or budget row.

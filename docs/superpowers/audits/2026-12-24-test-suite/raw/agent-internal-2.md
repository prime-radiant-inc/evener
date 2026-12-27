# agent-internal-2: agent/internal tool, jobstore, worktree, sessionlog and small packages

130 files, 40,313 lines. Read-only audit; no tests, builds or benchmarks were run. Line estimates are estimates.
Paths are relative to `agent/internal/` unless they start with `agent/`, `scripts/` or `internal/`.

## What was read

| Area | Coverage |
|---|---|
| tool/repair | All test files in full (last ~100 lines of `repair_test.go` excepted). Production `explain.go` outlined only. |
| tool | `definitions_test.go`, `registry_test.go`, all `breaker*`, `cov_*`, `*covtest*`, `apply_patch_sandbox`, `parse_once`, `grep_cap`, `image_result`, `package_union_fuzz` in full or nearly so; `apply_patch_test.go` nearly all; `registry_program_fuzz` most. Function outlines only: `coalesce`, `structured`, `search_notes`, `read_file_hints`, `schema_clone`. Start only: `definitions_program_fuzz`, `apatch_fuzz`. Not opened: benches, synthetic call id. |
| jobstore | `store_incremental_test.go` (except a few gaps and the last ~140 lines), `output_test.go`, `output_meta_publish`, all `cov_*`/`*covtest*`, `package_union_fuzz`, `watch_oracle_demo` read. `read_events`, `store_test` partly read. Everything else (watch, snapshot_fd, page, visible, torn_suffix, lost_tail, handoff, seqfuzz, task8, persistence and lifecycle fuzz, diagnostics) by function outline or file header only. |
| worktree | `predicates_test.go` most, `sidecar_test.go` most, `program_fuzz` partly, `marker` partly, `porcelain` partly. Others by outline. |
| sessionlog | First 440 lines of `sessionlog_test.go`, `cov_s5`, `package_union_fuzz`. Others by outline. |
| modelavailability, linecap | First ~200 and ~150 lines. |
| pdfslice, runetrim, sysmsg, liveeval, toolname, turnwindow, lineend, mountinfo | Function names only; sizes are small and names are topical. No findings claimed. |

## Inventory

Whole-package counts, which can include files outside this slice.

| Package | Test functions | `t.Parallel()` calls | Test lines |
|---|---|---|---|
| jobstore | 370 | 67 | 18,428 |
| tool (without repair) | 260 | 75 | 11,392 |
| worktree | 104 | 35 | 3,810 |
| sessionlog | 23 | 8 | 1,435 |

Largest files: `jobstore/store_incremental_test.go` 3,011; `tool/repair/explain_oneof_review_test.go` 2,042; `tool/definitions_test.go` 1,806; `tool/registry_test.go` and `tool/apply_patch_test.go` 1,753 each; `jobstore/output_test.go` 1,399; `tool/repair/explain_oneof_test.go` 1,211.

Healthy, leave alone: `tool/registry_schema_closed_test.go`, `tool/apply_patch_sandbox_test.go`, `tool/registry_grep_cap_test.go`, `tool/image_result_test.go`, repair `json_*` tests, `jobstore/output_fault_test.go` harness, and `jobstore/output_meta_publish_test.go` (its eight `time.Sleep` calls are inside `synctest` bubbles, so they cost no wall time and are not a flake risk).

## Findings

### agent-internal-2-1 (high) oneOf explanation tests: 128 copy-paste functions with hand-fed validator locations

`explain_oneof_review_test.go` has 78 tests and 79 `ExplainSchemaError` calls; `explain_oneof_test.go` has 50 tests and 54 calls. Each builds the same `params{properties{opts{oneOf}}}` shell, then hand-writes the instance and keyword locations. 71 `notMsg(..."Example:")` lines check only that no example appears.

- The locations are often impossible. `NumericExamplePreservesFractionalMinimum` (:412) passes `opts{n:1.0}`, which satisfies its only branch (`required n`, `minimum 0.5`), yet claims `oneOf/0/required` failed. `ExampleOmittedWhenMinPropertiesUnmet` (:696) has args that satisfy `required: a` and really fail `minProperties`.
- Nothing in these files checks that an emitted Example validates. That property test exists at `agent/session_tool_repair_issue621_test.go:649`.
- Same params, args and location twice: `NestedBranchExampleHonorsConst` (:280) and `ConstOnRequiredPropertyNamed` (:1948); `NestedOneOfBehindAnyOf` (:1770) and `ExampleOmittedWhenApplicatorTraversed` (:1973); `NestedBranchConstraintWinsOverEnclosingEnum` (:52) and `NestedBranchExampleHonorsBranchEnum` (:272); in the other file, :84 and :706 share inputs.
- `agent/session_tool_repair_issue621_test.go` re-proves about 16 of the same schemas end to end; `agent/session_tool_repair_nested_oneof_test.go` another five.

Plan: one table (`name, opts, args, wantExample, wantNames`) in `explain_oneof_test.go`, driven through the real validator as `branchEnumValidate` in `explain_branch_enum_test.go` already does, with one shared assertion that every emitted Example validates. Merge exact pairs. A row whose args really pass validation gets failing args, or is dropped if none exist. Keep the end-to-end tests for wiring only. Rename away the "review" file. Net about -1,900.

### agent-internal-2-2 (medium, product refactor, needs Jesse's go-ahead) explain.go hand-implements a JSON Schema validator

`explain.go` is 3,736 lines. Roughly lines 2255-3690 generate a candidate example and re-check it with private code for enum, multipleOf, bounds and combinators. The only production caller, `agent/session_tool_repair.go:247`, holds the compiled schema. The nineteen rounds of review fixes in the tests are each one more keyword this private validator got wrong.

Proposal: build a simple candidate, validate it with the real library, and omit it on failure. The open design point is scope: the Example covers one container, so it must be validated against that container's subschema or substituted into the arguments and checked at that location. Do finding 1 first so the table guards the change. Net about -1,400 production lines plus the rows that pin individual omission reasons.

### agent-internal-2-3 (medium) `package_union` fuzz targets ignore their input and mostly assert nothing

`FuzzToolPackageUnion`, `FuzzJobstorePackageUnion` and `FuzzSessionLogPackageUnion` all take `_ uint8` and run a fixed script, so every fuzz execution repeats the same work. Tool and jobstore call helpers and throw the results away (`_ = seekLineSequence(...)`, `_, _ = readOutputViewForFile(...)`; 29 discarded-result lines in the jobstore file). They move coverage numbers without checking behavior.

They also keep test-only seams alive in production: `compileSchemaWith` (`tool/registry.go:1621`, production passes nil, nil), `writeOutputMetaFileFsSyncMarshalDir` (`jobstore/output.go:1153`, production passes `json.Marshal`), and `SessionLog.marshal` (`sessionlog/sessionlog.go:46`). AGENTS.md allows a seam only with a behavior test that cannot reach the failure otherwise.

Plan: move the few real assertions (prefix hash mismatch and open fault, missing executor, unmarshalable state) into ordinary tests, delete the three targets with their `scripts/fuzz/fuzz-targets.txt` rows, and inline the seams. Recompute the agent coverage floor by hand. Seven sibling `package_union_fuzz_test.go` files exist outside this slice. Net about -420.

### agent-internal-2-4 (high) Tests that cannot fail

- `tool/breaker_repetition_hash_test.go:84` and `:48` check that output lacks `"repeated"`. The nudge (`tool/breaker.go:378-395`) says "received the identical result N times. Stop repeating." and never contains that word. `TestBreakerDistinctOutputsDoNotTripTheRepetitionNudge` has no other assertion, so it passes even if every distinct body is nudged.
- `jobstore/store_cursor_covtest_test.go:103` `TestAdvanceCursorLocked_SeekError` ends in `_ = err` and has no assertions.

Plan: delete both breaker dispatch tests in favor of `TestBreakerDispatch_ChangingBodyIsNeverNudgedOrParked` (`breaker_dispatch_test.go:304`) and `TestBreakerDispatch_IdenticalSuccessBodyNudgesEveryRepeat` (:206); keep the pure hash test. Delete the seek test, or assert the outcome of an offset past EOF. Net about -90.

### agent-internal-2-5 (medium) Coverage-wave, task and review labels in file and test names

Fourteen files: `tool/cov_s4_tool_test.go`, `tool/cov_w3sub_apply_patch_test.go`, `tool/cov_w2tail_apply_patch_test.go`, `tool/tool_covtest_test.go`, `tool/breaker_covtest_test.go`, `tool/repair/explain_covtest_test.go`, `tool/repair/explain_oneof_review_test.go`, `jobstore/task8_output_recovery_fuzz_test.go`, `jobstore/store_cursor_covtest_test.go`, `jobstore/output_snapshot_covtest_test.go`, `jobstore/output_window_covtest_test.go`, `jobstore/output_window2_covtest_test.go`, `sessionlog/cov_s5_sessionlog_test.go`, `jobstore/watch_oracle_demo_test.go`. Outside the slice but in the same packages: `jobstore/cov_s4_jobstore_test.go`, `cov_w2tail_output_test.go`, `cov_w3sub_output_test.go`, `jobstore_covtest_test.go`.

Comments cite production line numbers ("line 316-317" in `output_window_covtest_test.go`) and review history. `failingStatFs` (`output_snapshot_covtest_test.go:76-102`) hand-delegates twelve methods where embedding `afero.Fs` needs one.

Verified redundant: `sessionlog` `TestCov_AppendToDisk_MkdirError` (survivor `TestSessionLog_AppendFailureDoesNotAddEntry` :140) and `TestCov_Append_PersistsAndReloads` (survivor `TestSessionLog_Persistence` :61); `watch_oracle_demo_test.go`, which says itself that `FuzzOutputMatcher` checks the same property (move its seeds there if missing).

Plan: fold the rest into topic files, five `ReadWindow` guards into one table, drop line-number comments. Renaming `FuzzTask8OutputRecovery` also means updating `scripts/fuzz/fuzz-targets.txt:318`; it has no checked-in corpus. Net about -330.

### agent-internal-2-6 (medium) explain_covtest duplicates golden tests

35 tests, of which only five call `ExplainSchemaError`; the rest poke private helpers. `ParseExcerpt_*` repeats the exact-string `ExplainJSONError_*` tests in `explain_test.go`; `ContainerPathMissingField`, `RequiredList` and `PresentFieldWithContainerPath` repeat the golden array-item and nested-property tests; `NoInstanceLocation` repeats the unknown-field fallback.

Plan: keep `FormatEnumValues`, `SchemaInt`, unparsable constraint and minLength (as a row of the constraint-class table); delete the rest after a mutation check per helper. Net about -430.

### agent-internal-2-7 (medium) definitions_test pins tool-description prose

63 `strings.Contains` calls, many over model-facing copy, against testing.md's "Copy Is Not a Test Oracle". Whole tests: :391, :440, :801, :828, :1028, :1350, :1750, :1786. Partly: :335, :401, :859, :1105, :1226.

Plan: delete the prose-only tests. Keep structural checks such as :1768, which verifies a description never names a tool that is absent. Whether a prompt teaches the right thing belongs in the opt-in evals. Net about -170.

### agent-internal-2-8 (medium) definitions_test repeats schema-shape checks per tool

Strictness, `additionalProperties`, "removed parameter stays gone", defaults and enums are asserted tool by tool. Shell mode is checked at :57, :165 and :1579; grep defaults at :1226, :1254 and :1579; `DefJobWatch` has six tests; :1431 and :1444 are near-clones; :1455 is a subset of :1279.

Plan: one table over the list already used by `TestAllBuiltinParametersCarryDescriptions` (:1326), extended to the definitions it omits (`DefToolSearch`, `DefMemoryRead`), with columns for strict, required, enums, defaults and forbidden parameters. Net about -500.

### agent-internal-2-9 (medium) apply_patch success and rejection cases are one table written many times

About 25 success tests repeat seed, patch, apply and read back, usually with `Contains`. Confined traversal is covered by :495, :542, two tests in `cov_w3sub`, one in `cov_w2tail`, and `apply_patch_sandbox_test.go:136`. `TestPatchMissWithChangedFirstLine` (:653) and `TestPatchMissBoundsCandidateContext` (:866) spend about 440 lines largely on error wording. The `cov_w3sub` filesystem-error tests check only `err != nil`, not that the source survived.

Plan: `{name, orig, patch, want}` with exact file content; one mismatch table over `PatchMismatchError` fields; one traversal table over add, update, move and delete that also asserts nothing landed outside. Net about -650.

### agent-internal-2-10 (medium) registry_test boilerplate and overlapping truncation tests

The package has 80 `RegisteredTool{` literals and 112 `ExecuteCall(` calls in tests. `registerTextResultTool` (:550) and `executeTestTool` (:561) already cover most truncation cases, but :508, :831, :860 and the RequireComplete group hand-roll the setup. :508 repeats the tail row of the :593 table plus a size bound. :354-:425 check prose for the gates that `TestRegistry_MarksPreExecutionRejections` (:1585) proves through `Rejected`.

Plan: use the two helpers, fold :508 and :860 into the :593 table (keeping kept-head and kept-tail assertions), fold the gate tests into :1585 with a check that the error names the bad field. Keep `CharsFirstThenLines`. Net about -350.

### agent-internal-2-11 (medium) store_incremental_test.go holds two topics and nine filesystem fakes

3,011 lines, over the ~2,500 guide. Lines 1-1,290 cover the tail cursor; the rest covers `CommittedJournal`. The open, disable-sync and defer block appears 16 times, and the open, truncate, close sequence at least four times (LaggedName, StaleLargerStat twice, BlindPreStat). `countingFs`/`handleCountingFs` differ only in which open they wrap; `staleStatFs`/`frozenStatFs` differ in whether the handle lies too; `preStatBlindFs` and `unreachableHandleFs` also override handle `Stat`.

Plan: move the boundary tests to `committed_journal_test.go`; add `openMemStoreFs`, `mustCommitted` and `truncateJournal` helpers; merge the counting pair, and the stat fakes into one with name and handle hooks. No test is removed: the append-after-truncation variants differ in which evidence survives. Net about -350.

### agent-internal-2-12 (medium) output_test store setup and pending-metadata recovery

The package has 69 inline output-open blocks; `output_test.go` has 39 `OpenOutput(path` calls. Head and Tail have mirrored basic, truncate, negative and zero tests (:230-:361, :1129-:1143). Grep has eleven one-shot tests (:1175-:1390). Three pending-metadata recoveries (:907, :953, :999) differ only in bytes. Pending rejection is checked at :1045 and :1074 here, again at the helper level in `cov_w2tail_output_test.go:136` and `cov_w3sub_output_test.go:46`, and with discarded results in the union fuzz target. Most stores are never closed, although `Close` stops a background publish timer.

Plan: `newOutput(t, cap, chunks...)` that registers Close, then tables for Head/Tail, Grep and pending recovery. Keep the `cov_w3sub` arms as the rejection table, since some have no public-path twin. Net about -450.

### agent-internal-2-13 (low) ReadEvents and ScanEvents wrapper tests are copies

`ReadEvents` is one line over `ScanEvents` (`jobstore/read_events.go:116-118`), which is `ScanEventsFrom` at zero (:132). Missing file, trailing partial and mid-file corruption are tested twice with identical content: :57/:230, :67/:240, :119/:257.

Plan: drop the three `ScanEvents` copies; survivors are the `ReadEvents` versions, which run the same code. Net about -45.

### agent-internal-2-14 (low) worktree clones and fixture repetition

- `predicates_test.go:753` and `:900` build the same bare remote plus scratch clone in about 18 identical lines. :900 also asserts everything :753 does about `Merged` (merged, remote target ref) as its sanity check.
- Four `Merged` arms differ only in git commands (:324, :351, :372, :403).
- `sidecar_test.go:33` is contained in :51; :145 and :473 both pin the filename encoding.
- `program_fuzz_test.go:198-320` replays the `Merged` propagation cases with scripted runners; the fuzzed strings only change labels.

Plan: `remoteOnlyMerge` helper, a table for the four arms, fold the sidecar twins. Keep :900 as the survivor. Net about -170.

### agent-internal-2-15 (low) breaker ledger and dispatch near-clones

Fail and repeat ledger tests come in pairs (different args, interleaving, eviction, concurrency). `IntentOnlyChange` and `IntentAndFormatting` in `breaker_semantic_test.go` (:39, :63) differ only in formatting. Bypass is tested at `breaker_dispatch_test.go:390`, :419 and `breaker_semantic_test.go:202`. Nudge text is copied verbatim into the test (`breaker_dispatch_test.go:16-23`) although `IsBreakerNudge` and `Rejected` exist.

Plan: tables for ledger and fingerprint pairs; use the predicates. Keep one check that the count appears in the nudge, since that is data. Net about -220.

## Recommended sequence

1. Finding 4: the tests that cannot fail. Small and independent.
2. Findings 3 and 5: union targets, seams, labels. Recompute the agent coverage floor once.
3. Finding 1, then 6. These set up finding 2 if Jesse wants it.
4. Findings 8, 7, 10 and 9 in the tool package, one PR each.
5. Findings 12, 11 and 13 in jobstore.
6. Findings 14 and 15 when nearby code is next touched.

Each removal PR should run `scripts/ops/test-inventory.sh` before and after and use `evener-dev dev test-redundancy` with the seeded mutation named in the finding.

## Noted, not filed

- `jobstore.DecodeJournalEvent` (`jobstore/store.go:1299`) is an exported mutable variable reassigned only by tests, here and in two `agent` tests. It forces `store_incremental_test.go:666` to stay serial.
- `testperm` lives under `cmd/evener-hub/internal`, so the `agent` module cannot import it. The uid checks at `tool/cov_w3sub_apply_patch_test.go:74` and `worktree/sidecar_test.go:832` cannot adopt it without moving the package.
- No reachable product defect was confirmed.

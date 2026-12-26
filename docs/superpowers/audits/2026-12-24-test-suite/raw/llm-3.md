# llm-3

Slice: 110 test files, 35,500 lines, about 940 Test/Fuzz/Benchmark functions, in `llm/`, `llm/registry/` and `llm/providers/{responses,tokenauth,wirecapture}`. Paths are relative to `llm/` unless noted. All line deltas are estimates. No test, benchmark or build was run: every claim comes from reading, grep and counting scripts.

## What was read

- In full: `registry/instances_test.go`, `resolve_test.go`, `disabled_test.go`, `disabled_replay_test.go`, `golden_test.go`, `overlay_test.go`, `astra_test.go`, `codex_roster_test.go`, `catalog_cache_test.go`, `launch_credential_command_test.go`, `auth_fingerprint_store_test.go`; `token_count_test.go`, `retry_ratelimit_budget_test.go`, `retry_deadline_test.go`, `retry_after_floor_test.go`, `ratelimit_test.go`, `ratelimit_fuzz_test.go`, `reasoning_effort_test.go`, `stream_generate_formal_test.go`, `stream_generate_passthrough_commit_test.go`, `stream_generate_coverage_fuzz_test.go`, `stream_retry_fuzz_test.go`, `response_idle_review_test.go`; `providers/responses/strict_optional_test.go`; `providers/wirecapture/astra_test.go`.
- Sampled: `registry/load_test.go`, `instance_resolve_test.go`, `schema_test.go`, `config_file_io_test.go`, `compaction_threshold_test.go`, `ollama_url_validation_test.go`, `credential_json_test.go`; `stream_generate_test.go`, `stream_generate_partial_test.go`, `stream_accumulator_test.go`, `retry_util_test.go`, `retry_fuzz_test.go`, `stream_retry_test.go`, `responses_continuation_test.go`, `sse_test.go`, `usagelimit_test.go`, `types_test.go`; `providers/responses/stream_terminal_test.go`, `providers/tokenauth/copilot_test.go`, `providers/wirecapture/wirecapture_test.go`; the token-count dispatch and continuation fuzz files.
- Not opened beyond function names, line counts or grep hits: the remaining files, among them `providers/tokenauth/gcpadc_test.go` and `codex_test.go`, `providers/responses/stream_toolstate_test.go` and `transport_test.go`, `registry/prune_test.go`, `derive_test.go`, `env_test.go`, `write_test.go`, `modelsdev_test.go`, the refresh and layer files, and the smaller token-count files. Absence of a finding there means nothing.
- No product defect was found. No timing data for `llm` was available, so the "slow" finding is an iteration count, not a measurement.

## Health

The behavior coverage is strong: golden resolves, wire captures, a differential test for the disabled replay, and fuzzers with real oracles. The cost is repetition. The two biggest registry files grew one regression at a time, so a config, a listing loop or a gate assertion is pasted dozens of times. The `llm` root package replays 271 ordinary tests a second time through a fuzz target that ignores its input. Warning and error prose is a common oracle, which `docs/developing-evener/testing.md` forbids.

## Inventory of the large files

| File | Lines | State |
|---|---|---|
| `registry/instances_test.go` | 2,636 | five topics, over the 2,500-line guide, most repetition |
| `registry/resolve_test.go` | 1,950 | five topics, web-search gate loop pasted five times |
| `token_count_test.go` | 1,865 | image and thinking cases want tables |
| `stream_generate_test.go` | 1,468 | setup repeated, 17 tests replayed by fuzz targets |
| `providers/responses/strict_optional_test.go` | 1,373 | good cases, repeated projection boilerplate |
| `registry/load_test.go` | 1,335 | acceptable; error table already good |
| `registry/disabled_test.go` | 1,261 | half is about Copilot connections |

## Findings

### llm-3-1. `FuzzRootScenarioReplay` runs 271 ordinary tests a second time and keeps them serial (high, cross-cutting)

- `all_tests_replay_fuzz_test.go:10-286` takes `_ uint8` and makes 271 plain `TestX(t)` calls plus one `t.Run` of `replayClientConfigEdges`. It has no build tag, so `go test` runs it as a seed.
- `client_config_edges_fuzz_test.go:228` already runs `replayClientConfigEdges` through its own target.
- 273 "Not parallel: FuzzRootScenarioReplay" comments exist repo-wide, 110 of them in 11 files here. Those tests cannot call `t.Parallel()` because of this file.
- Its registry row is `scripts/fuzz/fuzz-targets.txt:500`. Mutation cannot reach anything new.

Fix: delete the file and its row, delete the comments, and add `t.Parallel()` to each freed test that touches no package global. Every callee is a top-level Test, so each one is its own survivor. This is a test file, not gate tooling; the coverage floor (`scripts/coverage/coverage-floors.txt:34`, `llm 99.0`) is not a protected gate. About -290 lines for the file.

### llm-3-2. `FuzzStreamGenerateCoverage` is a third run, discards results, and needs a production seam (high)

- `stream_generate_coverage_fuzz_test.go:59-73` calls 15 tests that finding 1 also replays, so they run three times.
- Five scenarios after that assign `_, _ = runStreamGenerateCoverage(...)`: they execute lines and assert nothing about the outcome (one fails only if the adapter is called).
- Line 119 swaps `streamGenerateAccumulatedResponse`, a variable at `stream_generate.go:10` that only this file replaces. It exists to reach the `stepResp == nil` arm at `stream_generate.go:340`. `StreamAccumulator.Process` always sets a non-nil `final` on FINISH (`stream_accumulator.go:160-180, 309-361`) and the loop processes every event first (`stream_generate.go:264`), so production cannot reach that arm.

Fix: move the assertions that do check something (nil-result accessors, "accumulated response when FINISH omits it") into `stream_generate_test.go`; add real assertions for the nil-error ERROR event, the pre-cancelled context and the mixed passive/active tool case. Delete the file, its row (`fuzz-targets.txt:553`), and the seam. Remove the dead nil arm with it. About -110 lines.

### llm-3-3. Human wording is the oracle at 105 or more sites (medium, cross-cutting)

Counted by script: `resolve_test.go` 43, `instances_test.go` 24, `schema_test.go` 8, `instance_resolve_test.go` 6, `env_test.go` 6, the rest 3 or fewer. Multi-line comparisons are undercounted.

- `instance_resolve_test.go:318` pins a full sentence. `load_test.go:822` matches "cycle"; `schema_test.go:323,449` match "§14.1"; `types_test.go:60-64` checks the vocabulary inside an error.
- Structured answers already exist for many: provenance `gate/first-party` (`resolve_test.go:1349`), `Resolved.HostDerivedByRule`, `MissingReason`, `ErrOldSchema`, `ProviderLoadError`.

Fix: switch those sites to the structured field. Keep checks that a secret is absent, and checks on machine tokens such as a config key. Where only prose exists, compare the warning count with a clean control, as `instances_test.go:711` does. Do not add warning codes just for tests without a product use. About -60 lines.

### llm-3-4. `instances_test.go` repeats its config, listing loop and command stub (medium)

- The `[providers.gw]` / `openai-compatible` config is hand-concatenated in roughly 35 to 40 tests between 1024 and 2455.
- The loop that finds `gw` in `r.Instances()` is pasted at 1305, 1519, 1548, 1605, 1643, 1680, 1713 and 1819. `r.Instance("gw")` exists, and `TestInstanceMatchesItsRowInInstances` (2461) pins the two equal.
- The `valueexpr.ResetForTest` / `RunCommand` swap with a run counter is pasted at 1026, 1076, 1210, 1323, 1353, 1492, 1797, 1848, 1915, 2283, 2345.

Fix: use `r.Instance("gw")`; add one `gwConfig(lines ...string)` and one `stubCommand(t, out, err) *int` to `registry_helpers_test.go`. About -250 lines.

### llm-3-5. Credential expansion is tested many times over (medium)

`instances_test.go:1164, 1236, 1261, 1294, 1386, 1417, 2369` overlap the ten-row `MissingReason` table at 2413 and the `gap*`/`hdr*`/`envref` rows of `TestCredential_Order` (374).

Fix: extend the 2413 table with columns for source, header present and warning count; fold the overlapping tests into rows. Keep as rows: header dropped from the map, exactly one warning, a literal "Bearer" stays, the multi-word value. Keep 1757 (sorted warnings) as is. About -150 lines.

### llm-3-6. GCP ADC stored-value clones (medium)

`instances_test.go:711, 732, 752, 777, 802, 823` differ in the stored value, whether ADC exists, and which words the warning holds. One table of value, ADC present, expected source and extra-warning count covers them. `writeFakeADCFile` (700) should also replace the inline ADC writes at 98-106, 118-124 and 171-177. About -80 lines.

### llm-3-7. `LaunchMintsCredentialCommand` tests sit beside their own table (medium)

`instances_test.go:2096, 2116, 2138, 2161, 2192, 2214, 2233, 2584` are single cases of the table in `registry/launch_credential_command_test.go:53`. Move each distinct config in as a row; drop those that repeat a row. About -110 lines.

### llm-3-8. AuthFingerprint cases spread over four files (medium)

`instances_test.go:1121, 1887, 1913, 1948, 1977, 2005, 2067, 2256, 2490`, `auth_fingerprint_store_test.go:28, 39, 63, 86`, `credential_header_expansion_test.go:53` and `disabled_test.go:778-791`. Most build their own `mk` closure and compare two fingerprints. Fix: one `auth_fingerprint_test.go` with a table of two configs/environments and same-or-different. Keep the no-command-run case separate because it needs the stub. Move the unrelated tests out of `auth_fingerprint_store_test.go`. About -110 lines.

### llm-3-9. Single-shape disabled tests duplicate the pinned table (medium)

`TestModelDisabledPinnedVerdicts` (`disabled_replay_test.go:106`) checks both `modelDisabled` and `resolveOn` for 25 or more shapes. `disabled_test.go:48, 57, 66, 74, 115` and parts of `127, 141, 205, 273` repeat shapes.

Order matters: 273 (`TestResolve_AliasIgnoresOwnDisabledFlag`) has no pinned row. Add it first. Keep the `FindModel` assertions of 127, 141 and 205 in one small test, and keep 159 and 222. About -85 lines.

### llm-3-10. The exhaustive disabled replay repeats about 70% of its shapes (medium, slow)

`disabled_replay_test.go:63-75` loops 8 masks x 27 row states x 27 glob states = 5,832 shapes, two models each. `rowState` is read only when the mask keeps the layer (74), so distinct shapes number (1+3)^3 x 27 = 1,728. Fix: give each layer four states (missing, absent, disabled, enabled) and drop the mask. Same shapes, 3,456 instead of 11,664 `resolveOn` calls. About -3 lines.

### llm-3-11. Web-search gate assertions pasted five times (medium)

`resolve_test.go:1043-1051, 1166-1174, 1260-1268, 1409-1420, 1472-1480` hold the same case struct and loop. `instance_resolve_test.go:312` repeats the opt-in and stripped cases with exact prose. Fix: one case type and one `runWebSearchCases(t, r, cases)` helper (five callers) that checks `Caps.WebSearch` and provenance; keep every row. Reduce the 312 test to "ResolveInstance and Resolve agree". About -90 lines.

### llm-3-12. Vertex location tests and the alias-shape function want tables (medium)

- `resolve_test.go:624, 641, 660, 693, 705` differ in location and host source; assert `HostDerivedByRule` and `Transport.BaseURL` per row.
- `TestResolve_CrossProtocolAliasDerivesShape` (306-413) builds about ten registries in one function, so the first failure hides the rest. Together with 284, 419 and 444 it is a table of config, ref and shape.
- The comments at 295 and 421-426 contradict the assertions or each other.

About -110 lines.

### llm-3-13. Copilot live-routing cases share one setup (low)

`disabled_test.go:950, 977, 1012, 1064` each build `copilotTestRegistry`, apply `liveClaudeRow()` and resolve. One table of config override and expected protocol/endpoint. About -55 lines.

### llm-3-14. Split the registry files by topic (medium)

After the folds above, split `instances_test.go` (listing, credentials, GCP ADC, rename), `resolve_test.go` (web-search gate, transport/Vertex, alias shape, live facts) and `disabled_test.go` (move the Copilot connection tests at 630-1112 to `copilot_connection_test.go`). Pure moves in their own PR. 0 lines.

### llm-3-15. Image-token family tests want one table (medium)

`token_count_test.go:625, 650, 682, 771, 922, 999, 1354, 1375, 1480, 1496` each build the same image message (the literal occurs 16 times) and compare with one provider's estimate. Each pins a different precedence rule, so every one becomes a row: surface over protocol, family over surface, name fallback, generic gpt-oss, instance alias is not identity. Fold the detail tests 1020, 1038, 1056 and 1152 the same way. About -190 lines.

### llm-3-16. Estimator equivalence and thinking billing overlap (low)

- `EstimatorTargetsEquivalent`: `token_count_test.go:870, 1292, 1315, 1538` and `shape_media_test.go:55, 71` become one table of a mutation and equal-or-not.
- `BillsThinkingShapesByAdapter` (1195, 30 or more rows) covers 533, 586 and 720. Keep 489 and 511: they go through `ApplyTokenBudget`. Keep 137, 157 and 177: they go through the name path.

About -90 lines.

### llm-3-17. Retry and RetryStream rate-limit suites are mirrored by hand (medium)

`retry_ratelimit_budget_test.go` pairs 60/262, 91/287, 117/315, 133/329, 153/348, 178/371, 210/398; `retry_deadline_test.go` pairs 10/30. `retry_after_floor_test.go` hand-writes a clock although `budgetClock` and `budgetPolicy` are in the same package.

The two production loops are separate (`retry_util.go:112`, `stream_retry.go:82`) and share only helpers, so **both arms must stay**. Fix: one table of failure script, budget and expected calls/kind, run as `complete` and `stream` subtests. About -180 lines.

### llm-3-18. The retry-commit rule is tested in four places (medium)

- `TestStreamGenerate_RetryAfterPublishedContent` (`stream_generate_formal_test.go:15`) is the table for "published content blocks a retry".
- Its "text" row covers `TestStreamGenerate_TruncationAfterPartialOutput_NoRetry` (`stream_generate_test.go:726`): same truncation, one request, `StreamError`.
- `stream_generate_passthrough_commit_test.go` adds two cases (content-bearing and control-only provider event) that fit as rows.
- The "control only retries" subtest repeats the table's setup.
- `TestStreamGenerate_DoesNotRetryAfterPartialDataDelivered` (`stream_generate_test.go:457`) ends in an explicit ERROR event, not a truncation: keep it as a row with its own ending.
- `formalScriptedEvents` duplicates `replayEvents` (`stream_generate_test.go:52`).

About -230 lines.

### llm-3-19. Timeout clones and hand-rolled streams in `stream_generate_test.go` (low)

`TimeoutPerStep` (101) and `TimeoutTotal` (158) differ only in the option field: a two-row table. `RetriesStreamTruncation` and `RetriesErrorEvent...` build `NewChanStream` goroutines by hand where `replayEvents` and `finishEvent` already do that. About -100 lines.

### llm-3-20. Strict-schema projection boilerplate (medium)

`providers/responses/strict_optional_test.go` repeats `userReq` / `req.Tools` / `build` / `body["tools"].([]map[string]any)[0]` in most of its tests, and the accept/reject loop over `compileWireSchema` five times (inside the tests starting at 667 and 857). Fix: `projectTool(t, caps, schema)` and `checkWireSchema(t, params, accepts, rejects)`; fold the plain schema-to-strict-flag tests (131, 167, 203, 368, 464, 504) into the table at 57. Keep the Draft 7 tuple, replaced-schema, budget and cyclic tests separate. About -160 lines.

### llm-3-21. Small single-function clones (low)

- `ratelimit_test.go`: eight `ParseRateLimitHeaders` functions become one table, about -90. Keep every row: the fuzz target sets only the requests reset header, so it does not cover the priority and fallback cases.
- `responses_continuation_test.go:247-335`: three store-override tests become one table; keep the clone and non-storage-policy tests. About -30.
- `sse_test.go:78, 97, 290`: covered by rows of `TestParseSSELineFraming`; delete after adding one "event name plus [DONE]" row. About -55.
- `retry_util_test.go:38-115`: six auth-rotation tests become one table, about -30.
- `reasoning_effort_test.go`: `TestReasoningBudget_MinimalAndXHigh` is wholly covered by `TestReasoningBudget`; `TestValidateReasoningEffort_AcceptsNone` becomes two rows of `TestValidateReasoningEffort` (`types_test.go:35`). About -20.

### llm-3-22. `FuzzRetryStreamCore` is a unit test named as a fuzzer (low)

`stream_retry_fuzz_test.go:10` ignores its byte and asserts eight fixed scenarios. `FuzzRetryStream` (`retry_fuzz_test.go:410`) is the real one. Move the scenarios into `stream_retry_test.go` as named subtests so a failure names its case, and drop its row (`scripts/fuzz/fuzz-targets.txt:552`). About -5 lines.

### llm-3-23. File names that hide their contents (low)

- `response_idle_review_test.go` carries a review label and holds one nil-header transport test.
- `registry/config_file_io_test.go` also tests models.dev conversion, `Baseline`, `getPath` and `Ref`.
- `registry/compaction_threshold_test.go` also holds `TestThinkingShapes` (309), `TestAuthoredProviderAndModel` (318), `TestCheckAliasTarget` (399), `TestInstanceModelsSummary` (451).
- `registry/ollama_url_validation_test.go` also tests `RedactURL`, `familyCovers` and `validVertexLocation`.
- `providers/tokenauth/codex_errors_test.go:130-178` tests GCP ADC.
- `types_test.go:35, 75` tests reasoning effort, which has its own file.

Move each to the file named for its topic. 0 lines.

### llm-3-24. Comments record review history (low)

A keyword script matched 36 history lines (`resolve_test.go` 11) and 28 lines with an issue or audit id. Examples: `load_test.go:890` ("roborev round 6, F2"), `stream_generate_passthrough_commit_test.go:3` ("Regression tests for #4941"), `stream_generate_bench_test.go` ("before #6411"). AGENTS.md puts history in commit messages. Rewrite each as the invariant while its file is being edited. About -30 lines.

## Looked at and left alone

- `testServiceAccountJSON` exists in both `registry/credential_json_test.go:294` and `providers/tokenauth/gcpadc_test.go:632`. Two callers in two packages do not earn a shared kit.
- The provider config repeated in `wirecapture_test.go` and `golden_test.go` is deliberate; the two packages capture different layers.
- `stream_terminal_test.go` settles each body through both the live and recorded paths. Its cases are distinct. One nit: the table at 57 uses the expected value as the map key, so rows have no names.
- Curated-model pins (`astra_test.go`, `overlay_test.go`, golden files) overlap a little but catch different layers.

## Recommended sequence

1. Findings 1 and 2 first. They remove about 400 lines and unblock `t.Parallel()` in 11 files here.
2. Finding 10: small, independent.
3. Registry folds: 4, then 5, 6, 7, 8; then 9 (missing pinned row first), 11, 12, 13. Fix wording oracles (3) in the same PRs, file by file.
4. Finding 14: pure moves, after the folds.
5. Root `llm` folds: 15, 16, 17, 18, 19, 21, 22.
6. Finding 20.
7. Findings 23 and 24 with whichever PR touches the file.

Each removal needs a seeded mutation that the named survivor catches, and equal `go test -cover` before and after.

Estimated total: about -2,700 lines of 35,500.

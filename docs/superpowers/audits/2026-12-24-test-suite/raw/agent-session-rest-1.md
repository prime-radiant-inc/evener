# Test audit slice: agent-session-rest-1

All paths are under `agent/` in the audited worktree unless they say otherwise. "Slice" means the 78 files below. No tests, builds or benchmarks were run. Net line changes are estimates.

## Health

The behavior tests in this slice are mostly strong: they drive real sessions through a scripted provider and check transcripts, metadata and events. The drag is around them. Setup, restore, event-drain and fault-filesystem code is copied from file to file, families of tests differ by one input, and five build-tagged "fuzz" files (1,316 lines) mostly replay ordinary tests or discard results. Those tagged files also hold the only tests of nine session-start and restore failure points, so they need a rescue before any pruning. Several checks match warning or error prose, and some of those would pass silently after a rewording. No product defect was confirmed.

### What was read

- Read in full or nearly in full: most of the slice, including the config, codemode-nested, fold-publication, rollback-regression, envctx, fallback, conversation, apps, execution, hub, capabilities, document-rejection and all five tagged fuzz files.
- Read except for a short tail or section: `session_guide_disclosures_test.go`, `session_command_preparation_test.go`, `session_envelope_sampling_test.go`, `session_context_window_record_test.go`.
- Sampled: `session_concurrency_stress_test.go` (header), `session_init_construction_test.go` (first 50 lines), `session_effort_default_test.go` (first 330 lines), `session_command_selection_test.go`.
- Not opened: none.

Timing evidence is partial: 90 of the slice's 431 tests and fuzz targets had results when the measurement file was read. Relative weights below come from that file and are not a ranking of the whole slice.

## Inventory

78 files, 28659 lines, 425 tests, 6 fuzz targets, 2 benchmarks.

| File (agent/) | Lines | Tests | Fuzz | Bench | Top-level parallel |
|---|---:|---:|---:|---:|---:|
| session_codemode_nested_test.go | 2183 | 11 | 0 | 0 | 10 |
| session_config_test.go | 2056 | 49 | 0 | 0 | 49 |
| session_fold_publication_test.go | 2031 | 25 | 0 | 0 | 24 |
| session_environment_rollback_regression_test.go | 1619 | 29 | 0 | 0 | 28 |
| session_guide_disclosures_test.go | 1341 | 12 | 0 | 0 | 12 |
| session_envctx_test.go | 1151 | 19 | 0 | 0 | 18 |
| session_env_swap_test.go | 758 | 11 | 0 | 0 | 8 |
| session_fallback_test.go | 602 | 9 | 0 | 0 | 9 |
| session_budget_test.go | 571 | 9 | 0 | 0 | 9 |
| session_apps_test.go | 551 | 8 | 0 | 0 | 7 |
| session_early_compact_test.go | 522 | 9 | 0 | 0 | 9 |
| session_effort_default_test.go | 511 | 3 | 0 | 0 | 3 |
| session_capabilities_test.go | 499 | 17 | 0 | 0 | 9 |
| session_hub_test.go | 495 | 8 | 0 | 0 | 1 |
| session_empty_response_test.go | 486 | 9 | 0 | 0 | 9 |
| session_emit_lock_guard_test.go | 486 | 4 | 0 | 0 | 4 |
| session_execution_resume_test.go | 484 | 10 | 0 | 0 | 0 |
| session_document_rejection_test.go | 468 | 8 | 0 | 0 | 8 |
| session_continuation_owner_test.go | 436 | 6 | 0 | 0 | 6 |
| session_history_hydration_memo_test.go | 433 | 8 | 0 | 1 | 0 |
| session_conversation_lifecycle_test.go | 418 | 4 | 0 | 0 | 4 |
| session_init_seed100_exact_fuzz_test.go | 409 | 0 | 1 | 0 | 0 |
| session_init_registry_test.go | 393 | 8 | 0 | 0 | 5 |
| session_hook_turn_test.go | 391 | 6 | 0 | 0 | 6 |
| session_command_preparation_test.go | 384 | 5 | 0 | 0 | 5 |
| session_envelope_sampling_test.go | 381 | 3 | 0 | 0 | 3 |
| session_effort_clamp_test.go | 356 | 10 | 0 | 0 | 10 |
| session_aux_exact_fuzz_test.go | 348 | 0 | 2 | 0 | 0 |
| session_code_worker_pool_test.go | 314 | 4 | 0 | 0 | 4 |
| session_command_selection_test.go | 311 | 5 | 0 | 0 | 5 |
| session_execution_test.go | 306 | 9 | 0 | 0 | 0 |
| session_google_settlement_test.go | 304 | 3 | 0 | 0 | 3 |
| session_file_scratch_test.go | 284 | 5 | 0 | 0 | 5 |
| session_init_error_restore_program_fuzz_test.go | 282 | 0 | 1 | 0 | 0 |
| session_active_turn_test.go | 282 | 8 | 0 | 0 | 8 |
| session_current_work_seed_test.go | 268 | 4 | 0 | 0 | 3 |
| session_assistant_persistence_test.go | 264 | 5 | 0 | 0 | 0 |
| session_dispose_close_test.go | 258 | 4 | 0 | 0 | 4 |
| session_apps_skill_leak_test.go | 249 | 5 | 0 | 0 | 5 |
| session_conversation_interrupted_test.go | 242 | 1 | 0 | 0 | 1 |
| session_context_window_record_test.go | 234 | 3 | 0 | 0 | 1 |
| session_go_tail_coverage_fuzz_test.go | 218 | 0 | 1 | 0 | 0 |
| session_conversation_provenance_test.go | 217 | 2 | 0 | 0 | 2 |
| session_emit_provenance_test.go | 216 | 5 | 0 | 0 | 4 |
| session_identifier_test.go | 191 | 5 | 0 | 0 | 4 |
| session_fallback_effort_test.go | 180 | 2 | 0 | 0 | 2 |
| session_end_test.go | 164 | 1 | 0 | 0 | 1 |
| session_emit_alloc_test.go | 163 | 2 | 0 | 0 | 1 |
| session_init_construction_test.go | 156 | 2 | 0 | 0 | 2 |
| session_command_queue_drain_test.go | 151 | 2 | 0 | 0 | 2 |
| session_environment_restore_test.go | 147 | 3 | 0 | 0 | 2 |
| session_control_wakes_test.go | 147 | 4 | 0 | 0 | 4 |
| session_concurrency_stress_test.go | 141 | 1 | 0 | 0 | 0 |
| session_deferred_door_test.go | 140 | 2 | 0 | 0 | 0 |
| session_afteraction_snapshot_test.go | 140 | 2 | 0 | 0 | 2 |
| session_execution_legacy_test.go | 139 | 2 | 0 | 0 | 0 |
| session_conversation_compaction_test.go | 129 | 2 | 0 | 0 | 2 |
| session_envctx_restore_compaction_test.go | 122 | 1 | 0 | 0 | 0 |
| session_emit_contention_bench_test.go | 111 | 0 | 0 | 1 | 0 |
| session_env_race_test.go | 110 | 1 | 0 | 0 | 1 |
| session_conversation_restore_test.go | 109 | 3 | 0 | 0 | 1 |
| session_envctx_restore_empty_test.go | 106 | 1 | 0 | 0 | 0 |
| session_artifact_store_degrade_test.go | 99 | 3 | 0 | 0 | 0 |
| session_control_is_session_scoped_test.go | 93 | 3 | 0 | 0 | 3 |
| session_cheap_model_test.go | 91 | 1 | 0 | 0 | 0 |
| session_hooks_input_test.go | 90 | 3 | 0 | 0 | 0 |
| session_conversation_queue_test.go | 89 | 1 | 0 | 0 | 1 |
| session_execution_async_test.go | 75 | 1 | 0 | 0 | 0 |
| session_envctx_compaction_write_error_test.go | 74 | 1 | 0 | 0 | 1 |
| session_conversation_storage_test.go | 73 | 1 | 0 | 0 | 1 |
| session_artifact_store_bases_test.go | 71 | 3 | 0 | 0 | 0 |
| session_apps_failure_test.go | 66 | 2 | 0 | 0 | 2 |
| session_engine_coverage_fuzz_test.go | 59 | 0 | 1 | 0 | 0 |
| session_hub_config_test.go | 56 | 1 | 0 | 0 | 0 |
| session_conversation_state_test.go | 55 | 2 | 0 | 0 | 2 |
| session_cost_test.go | 51 | 2 | 0 | 0 | 2 |
| session_conversation_input_ids_test.go | 47 | 2 | 0 | 0 | 2 |
| session_aux_llm_test.go | 12 | 0 | 0 | 0 | 0 |

## Findings

### 1. Nine session-start and restore failure points are tested only behind the fuzz build tag (high, coverage-gap)

`fuzzSessionInitFaultBoundaries` (`session_init_seed100_exact_fuzz_test.go:281-400`) is the only test that names these `sessionInitFault` points: `init_plugins`, `register_core_tools`, `register_minimal_tools`, `restore_new_transcript`, `recover_terminal`, `watch_end_notices`, `retry_watch_sends`, `arm_notifications`, `recover_notifications`. A grep for each quoted name over `agent/*.go` returns that file and `session_init.go` only. The file is `//go:build evenerfuzz`, so plain `go test ./...` never runs it. One of them is the rule that a resume which cannot create its transcript must fail closed (:328-344).

Most of the cases check only `err == nil`, so a different failure would satisfy them.

Fix: move the tables (about 110 lines) into an untagged `session_init_fault_test.go`, with `errors.Is(err, injected)` where the error is wrapped. Bring the small `sier*` helpers it needs. Do this before finding 2.

### 2. Five coverage-wave fuzz files replay tests and discard results (high, over-testing)

| Target | File | What it does |
|---|---|---|
| `FuzzSessionEngineCoverage` | `session_engine_coverage_fuzz_test.go:16-59` | Calls 21 existing `Test*` functions; its own comment says the byte "selects ordering only" |
| `FuzzSessionInitSeed100Exact` | `session_init_seed100_exact_fuzz_test.go:26` | Ignores its byte, calls about 50 existing `Test*` functions, then runs finding 1's tables |
| `FuzzSessionGoTailCoverage` | `session_go_tail_coverage_fuzz_test.go:85` | Ignores its byte; fixed subtests |
| `FuzzSessionAuxExactProgram` | `session_aux_exact_fuzz_test.go:30-160` | Switch on `op % 20`; about ten cases assert nothing |
| `FuzzForkExactFaultProgram` | `session_aux_exact_fuzz_test.go:166-226` | Assigns every `forkSessionWithDeps` result to `_, _` |
| `FuzzSessionInitErrorRestoreProgram` | `session_init_error_restore_program_fuzz_test.go` | `mode % 12` fixed cases; asserts error substrings |

Fix, after finding 1:

- Keep as ordinary tests the go-tail subtests that assert something: notification retry generation, model change on a closing session, the three transcript-failure warnings, and the autosave warning (:170-215).
- Give the fork fault cases real assertions, or name the existing fork test that covers each.
- Delete the rest, and in the same PR remove the matching rows in `scripts/fuzz/fuzz-targets.txt` (:249, :510, :511, :513, :516, :524) and any ignore or floor rows, with one before/after coverage report from CI. This follows the settled ruling on coverage-wave files.

### 3. One exact duplicate and one subset test (medium, duplicate-tests)

- `TestFallbackChain_ClampsQualifiedDatedFallbackToFamilyLevels` (`session_fallback_effort_test.go:132-180`) repeats the `DatedFallbackToFamilyLevels` row (:52-58) of the table above it. Delete it. Survivor: that row. Mutation: stop folding the dated suffix when looking up fallback levels.
- `TestEnvironmentAmbiguousWriteDoesNotDuplicateEntry` (`session_environment_rollback_regression_test.go:506`) is contained in `TestEnvironmentAmbiguousWriteCommitsConfirmedEntry` (:629). Delete the first. Mutation: append the entry again after an ambiguous write is confirmed.

### 4. Fallback and effort tests clone one harness (medium, duplicate-tests)

- `session_fallback_test.go`: eight tests (:67, :135, :209, :272, :340, :407, :490, :540) rebuild the same adapters, session, input and event loop.
- `session_effort_clamp_test.go:198,256,309` and `session_fallback_effort_test.go:25` repeat it.
- `session_effort_clamp_test.go:22,37,76,105,120,136` are single cases that fit `TestBuildModelRequest_AppliesRequestEffortRule` (`session_effort_default_test.go:69`).
- `session_fallback_test.go` is `package agent_test`, so it carries private copies of `withEffortLevels` (:41) and a namer helper (:50) that package `agent` already has.

Fix: one fallback table (error in, models tried, final outcome), one fallback-effort table, and rows for the request cases. Move the file into `package agent` and drop the copies.

### 5. Empty-response and bare-text tests repeat one harness nine times (medium, duplicate-tests)

`session_empty_response_test.go:18,71,115,162,211,258,321,367,428`. Three define the same `shellCall` closure (:120, :167, :216). Prose checks sit at :38, :102, :286, :352 and :416. Fold into a table of scripted replies with expected request count, tool rounds and outcome. Keep `TestEmptyResponse_PhasePreservedInHistory` separate.

### 6. `session_config_test.go` is a 2,056-line grab-bag of 49 tests (medium, organization)

Topics include metadata flush, instruction docs, tool loop, hooks, compaction reminders, truncation, parallel tools, prompt assembly, events and config snapshots. Fold first, then split by pure move:

- project docs per provider: :133, :177, :254
- metadata flush: :32, :62
- tool-call-end payload: :1410, :1482, :1566
- pre-compact hook: :535, :579
- user instruction override: :1291, :1324
- compaction reminder: :724, :792, :820, :845, :866
- config defaults and snapshots: :1904, :1923, :1941, :1992, :2012, :2021, :2034

Weak spots: `TestSession_TrackReadFile_Concurrent` (:224) asserts nothing without the race detector. `TestPluginSelectionSnapshotRoundTrip` (:2021) has nil and empty cases but compares with `slices.Equal`, which treats them as equal; production code also only checks length, so one case is enough.

### 7. Checks that match prose, some of which cannot fail after a rewording (medium, weak-oracle)

Negative checks, which pass silently if the wording changes:

- `session_fold_publication_test.go:1664` "instructions were not applied"
- `session_env_swap_test.go:730` "environment work still in flight"
- `session_environment_rollback_regression_test.go:1462` "publication race"
- `session_guide_disclosures_test.go:1284,1336` "removed skills: "

Positive checks:

- `session_config_test.go:694-697` pins the whole compaction reminder and is compared at :747, :814, :840 and :888, although `events.SteeringKindTranscriptPointer` identifies it
- `session_fold_publication_test.go:1534,1822` "publication race"
- `session_fallback_test.go:483` cross-surface rejection (:386 and :389 match text the test itself injects, which is fine)
- `session_execution_test.go:298` "invalid notice"
- `session_command_preparation_test.go:307,312` "uncertain"
- `session_init_error_restore_program_fuzz_test.go:243`

Fix: select reminders by `Kind`. `events.WarningData` already has a `Code` field (`events/payloads.go:823`), so give the three warnings codes. Turn the publication-race error (`session_compaction.go:79`) and the cross-surface rejection (`session_init.go:2431-2445`) into sentinels checked with `errors.Is`. This needs small production edits.

### 8. The manager policy matrices build far more sessions than they need (medium, slow)

`TestManagerRequestActualPolicyMatrix` (`session_hub_test.go:260`) builds a full session and runs a turn for each of 2 tools x 5 modes x 2 manager states. It was the heaviest slice test among the 90 with results, at about a third of their combined time. Neither it nor its subtests are parallel. The captured request holds every tool, so `job_list` and `job_status` can share a session in four of the modes; `absent` and the deny modes can remove both at once.

`TestManagerRequestCompositionMatrix` (:378) repeats the mode switch twice more (:384-410, :455-466).

Fix: one `applyManagerToolPolicy(root, mode, names...)`, both tools checked per session (20 sessions become 10), and parallel subtests. Merge the 56-line `session_hub_config_test.go` in, sharing its fake hub client.

### 9. Two close tests always wait out a fixed window (medium, slow)

`session_dispose_close_test.go:119` and `:198` wait for `closeJoinArrivalWindow` (one second) on every passing run, to show that Close has not moved on. The two tests are near-clones, about 80 lines each. `session_env_swap_test.go` already shows the positive-signal alternative with `closeAwaitingEnvWork`.

Fix: one two-row test (dispose, sweep) in a `synctest` bubble if the session permits it, otherwise with an "awaiting join" test hook. Mutation: delete the `disposeWG.Wait()` in Close.

`session_env_swap_test.go:665` also sleeps `2 * budget`; there the elapsed budget is the condition under test, so leave it.

### 10. About 55 tests run serially without saying why (medium, slow)

Candidates, each needing a check for shared state: `session_execution_test.go` (9), `session_execution_resume_test.go` (10), `session_execution_legacy_test.go` (2), `session_execution_async_test.go` (1), `session_hub_test.go` (7), `session_hub_config_test.go` (1), `session_capabilities_test.go` (6), `session_assistant_persistence_test.go` (5), `session_hooks_input_test.go` (3), `session_deferred_door_test.go` (2), `session_context_window_record_test.go` (2), `session_conversation_restore_test.go` (2), `session_envctx_restore_compaction_test.go` (1), `session_envctx_restore_empty_test.go` (1), `session_environment_restore_test.go` (1), `session_current_work_seed_test.go` (1), `session_codemode_nested_test.go:2155` (1).

Correctly serial, because they change the environment, a package variable or the working directory, or count allocations: `session_history_hydration_memo_test.go`, `session_artifact_store_*_test.go`, three in `session_init_registry_test.go`, three in `session_env_swap_test.go`, `session_capabilities_test.go:363,434`, `session_cheap_model_test.go`, and the allocation test in `session_emit_alloc_test.go`. Add a one-line reason where it is missing.

### 11. Each file has its own way to restore a session (medium, missing-kit, cross-cutting)

`RestoreSessionFromMetaWithConfig(` appears 226 times in 122 agent test files, and 20-plus files define a `restore...` helper. In the slice: `session_execution_resume_test.go:19`, `session_conversation_lifecycle_test.go:42`, `session_apps_skill_leak_test.go:35`, `session_environment_restore_test.go:137`, `session_budget_test.go:50`, `session_fold_publication_test.go:1675`, plus inline blocks in 13 other untagged files (four each in guide disclosures, envctx and apps).

Fix: add `restoreSession(t, stateDir, id, opts...)` to `testkit_test.go`, using the existing options. Convert the slice first and delete each local helper as its callers move.

### 12. At least eleven event collectors do the same job (medium, duplicate-helpers, cross-cutting)

`integration_smoke_test.go:60`, `session_parity_test.go:58`, `session_budget_test.go:471`, `session_openai_continuation_phase4d_test.go:375`, `session_environment_rollback_regression_test.go:234`, `session_skill_activation_test.go:554`, `final_fix_warning_test.go:18`, `communicate_preview_cleanup_test.go:573`, `session_transcript_warning_ordering_test.go:78`, `cov_mcp_warning_flush_test.go:32`, `session_env_swap_test.go:709`. The slice also has 18 hand-written `range sess.Events()` loops and six `goto drained` loops (`session_envctx_test.go:132,160,194,218`; `session_codemode_nested_test.go:772,817`).

Fix: keep two in the testkit, one that collects until close and one that drains what is buffered, and delete the rest. Some callers depend on losslessness or on a non-blocking drain, so move them one file at a time.

### 13. About eighteen fault-injecting filesystem wrappers (medium, duplicate-helpers, cross-cutting)

In the slice: `session_assistant_persistence_test.go:139`, `session_deferred_door_test.go:21`, `session_envctx_compaction_write_error_test.go:15`, `session_environment_rollback_regression_test.go:25`, `session_fold_publication_test.go:1893`. Elsewhere: `session_attention_test.go:5149,5254,5303,5412,5788`, `session_fail_closed_test.go:127,456,537`, and one each in eight more files. The block that swaps a session's transcript for a failing writer is copied at `session_envctx_test.go:168,300,340` and `session_envctx_compaction_write_error_test.go:47`.

Fix: one wrapper with optional write, sync, truncate, seek and open hooks, and one `failTranscript(t, sess, hooks)`. The transcript writer still takes an afero filesystem, so this follows the existing seam and shrinks the later afero removal to one type.

### 14. Existing kit is bypassed for timeouts and session construction (low, duplicate-helpers, cross-cutting)

The slice has 49 inline `context.WithTimeout(context.Background(), 30*time.Second)` calls where `tripwireCtx(t)` exists: config 19, empty response 9, fallback 8, document rejection 8, effort clamp 3, hub 1, fallback effort 1. About 85 direct `NewSession(` calls remain (27 in config). Convert as files are touched by findings 4 to 6 and 15. Keep direct construction where the constructor's error is the subject.

### 15. Document-rejection tests copy a 20-line harness eight times (medium, duplicate-tests)

`session_document_rejection_test.go:78,140,194,238,287,339,388,432`. Each has the same counter, adapter, fault switch, reply and timeout comment. Three share the "rejected once, retried without the document" shape (:78, :194, :238) and two share the rollback shape (:140, :287).

Fix: `runDocumentRejection(t, faultsByCall, inputs...)` returning requests and history, with two tables. Leave the compaction and round-cap tests separate on the same helper.

### 16. The failed-start crash setup is copied five times (medium, duplicate-helpers)

`session_execution_resume_test.go:136,200,259,326,392`: accept, claim, fail the append, then crash through `clientMutationFailureRecoveryFault` (:154, :217, :276, :343, :410). Fix: `crashFailedStart(t, sess, point)`. The test at :440 uses the same hook for a different path and stays as it is.

### 17. Guide-disclosure tests repeat one "fires once" script (medium, duplicate-tests)

`session_guide_disclosures_test.go:506,670,719,895` each trigger an action twice and check for one skill envelope, and the file sets an isolated, nonexistent AGENTS path inline 19 times. Two run-code tests (:123, :168) share another harness.

Fix: `runGuideScript(t, opts, calls...)` and a table of trigger, expected guide, and the tool whose absence suppresses it. Keep the prefix-stability, same-round and compaction subtests.

### 18. Conversation provenance is spread over nine files (medium, organization)

The `session_conversation_*_test.go` files total 1,379 lines for one topic. The restore block is inline in three of them, a raw single-call `llm.Response` literal is used about twelve times in place of `agenttest.ToolCallResponse`, and `session_conversation_storage_test.go` logs from passing tests.

Fix: merge into three files (provenance and state, lifecycle and restore, compaction) after adopting the restore helper.

### 19. Environment-context tests are scattered and carry history labels (medium, organization)

Restore cases live in `session_envctx_test.go:544,598,649`, `session_envctx_restore_compaction_test.go`, `session_envctx_restore_empty_test.go`, `session_environment_restore_test.go` and `session_envctx_compaction_write_error_test.go`. The last-but-one also holds two system-prompt tests (:79, :106). `session_environment_rollback_regression_test.go` (1,619 lines) mixes environment durability with refusal by a poisoned transcript writer, and its name carries the banned "regression" label.

Fix: `session_envctx_restore_test.go` for restore, `session_envctx_durability_test.go` and `session_poisoned_transcript_test.go` for the split, and the prompt tests in a prompt file. Pure moves, proven with `scripts/ops/test-inventory.sh`.

### 20. Capability tests pin whole rendered prompts (medium, weak-oracle)

`session_capabilities_test.go:73,100,132,207,248,274,341` compare full model-facing text. The restricted and seatbelt cases (:100, :132) expect identical text from different host facts. Fix: assert on the structured capability facts, plus one render test that checks each fact's value appears. Fold the two restricted cases into one table.

### 21. The nested-codemode file hand-encodes worker frames (medium, missing-kit)

`session_codemode_nested_test.go` (2,183 lines, 11 tests) builds host-call frames by hand; agent tests do so about 26 times. Its settlement test runs from :1399 to :1819, and two PostToolUse subtests (:525, :575) differ by one input. It also calls `python3` (:1745).

Fix: promote the local `call(...)` closure (:2056) beside `newTestCodeWorkerPoolStub` (`tool_mode_test.go:34`), fold the PostToolUse pair, and split the settlement test into named subtests.

### 22. Fold-publication tests repeat their summary literal and race setup (low, duplicate-helpers)

`[CONTEXT SUMMARY]\n` appears on 110 lines in 30 agent test files. `session_fold_publication_test.go` repeats a "park the first summary call" setup about ten times and builds the same competing result at :1613 and :1798. Its `newScriptedSummaryCompactSession` (:250) is used from other files. Move that to a compaction helper file with a `foldSummary(text)` builder and a parked-summarizer helper.

### 23. Smaller clones in apps, early-compact, hooks, commands and budget (low, duplicate-tests)

- `session_apps_test.go`: the ineligible and projectless denial tests are one table; merge in `session_apps_failure_test.go` (66 lines).
- `session_early_compact_test.go:314,385,440`: the same request-text closure three times (:371, :431, :515), and two build sessions by hand (:346, :480) despite a local helper. `TestMaybeSteerCompact_Precedence` (:277) overlaps :47 and :93.
- `session_hook_turn_test.go:153-161` hand-writes the plugin that `hookPluginDirForEvent` (:23) builds.
- `session_command_preparation_test.go` and `session_command_selection_test.go` share five copies of one adapter and overlap on admission retry.
- `session_budget_test.go`: goal-round-cap tests (:407, :509, :543) are one table; `newBudgetSession` (:18) duplicates the testkit.
- `session_init_registry_test.go:113,264,307`: hand-written `os.Chdir` and restore; `t.Chdir` is already used in `session_skills_test.go:815`.

### 24. Comments record history and issue numbers (low, docs)

At least 25 sites, against the rule that comments state the invariant. Examples: `session_env_race_test.go:15-18` describes a production helper as not yet existing; `session_control_wakes_test.go:14`; `session_config_test.go:27,59,1547,1561`; `session_envctx_test.go:479-498`; `session_document_rejection_test.go:3,338,387`; `session_continuation_owner_test.go:16,86,143`; `session_emit_alloc_test.go:13,28,31,68`; `session_active_turn_test.go:185,216`; `session_dispose_close_test.go:37,47`; `session_capabilities_test.go:232`; `session_emit_lock_guard_test.go:35`; `session_cheap_model_test.go:39`; `session_effort_default_test.go:177`; `session_environment_rollback_regression_test.go:581,970,1310,1611`. Fix in whichever PR touches the file.

## Worth keeping as is

The emit provenance, emit allocation, envelope sampling, session-end and file-scratch tests are focused and assert structured values. The emit lock guard inspects source on purpose and fails loudly if its anchors disappear. The concurrency stress, environment race and register-tool race tests skip unless the race detector is on, which suits them.

## Recommended sequence

1. Rescue the init and restore fault tables into ordinary tests (1), then prune the tagged coverage files with a CI coverage comparison (2).
2. Delete the exact duplicate and the subset (3).
3. Add the restore helper (11), then consolidate event collectors (12) and fault filesystems (13).
4. Fold the clone families: fallback and effort (4), empty response (5), document rejection (15), failed start (16), guides (17), small ones (23).
5. Replace prose checks with kinds, codes and sentinels (7, 20).
6. Reduce manager sessions (8), remove the fixed waits (9), and make eligible tests parallel (10).
7. Do the pure moves last: config (6), conversation (18), environment context (19), codemode (21), fold helpers (22), with comment cleanup (24) and kit adoption (14) along the way.

Before each removal, prove the named survivor with `go run ./cmd/evener-dev/bin dev test-redundancy` and the seeded mutation listed.

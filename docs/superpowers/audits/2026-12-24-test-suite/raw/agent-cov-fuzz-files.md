# agent-cov-fuzz-files

Slice: 109 files in `agent/`, 15,858 lines, 328 `Test` functions, 53 `Fuzz` functions. 39 files (6,925 lines) carry `//go:build evenerfuzz`; the other 70 are compiled by `make test`. Paths below are relative to `agent/` unless they start with another top-level directory. All line counts are estimates of the diff. Nothing was run: every claim comes from reading and grep.

## What was read

- Read closely: nearly every file in the slice. Output caps cut the end of `workspace_prompt_program_fuzz_test.go`, the end of `fuzz_mc_decide_no_tool_calls_test.go`, and part of `fuzz_jd_keep_listed_job_row_test.go` (its end was read separately).
- Survivors outside the slice were read for each removal, except where a finding says "by name" or "confirm".
- Not established: whether production can reach the nil-receiver guards pinned in `nil_guards_covtest_test.go` and `events_queue_covtest_test.go`.

## Health

The slice is four different things under one naming scheme:

1. Real behavior tests with coverage-wave names (watch faults, MCP and hook integration, fork, task events, strict transcript reads). Keep and move.
2. Line-coverage micro-tests, one function per guard. Fold, or delete where a stronger test exists.
3. "Fuzz programs" that ignore their input. These are unit tests hidden from `make test`.
4. Genuine property fuzzers (`FuzzFc1RepairOrphanedToolResults`, `FuzzLifecycleSequence`, `FuzzArBoundOutline`, the text clamps, `FuzzAcPartialJSONStringField`, `FuzzToolExecution`, `FuzzToolArgsValidate`, `FuzzAgentClonesShareNoMutableState`, `FuzzLxClassifyDurableNotifications`, `FuzzWvProgressTick`). Keep.

## Findings

### 1. Tests that exercise code living only in `_test.go` files (high)

These functions have no production definition. Tests of them prove nothing about the product.

| Test-only function | Defined | Tested in this slice |
|---|---|---|
| `sandboxPolicyFromSnapshot` | `test_only_helpers_test.go:169` | `sandbox_delegate_covtest_test.go:222,232,247,264`; `sandbox_delegate_program_fuzz_test.go:204,208,211` |
| `cloneSandboxSnapshot` | `test_only_helpers_test.go:146` | `sandbox_delegate_covtest_test.go:188,202`; `sandbox_delegate_program_fuzz_test.go:187,201` |
| `LoadSessionHistoricalJobRecords` | `wrappers_for_tests_test.go:209` | `cov_s1_job_log_helpers_test.go:59,72,90,100`; `agent_misc_program_fuzz_test.go:361,374` |
| `localEnvPolicyFromName` | `wrappers_for_tests_test.go:81` | `cov_s5_subagents_helpers_test.go:55-65` |
| `watchListToolResultForReceiver` | `test_only_helpers_test.go:242` | `cov_s1_watchlist_receiver_test.go:18,45`; `cov_w2watch_list_test.go:76`; `root_watch_tree_program_fuzz_test.go:730` |

- `cov_s1_job_log_helpers_test.go` says of the loader "this exported entry point joins sessionID into a jobsDir path" and pins its traversal check. The entry point is test code, so the check guards no shipped path.
- `historical_jobs.go:7` (`var historicalJobsStat = os.Stat`) is the whole production file, and only test code reads it.
- `sandbox_delegate.go:660-661` still describes both snapshot helpers as "below".
- The production converter `sandboxPolicyFromStableSnapshot` is covered by `delegate_runtime_covtest4_test.go:144` (nil, invalid, all modes, network, every collection field) and `sandbox_delegate_test.go:71`.
- Production lists receiver watches through `watchListToolResultForReceiverShapes` (`watch_projection.go:178`, called at `session_tools_job_watch.go:204`).

Plan: delete the sandbox helper tests and helpers. Delete the loader, its record type, `historicalJobsStat` and its tests after repointing `delegate_resource_readonly_test.go:261`, `delegate_resource_readonly_unix_test.go:103` and `session_misc_fuzz_test.go:167`. Repoint the receiver-list tests at the `Shapes` method. Delete `localEnvPolicyFromName` with its tests here and in `subagents_branches_test.go`, `subagents_covtest_test.go` and `subagent_policy_program_fuzz_test.go`. Keep `s1cov_writeJobLog`, which seven other files use.

### 2. Fuzz targets that ignore or barely use their input (high)

Each has a registry row and gets a search budget (default 60s, `scripts/fuzz/run-fuzz.sh:10`), yet mutation cannot reach a new state.

| Target | Lines in file | What the input does |
|---|---|---|
| `FuzzRemainingExactCoverage` (`remaining_exact_coverage_fuzz_test.go:14`) | 93 | nothing; `data` is unread |
| `FuzzAgentMiscProgram` (`agent_misc_program_fuzz_test.go:32`) | 396 | a string token; two of five sub-programs take no input |
| `FuzzWorkspacePromptProgram` (`workspace_prompt_program_fuzz_test.go`) | 677 | hashed into a token |
| `FuzzStatusSupportProgram` (`status_support_program_fuzz_test.go`) | 226 | a short token |
| `FuzzEvalLifecycleProgram` (`eval_lifecycle_program_fuzz_test.go`) | 93 | strings and token counts |
| `FuzzNdbNestedDrainBranches` (`nested_drain_branches_fuzz_test.go:18`) | 214 | one bit of a `uint8` |
| `FuzzStoolCommunicationDispatch` and `FuzzStwebRegistrationEgress` (`cov_stweb_fuzz_test.go:25,244`) | 463 | a token; one of four egress states |

The checks inside are often good, but `make test` never runs them. Plan: convert to untagged, non-parallel tests in topical files, drop what an untagged test already covers (finding 3), and remove the eight registry rows in the same PR. These programs swap package-level variables, so run them serially or drop the seam.

### 3. The same programs repeat untagged unit tests (medium)

- `wppOutline` (`workspace_prompt_program_fuzz_test.go:457`) against `cov_s3_outline_test.go`, `cov_s3_renderoutline_test.go` and `cov_s3_misc_test.go`: `callStatus`, `anyLineWiderThan`, `outlineRoleLabel`, `toolResultStateOrContent`.
- `stoolCommunicateRun` (`cov_stweb_fuzz_test.go:195-196`) calls `hasMeaningfulNodeOutput` and `hasMeaningfulRawOutput` and discards the answers. `cov_s3_communicate_test.go` asserts them in a table.
- `miscContinuationAndCounterProgram` calls `liveModelFor` with the result discarded (`agent_misc_program_fuzz_test.go:142`); `cov_s5_helpers_test.go:51` asserts it.
- `agent_misc_program_fuzz_test.go` discards results at 142, 189, 191, 193, 340, 343, 348 and 361.

Plan: delete the repeated and unasserted blocks during the finding 2 conversion.

### 4. Production seams that only the misc fault program swaps (medium)

`atifMarshalIndent`, `atifMkdirAll`, `atifWriteFile` (`atif.go:15-17`), `builtinAgentsFS` (`builtin_agents.go:20`), `coreToolNamesMkdirTemp`, `coreToolNamesNewSession`, `coreToolNamesHasSchema` (`core_tool_names.go:14-16`), `workspaceEntryInfo` (`workspace_info.go:51`). The only test file naming any of them is `agent_misc_program_fuzz_test.go`. `outlineBudgetChars` and `outlineMarkerReserve` (`session_outline.go:436-437`) are swapped only by `remaining_exact_coverage_fuzz_test.go`, with values such as -1 that production never sets.

`cov_w3sub_atif_test.go` already reaches the mkdir and write failures with real paths. Plan: call `os`, `json` and the constants directly; delete the fault blocks. The failures that lose a test are pass-through `return err` lines.

### 5. Singular-append fallback exists only for tests (medium, cross-cutting)

The one assignment of `jobManager.appendEvents` in production is `jobs.go:845` (`store.AppendBatch`). The `appendEvents == nil` branches (`jobs.go:359`, `watch_registry.go:129-140`, `watch_send_rail.go:681,1472`) run only when a test sets the field to nil: `cov_s1_configure_watch_test.go:41`, `job_watch_core_config_fuzz_test.go:149,179,198`, `jobs_seed100_fuzz_test.go:54`, `jobs_seed100_more_test.go:112`, `watch_batch_seam_test.go:341,410,507`, `watch_restore_clear_history_program_fuzz_test.go:568,574`.

Plan: make the batch path unconditional, move the fault tests to the batch seam with the existing `w2watch_failAppendEventsOnKind` (`cov_w2watch_detached_test.go`), and delete `TestS1Cov_configureWatch_RegisterAppendFailure`. Survivor: `TestW2Watch_configureWatchRegisteredAppendError`, which also proves the watch is not installed.

### 6. `sandbox_delegate_covtest_test.go` repeats the floor tests (medium)

323 lines, 23 tests. Six are finding 1. Nine more repeat `sandbox_delegate_floor_test.go`:

| Covtest | Survivor |
|---|---|
| `_Inherit` (:14), `_NetOnlyUnderOffParent` (:24), `_NetOnlyUnderSandboxedParent` (:36) | `TestResolveDelegateSandboxRequest_NetOnlyInheritsMode` (:184) |
| `_InvalidMode` (:50) | `TestBuildDelegateSandboxPolicy_UnknownMode` (:226) |
| `_NotConfining` (:60), `_OffWithoutNet` (:81) | `TestBuildDelegateSandboxPolicy_ModeFloor` (:16); add the read-only parent row |
| `_OffWithNet` (:70) | `TestBuildDelegateSandboxPolicy_OffWithNetRefused` (:116) |
| `_NetEscalation` (:95), `_Success` (:106) | `TestBuildDelegateSandboxPolicy_NetworkFloor` (:141) |

Keep, moved into `sandbox_delegate_test.go`: snapshot without network (:172), nil environment (:275), bare-session parent mode (:285), the two `provisionRestoredSandbox` cases (:300, :310), and an exact-set check of `allowedDelegateModes`. Fold the five fault tests in `sandbox_delegate_covtest2_test.go:45-103` into one table. Three of those accept the substring "per-delegate sandbox", so the oracle cannot tell resolve from enable.

### 7. Tests with no useful oracle (medium)

| Test | Problem |
|---|---|
| `TestS2Cov_RecordResponseUsage` (`cov_s2_modelcall_test.go:11`) | no assertion at all |
| `TestW2Conc_FireProgressTickClearRace` (`cov_w2conc_progresstick_test.go:31`) | no assertion; the goroutine is never joined, and the clear may finish before it is scheduled |
| `TestW3Init_RunSubagentStopHook_BlockedWithContext`, `_BlockedDefaultReason` (`cov_w3init_subagents_test.go:73,86`) | only `err == nil`; a hook that never blocked would pass |
| `TestS2Cov_MutatorsAfterClose` (`cov_s2_getters_test.go:32`) | never checks that model or effort stayed unchanged |
| `TestW3Sub_RegisterShellTools_ListDirOffsetLimit`, `_GrepArgs` (`cov_w3sub_session_tools_shell_test.go:56,71`) | the stub environment always errors, and only that error is checked; parsed arguments are not |

Plan: assert the recorded token baseline (100+10+5 floored to 9000, unchanged by web search); assert the adapter's second request and steering queue for the hook; assert model and effort; delete the list_dir case (survivor: `TestListDirToolPagesCoherentlyUnderTheBudget`, `session_tools_listdir_budget_test.go:89`); record grep arguments. For the race test, join the goroutine, start it before the clear, and assert the watch is gone and a later tick returns false.

### 8. Finite-domain fuzzers with full table survivors (medium)

| Fuzzer | Untagged survivor |
|---|---|
| `FuzzFc2ClassifyStopOutcome` (`fuzz_fc2_dispatch_test.go:17`) | `TestClassifyStopOutcome` (`session_tools_jobs_cov_test.go:148`) |
| `FuzzJdRearmTerminalNotificationDecision` | `TestCovRearmTerminalNotificationDecision` (`jobs_covtest2_test.go:271`) |
| `FuzzJdKeepListedJobRow` | `TestCovKeepListedJobRow` (`jobs_pure_covtest_test.go:48`) |
| `FuzzFc2ShellTerminalDecision` | table at `job_shell_test.go:298-355` |
| `FuzzWvValidateSendTarget` | `TestS1Cov_validateWatchSendDeliveryTarget_EarlyArms` (`cov_s1_watch_validate_test.go`) |
| `FuzzLfRouteNoToolCalls` (`fuzz_lf_roundcontent_test.go:79`) | `TestRouteNoToolCalls` (`delegate_resource_supervision_test.go:38`) |

The survivors pin each outcome. The first three fuzzers are weaker than their tables: stop accepts any of four strings for a live job, re-arm would accept "never re-arm", and the job-row filter would accept "always keep". `FuzzLfRouteNoToolCalls` also fuzzes two values it never passes to the function.

### 9. Decision fuzzers with one-way oracles and no direct untagged test (medium)

- `FuzzMcClassifyModelError` (`fuzz_mc_classify_model_error_test.go:20`): a classifier that always returned terminal, or ignored cancellation, would pass. The domain is 48 cases.
- `FuzzMcEffectiveRecordedInputTokens` (:34): checks only lower bounds, so double counting passes.
- `FuzzWxEvaluateWatchEvent` (`fuzz_wx_watch_test.go:20`): a function that never matched would pass.
- `FuzzFc2OutputWindowStatus` and `FuzzFc2ToolStartDescription` (`fuzz_fc2_dispatch_test.go:56,90`): complete oracles over a handful of cases, hidden behind the tag.

Plan: exact untagged tables for the model-error, token, window-status and description functions, then remove those four fuzzers and rows. For the watch evaluator, keep the fuzzer and add "a plain active match with no throttle must match".

### 10. Fork and aside duplicates (medium)

`aside_covtest_test.go:98,111,123` check only that an error occurred. `fork_at_test.go:245,267` check the same inputs with `errors.Is`. Move divergence 5 (first position past four turns) into the survivor, since it uses 10. Fold the two corrupt-meta tests (:17, :57) into one fixture. Fold the scan-error tests in `cov_w3init_fork_test.go:46,61`. Move the rest of `cov_s2_fork_test.go` and `cov_w3init_fork_test.go` into `fork_test.go`.

### 11. Guard micro-tests (medium)

`nil_guards_covtest_test.go` (238 lines, 21 tests), the guard half of `events_queue_covtest_test.go` (397, 21), `tree_counter_covtest_test.go` (90, 8), `salvage_covtest_test.go` (169, 14). Most are a six to ten line function around one call. Fold into per-topic tables. `TestCovSessionJobManager_NilSession` (`events_queue_covtest_test.go:341`) and `TestS3Cov_SessionJobManager_Nil` (`cov_s3_misc_test.go:78`) are both subsets of `TestCovSessionJobManager` (`session_tools_jobs_covtest2_test.go:123`). Salvage cases become rows beside `salvage_test.go:114-200`. No guard loses its case.

### 12. Smaller duplicates (low)

- `TestS3Cov_FileTools_ReadBeforeWriteWarning` (`cov_s3_filetools_test.go:41`): survivor `TestSession_ReadBeforeWrite_WarnsOnUnreadFile` (`session_dod_definition_test.go:2415`).
- `TestS2Cov_SelectStrategy_UnknownStrategyFails` (`cov_s2_strategy_test.go:31`): survivor `TestSession_ContextStrategy_UnknownStrategyError` (`context_strategy_test.go:110` area), same call.
- `TestS5Cov_BuiltinAgents` (`cov_s5_agent_small_test.go:28`): survivor `TestCovBuiltinAgents` (`events_queue_covtest_test.go:158`); carry over the non-empty name check.
- `TestSummarizeAPILogRecord/nil record panics` (`apilog_read_covtest_test.go`): pins a panic its own comment calls unreachable. Delete.
- `utf8ValidString` in the same file: use `utf8.ValidString`.

### 13. Repeated fixtures (low)

- Four copies of the `toolDeps`/`taskGuard` recorder in `cov_task_updated_test.go:25,68,110,151`; one more each in `session_tools_task_load_regression_test.go` and `session_tools_task_test.go`, and two in `session_tool_repair_task_branch_test.go`.
- Batch-append fault closure written inline in `cov_w2watch_clear_test.go` and `cov_w2watch_configure_test.go`, though `w2watch_failAppendEventsOnKind` exists.
- Envelope literal repeated nine times in `apilog_read_covtest_test.go`.
- Warning-substring loop at `cov_intg_mcp_test.go:236,263,300,362`; `.mcp.json` writer at 108, 149, 481.

### 14. Wave names and shared helpers in topical files (medium)

All 109 files carry a wave, coverage or fuzz-lane label, or a generic one. 245 of 328 tests have a wave prefix (`TestS3Cov_` 57, `TestCov` 42, `TestS2Cov_` 30, `TestW3Init_` 23, `TestS1Cov_` 21, `TestIntg_` 20, `TestS5Cov_` 17, `TestW2Watch_` 11, and 8 each for `TestW2Conc_`, `TestW2Tail_`, `TestW3Sub_`). `testing.md` "Test File Layout" and AGENTS.md ban this. 23 helpers declared here are used by other files, against the rule that topical files never import each other.

| Helper | Users outside its file |
|---|---|
| `s1cov_writeJobLog` | 7 |
| `intg_hookSession` | 6 |
| `w3init_restoreClient` | 6 |
| `noNamerSleep` | 5 |
| `intg_buildMCPServer` | 4 |
| `intg_toolDefNames`, `s1cov_corruptJobLog`, `s3cov_exec` | 3 each |
| `newChanCollector`, `w3sub_shellReg`, `w3sub_writeATIFTranscript` | 2 each |
| `intg_hasToolDef`, `intg_probeCall`, `statusSupportSession`, `s3cov_visionSession`, `s2cov_entryLine`, `s2cov_headerLine`, `s2cov_saveParentMeta`, `s2cov_writeRawTranscript`, `mcpWarningFlushDrainAll`, `s3cov_entries`, `w3sub_call`, `s2cov_lastTurnKind` | 1 each |

Homes: `cov_intg_mcp` to `session_mcp_integration_test.go`; `cov_intg_hooks` to `session_tool_hooks_test.go`; `cov_s1_*watch*` and `cov_w2watch_*` to the watch files; `cov_s3_find`, `_outline`, `_render*` to the transcript tests; `cov_w2tail_transcript_read` to the strict-read tests. Moves only, no edits, after the deletions.

### 15. Assertions on error wording (medium)

46 lines compare `err.Error()` text: `cov_w3init_session` 8, `sandbox_delegate_covtest` 6, `sandbox_delegate_covtest2` 5, `nil_guards_covtest` 4, three each in `cov_intg_mcp`, `cov_w3init_fork`, `cov_w3init_restore`, `cov_s2_restore`, two each in `events_queue_covtest`, `cov_s2_fork`, `fuzz_wv_validate_send_target`, one each in `cov_w2tail_namer`, `cov_s2_prompts`, `cov_s1_configure_watch`, `cov_s2_strategy`, `cov_w2conc_processoneinput`. Most go with other findings. For the rest use an injected sentinel with `errors.Is` (the failing `Initialize` stub already owns its error) or a side effect.

### 16. `//go:build !short` never excludes anything (low, cross-cutting)

`go test -short` sets a runtime flag. It does not define a `short` build tag, and no Makefile, script or workflow passes `-tags short`. So `cov_intg_mcp_test.go:1` and five siblings (`mcp_first_connect_retry_test.go`, `delegate_tool_ceiling_reachability_mcp_test.go`, `integration_smoke_test.go`, `session_goal_live_test.go`, `plugin_integration_live_test.go`) compile and run under `make test`, which passes `-short` (`make/testing.mk:208`). The MCP suite is useful there. Delete the tag lines. `integration_smoke_test.go:35` already has the `EVENER_LIVE_TESTS` opt-in; check the other two live files before removing their tags.

### 17. Comments that cite source lines, tasks and coverage (low)

41 comment lines cite source line numbers (`sandbox_delegate_covtest` 16, `salvage_covtest` 13, `tree_counter_covtest` 7, `sandbox_delegate_covtest2` 5). `cov_mcp_warning_flush_test.go:45,84` and `cov_intg_mcp_test.go:230` cite plan tasks. Two unused-import anchors: `sandbox_delegate_covtest_test.go:323`, `aside_covtest_test.go:134`. Remove as each file is touched.

### 18. Self-referential oracle in `FuzzArResultSizeNote` (low)

`fuzz_ar_outline_test.go:191-193` says "recompute the predicate independently" and then calls production `nonEmptyLines` and `anyLineWiderThan`. A bug in either agrees with itself. Count lines and runes in the test.

## Recommended sequence

1. Finding 1: remove tests of test code, and the dead production variable.
2. Finding 7: give the empty tests real assertions. This adds coverage before anything else is cut.
3. Findings 2, 3, 4: convert the fixed programs and drop their rows and seams, one topic per PR.
4. Findings 8, 9: tables first, then remove the fuzzers and rows.
5. Findings 5, 6, 10, 11, 12, 13, 15.
6. Finding 14: move and rename in a move-only PR. Findings 16 to 18 ride along.

Every deletion PR needs the seeded mutation named in its finding, an equal coverage check, and the `scripts/ops/test-inventory.sh` diff. Fuzz-row removals must keep `make fuzz-registry-check` green. The agent floor in `coverage-floor.sh` is the union of the test and fuzz tracks, so moving a check from tagged to untagged should not lower it.

No product defect was found in this slice.

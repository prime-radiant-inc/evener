# agent session tools (everything outside jobs, shell, file and worktree)

Slice: 66 files, 22,021 lines, all in `agent/`. Paths below are relative to `agent/`. "BR" is `session_tools_transcript_branches_test.go`.

All 66 files were read. Nothing was run: no tests, builds, benchmarks or mutations. Line deltas are estimates. Every removal below still needs its seeded-mutation proof at PR time (`dev test-redundancy unique|pairs|mutate|proof`, `scripts/ops/test-inventory.sh`).

## Inventory

| Topic | Files | State |
|---|---|---|
| Transcript reads | transcript_branches (3,476 lines, 164 tests), neutral_options, job_read, artifact_read, covtest2, null_args, persistence | job_read, artifact_read and null_args are strong. BR is the slice's main problem. |
| Schema repair and preparation | repair, repair_integration, repair_issue621, arg_alias, oneof, nested_oneof, oneof_multimatch, empty_enum, null_optional, outer_brace, structured, task_branch, argument_replay | Good behavior, ten small files, repeated setup, many prose assertions. |
| Manager hub tools | hub_* (19 files), hook_numbers, schedule | Strong contracts (typed requests, closed schemas, wire codes). Repeated matrices. |
| Fuzz | misc_contract, stateful_program, discovery_read, aux_exact, round_tail_coverage | Two of five ignore their input. |
| Ask user | ask_covtest, ask_responder | ask_responder is good. ask_covtest duplicates another package. |
| Tool round, results, artifacts, images | tool_round, artifacts, output_images, result_image_persist, breaker, defs_bytes, order, descriptions, args, output_wire_bench | Healthy. |
| Other tools | doctor, html, goal, notes, compact, listdir_budget, budget_arms, read_file_vision_schema, session_tools_test | Mostly healthy. Doctor has three weak tests. |

## Findings

### 1. 31 tests in BR read back a literal, a constant or a type (high, over-testing)
BR:1783, 1811, 2071, 2098, 2123, 2145, 2166, 2183, 2210, 2230, 2246, 2264, 2282, 2309, 2339, 2364, 2415, 2426, 2433, 2440, 2447, 2458, 2492, 2503, 2516, 2533, 2653, 2766, 2785, 2843, 3245, plus `var _ = fmt.Sprintf` at 3420.
Examples: 2503 declares `var c *apiLogBodyContinuation` and fails if it is not nil. 2433 asserts `maxExpansionBytes != 64<<10`. 2766 builds a `retainedPage` and reads the field it just set.
Plan: delete. Wire-key survivors: `requireExactKeys` in artifact_read:97-139 and job_read:323-404 for page and search envelopes; `transcript_tools_test.go` for `turns_total`, `turns_rendered`, `elided_turns`, `range_warning`; persistence:14 for `private_evidence_omitted`; `tool_output_fold_test.go` for `re_read`. No test outside BR mentions `skipped_corrupt_lines`, so add one assertion on a transcript with a corrupt line before deleting 2071. About -470.

### 2. Bound and expansion helpers are tested in two files (medium, duplicate-tests)
BR:602, 697, 773, 785, 799, 814, 830, 1737, 2898, 2916, 3275, 3335, 3364 against transcript_covtest2:13, 51, 77, 101, 124, 156, 173, 193. BR:697 and BR:2898 are the same case. covtest2 has the stronger oracle (`len(encoded) <= hardCapChars`) and the only escape-heavy case (13).
Plan: one table using the covtest2 oracle and case 13; delete covtest2. About -300.

### 3. BR repeats public-path validation tabled elsewhere (medium, duplicate-tests)
BR:1547, 1647, 1655, 1711, 1724, 1883-2058, 2381, 2469, 2479, 2552, 2565, 2622, 2631, 2640, 2983, 2996, 3231. Survivors: artifact_read:97, 126, 141, 171, 199, 263; job_read:537; null_args:83; and BR:1547/1647 for rejected parameters and refs. The artifact setup is pasted at BR:1838, 1857, 1884, 1910, 1933, 1975, 1998, 2017, 2815 although `artifactTranscriptFixture` exists at artifact_read:18.
Keep: BR:1580, 1837/1856, 2814, 3009, 3021, 3033, 3082, 3098, 3124. About -330.

### 4. BR needs tables and topical files (medium, organization)
It is 3,476 lines against the 2,500-line guide. One-case functions beside existing tables: `parseReadSessionTranscriptArgs` 1361 plus 2712, 2729, 2740, 2751, 3177, 3206, 3257, 3384, 3404; `parseRetainedReadArgs` 55 plus 2664, 2679, 2694, 2879; job rendering 281-418 plus 2582, 2594, 2606, 3160; API-log placeholder 1273-1355, 3428, 3455.
Plan: fold, then move to `session_tools_transcript_{args,render,artifact_read,api_log}_test.go`. About -500.

### 5. Tests that cannot fail for the reason they claim (high, weak-oracle)
- doctor:348 `RunbookSeamSubstitutable`: supplies an empty `fake.md` and asserts only `err != nil`. The real bundle has no `fake` runbook, so it also errors if the seam is ignored.
- doctor:271 `TranscriptCount`: asserts 0 on a fixture with no matching call. A counter that always returns 0 passes.
- doctor:433 `HandlerDoesNotMutateState`: logs and accepts every command error, and its snapshot drops WalkDir and ReadFile errors.
- issue621:649: returns after `t.Logf` when no example is emitted, so any row can be vacuous.
- BR:3303: comment says "Should return 0", assertion rejects only `n > 10` with candidates 5 and 10. BR:1161 and 1761 are no-op ifs. BR:3049 is named ReadError and asserts success. BR:2864 accepts any error. BR:706 accepts any prefix from 1 to 500.
- repair_integration:122 discards its result. oneof:29 is named "Dropped" and asserts refusal.
Plan: give each a discriminating fixture: a valid fake runbook that must succeed, a transcript with two `delegate_send` calls, an explicit wantErr per doctor command, a wantExample flag per issue621 row. About +20.

### 6. Fuzz targets that ignore their input (high, never-runs, cross-cutting)
aux_exact_fuzz:35-45 and round_tail_coverage_fuzz:70-72 use `f.Fuzz(func(t, _ byte)`, 598 lines together, registered at `scripts/fuzz/fuzz-targets.txt:565` and `:526`. They are deterministic unit tests behind `evenerfuzz`, so `make test` never compiles them, and mutating the byte repeats the same run. Eight more agent files share the shape: job_shell_seed100, job_watch_seams, session_go_tail_coverage, session_init_seed100_exact, session_init_worktree_seed100, session_queue_stream_tail, session_tools_worktree_seed100_exact, transcript_read_tools_exact.
Plan: move calls that assert into ordinary topical tests, drop the assertion-free ones (aux_exact:290-343 discards about 20 results), remove the two registry rows. This moves tests; no gate tooling is deleted. About -250.

### 7. Web-fetch fault branches have no assertion (medium, coverage-gap)
`tool_web_fetch.go:290-379` returns errors for request creation, cache mkdir, raw write and markdown write. Only aux_exact:51-97 injects them through `webFetchWithRuntime`, and it ends `_, _ =`. No other test file references that function.
Plan: an ordinary table in `tool_web_fetch_test.go`, asserting `errors.Is` against each injected sentinel, plus whatever the markdown-conversion failure should do. About +45.

### 8. FuzzReadTranscriptRetainedContracts repeats another target (medium, duplicate-tests)
misc_contract_fuzz:52-65 only calls `stmRunJobTranscriptContracts`. discovery_read_fuzz:44 calls the same function on every input with a superset of the seeds. Rows 75 and 315.
Plan: delete the wrapper and row 75. About -20.

### 9. Fuzz helpers copied between programs (low, duplicate-helpers)
Byte readers at misc_contract:505, stateful:63, discovery:63, plus stm/stp pairs for seed, env info, ask args, session and result checks. The fixed 11-row restore table at misc_contract:144-193 never reads fuzz input.
Plan: one reader and one session helper; move the restore table to an ordinary test beside `session_ask_fence_restore_test.go`. About -90.

### 10. ask_covtest duplicates the tool package (medium, duplicate-tests)
ask_covtest:17-186 is nine tests of `tool.NormalizeAskUserArgs`. `internal/tool/tool_covtest_test.go:9` already covers batch, full shorthand, empty optionals, minimal, both forms, missing options and neither form, with DeepEqual and input-mutation checks. Only "options without question" (177) is missing there. ask_covtest:276-448 is seven one-shape functions over `questionsFromAskCalls`. 236 never checks the recommended flag.
Plan: add the missing row, delete 17-186, table the rest, rename the file by topic. About -280.

### 11. prepareToolCall setup repeated 78 times (medium, duplicate-helpers)
78 calls in 20 files repeat registration, a one-name slice, the name, `"communicate"` and `""`. Examples: arg_alias (11), repair_test (17), hub_read_contract:302, hub_question:86, hub_numbers:32.
Plan: `prepareNamedCall(t, registered, args)` in `session_tool_repair_helpers_test.go`; leave calls that vary the finish tool. About -150.

### 12. Schema-repair explanation tests (medium, organization)
issue621:201-607 is about 16 tests with one skeleton, in a file named for an issue. `issue621Validate` (173) and `validateJSON` (oneof_multimatch:18) are the same helper. nested_oneof's five tests are one table. They call `repair.ExplainSchemaError` directly, whose own suite is in `internal/tool/repair/explain_*_test.go`.
Plan: table them, move them to the repair package, merge the small oneof files. Compare each row with `explain_oneof_review_test.go` before dropping it. About -300.

### 13. Manager read forwarding is tested twice (medium, duplicate-tests)
hub_reads:44 has nine rows. Each is covered by a stronger row in hub_read_contract:120, which compares the whole request with DeepEqual and also checks both schemas and the direct executor. hub_reads:22 has six refusals; `format`, `expand_turn`, `range`, `target` and the mixed ordinary/hub calls are not in the contract table. hub_schema:13-84 re-lists the missing-ref, missing-mode and missing-host rows.
Plan: add the six refusals to the contract table, delete both hub_reads tests, keep `managerReadCapture` next to `managerQuestionClient`. About -65.

### 14. Revision-number matrix across five files (medium, slow)
Invalid revisions are checked in prevalidate:24, numbers:145, question:99/174, exponent:10 and hook_numbers. exponent:10 builds 16 messaging roots, four with a real hook. hook_numbers runs about 83 hook subprocesses and builds 56 roots by crossing tools, routes and values.
Plan: keep value coverage in prevalidate:24 (no session needed). Keep one bad and one large value per route and tool elsewhere. Reuse one root per tool. About -80 lines and about 55 fewer hook processes.

### 15. Sessions built by hand (medium, duplicate-helpers)
goal:17, notes:18, output_images:36, session_tools_test:15/67/188, persistence:14, doctor:165, ask_covtest:453/484 call `NewSession` directly. `newSession` and `newTestSession` (testkit_test.go:115, subagents_test.go:28) exist for this and also isolate the personal AGENTS.md path. `sharingHostProbe` is skipped by most of the hand-built ones.
Plan: adopt the kit. About -90.

### 16. Job transcript fixture repeated (medium, duplicate-helpers)
neutral_options:27, 82, 109, 194, 225, 284, 381, 474, 508, 740 and null_args:116, 142 each mint a session ID and job ID and call the ten-argument `seedLocalJobRecord`. job_read repeats it too. neutral_options:217 and 276 are near clones.
Plan: `jobTranscriptFixture(t, output, terminal)` beside `artifactTranscriptFixture`; make 217/276 two rows. About -180.

### 17. Doctor fixtures (medium, slow)
doctorToolForTest:165 builds a full session, while `doctorStateBase` reads only `deps.stateDir`. One of 21 tests is parallel; `newStateHome` sets no environment. doctor:595 is a strict subset of the row at 622/630.
`dispatchDoctorEvener` receives deps and never reads another field.
Plan: build the tool from `&toolDeps{stateDir: ...}`; mark tests parallel except the one that swaps the `doctorBundledSkills` global. About -50.

### 18. read_file vision schema tests are one table (low, duplicate-tests)
vision_schema:36, 73, 91, 114, 147, 165 differ in provider, profile, config and wanted presence. Keep 184 (switching) and 236 (registry accepts it). About -100.

### 19. Prose used as the oracle (medium, weak-oracle, cross-cutting)
`strings.Contains` counts: BR 120, issue621 39, job_read 17, hub_delegate_schema 17, nested_oneof 10. Exact copy: goal:124 pins a full sentence, BR:2415 pins an error string, artifacts:207 pins the retention warning, doctor:564 matches "unknown doctor command".
Plan: while folding, assert codes, typed errors, state or structured fields. For goal:110, assert empty ToolState and an unchanged store. About -40.

### 20. Repeated bodies in smaller files (low, duplicate-tests)
goal:33 and 57 differ only in status. repair_integration:73, 122, 176, 228 share one body, and its two drain helpers (38, 53) are filters over `drainEvents` (integration_smoke_test.go:60). hub_delegate_schema:35, 47, 67, 111, 121, 131 are one accept/refuse table. structured is one 685-line test with about 25 hand-written `ExecuteCall` blocks. About -330.

### 21. Misplaced tests and leftover debugging output (low, organization)
tool_round:127-300 holds four `TestDelegateAttention_*` tests plus helpers about delegate delivery. hub_exhausted_stop:81, 160, 181 and 203 log narrative, and 208 fails with "BEHAVIORAL RED". notes:91 calls `nextNotesEvent` again inside its failure message, so a wrong payload type is reported as a timeout.
Plan: move the delegate tests to the delegate delivery file, drop the logs, reuse the first event. About -10.

## Healthy; leave alone
job_read, artifact_read, null_args, ask_responder, hub_question, hub_creation, hub_job_stop and its race test, artifacts, output_images, result_image_persist, html, breaker, argument_replay, defs_bytes, order, budget_arms, listdir_budget. The two live hub tests require `EVENER_LIVE_TESTS=1` and skip otherwise.

## Recommended sequence
1. Findings 5 and 7: repair weak oracles before anything is removed.
2. Finding 1, then 2 and 3, then 4: shrink BR, then split it.
3. Finding 6 with 8 and 9.
4. Findings 10, 13 and 18: self-contained removals.
5. Findings 11, 15, 16 and 17: fixtures.
6. Findings 12, 14, 19, 20 and 21.

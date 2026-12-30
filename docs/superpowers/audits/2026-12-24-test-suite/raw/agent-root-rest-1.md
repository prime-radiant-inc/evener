# agent root tests, rest 1

Slice: 112 files, 39,263 lines, 588 top-level tests, all in `agent/`. Paths below are relative to `agent/` unless they start with `docs/` or `scripts/`.

This audit was read-only. No tests, builds, benchmarks or mutations were run. Times come from the shared measurement run (`agent.test.json`, one run on Darwin). Line deltas are estimates. Every removal needs its seeded-mutation proof at PR time (`dev test-redundancy unique|pairs|mutate|proof`, `scripts/ops/test-inventory.sh`).

## What was read

- Full or nearly full: deferred_tools, codemode_transparent_results, notification, memory_eval_test, plugin_real, plugin_integration, plugin_integration_live, plugin_e2e, plugin_agents, plugin_agents_integration, builtin_agents, builtin_skills, events, deadline_audit, entrykind_audit, the six deferred_schema files, git_fastpath_selftest.
- Substantial part: oneshot_ceremony, codemode_agents, final_fix_warning, hook_field_corrections, hook_continue_false, hook_warnings, image_persist, attachment_persist, apilog_session_attribution, attention_survives_compaction, communicate_preview_cleanup, failure_steering, integration_smoke, eval, eval_collector, continuation_shadow, codemode_papercuts, git_snapshot, compaction_hooks, google_interactions_rollover_e2e, memory_eval_live, image_fixture, config_home_fork_guard, harness_context_derivation, deadline_sweep_residue, hook_notification_recursion.
- Function inventory only, bodies not opened: memory_eval_support, memory_preload (grepped), file_attachments, atif, aside, context_status and its memo, fixture and bench files, context_manager_session, git_capture_truncation, memory_concurrency_unix, google_interactions_live, mcp_*, env_local_image, plugin_prompt, plugin_managed_content, and the remaining small files. No finding makes a claim about their quality.

## Inventory

| Topic | State |
|---|---|
| Deferred tools and schemas | Strong behavior, one 899-line test, six satellite files, heavy pasted setup |
| Code mode refs and agents | Strong. Pasted artifact and hook setup. One false oracle |
| Notifications, attention, previews | Strong. Cloned goal script and tripwire setup |
| Plugins and agents | Worst area: never-running files, simulated init, wrong-package duplicates, two full-plugin fixtures |
| Memory eval | About 3,300 lines of harness and harness tests around one opt-in live test |
| Hooks | Strong, real shell hooks and typed effects |
| Images and attachments | Strong. Integration tests repeat unit branches |
| Source audits | One useful gate, one stale guard file, some guards of guards |

## Findings

### 1. plugin_real_test.go never runs in CI (high, never-runs)
`plugin_real_test.go:26` hardcodes a developer's home plugin cache. Its override, `EVENER_PLUGIN_CACHE_DIR`, appears nowhere else in the repo. The tests pin cache versions (`superpowers/4.3.0` and others) and skip when they are absent. On this machine only the two code-simplifier tests and the pathless name-map test at 686 can run. Results depend on ambient machine state, which AGENTS.md forbids.
Plan: move `newHookRunnerFromPlugin` (721) and `skillNames` (740) to the plugin fixture file, since `plugin_integration_live_test.go` uses them, then delete the file. Survivors: `plugin/plugin_test.go` (load, discovery, MCP, fail-soft), `plugin/agents_test.go`, `plugin/hooks_test.go`, `internal/toolname/toolname_test.go:5,22`. About -735.

### 2. Three TestInitPlugins tests never call initPlugins (high, weak-oracle)
`plugin_integration_test.go:20` (MergesSkills), 194 (MergesAgents) and 226 (CombinesMultiplePlugins) load plugins with `plugin.Load` and merge the results by hand ("Simulate what initPlugins does"). BuildsHookRunner at 42 also builds its own runner. Breaking the merge in `initPlugins` leaves them green.
Plan: replace the four with one two-plugin `newSession` test that asserts `sess.skills.Entries`, `sess.pluginAgents` and `sess.hookRunner`. Mutation: drop the second plugin's agents or skills in `initPlugins`. Delete TestEventPluginLoaded_Exists at 271, a constant readback. Fold 140 into 87: both assert one fresh SessionStart firing and none on restore for matcher `startup|clear|compact`, and 87 adds the Codex trap. About -130.

### 3. The "inline budget" ring test never reaches the budget (high, weak-oracle)
`codemode_transparent_results_test.go:800` notes 90 results of 100,000 bytes and checks only that the newest survives. The count cap is 64 (`session_codemode_refs.go:20`), so at most 6.4 MB is held, under the 8 MiB budget. The byte clause at `session_codemode_refs.go:78` can be deleted and the test still passes.
Plan: use chunks of about 200 KB (the per-entry cap is 256 KiB), about 50 entries, and assert that the oldest ref is gone while fewer than 64 remain. Mutation: remove the byte clause. About +5.

### 4. Memory-eval harness tests run in the default suite (high, over-testing)
`memory_eval_test.go` (1,623), `memory_eval_support_test.go` (1,276), `memory_eval_live_test.go` (410) and `memory_eval_watch_linux_test.go` (57) serve one opt-in test, `memory_eval_live_test.go:99`. Most default tests check test-only code: admission caps, redaction, GOPROXY escaping, grading, toolchain resolution, source copying. testing.md lists "a test whose subject is test-only code" as a deletion candidate. They re-exec the test binary, spawn `go`, and hold a 20 s budget entry (`testing-budget.json:26`). TestMain calls `memoryEvalCaptureSources()` in every shard (`session_tools_worktree_create_test.go:66`). Six skipped in the Darwin run.
This is a documented choice (`docs/developing-evener/agentic-testing.md:50-93`), so it needs Jesse's decision.
Plan: put the four files behind `//go:build eval`, like `forced_note_live_test.go:1` and `skills_live_test.go:1`. `make lint-eval` keeps them compiling. Move `memoryEvalWrite` and `memoryEvalDiscover` out first: `session_memory_search_paths_test.go:159`, `session_tools_hub_provider_schema_live_test.go:43` and `session_tools_hub_google_live_test.go:29` use them. Then remove the TestMain call, the budget entry, the `timingbudget_classes_test.go:201` row, and update the documented commands.
Before moving, find or write ordinary tests for the product behavior inside: child sandbox denial (706), cancellation joins (915) and child boundaries (1105). Then prune harness self-tests in a second PR. About -20 for the move and about -700 for the prune.

### 5. evalCollector is test-only code with its own test file and fuzz target (medium, over-testing)
`eval_collector_test.go:59` defines the collector. The only non-test-of-itself caller is `memory_eval_support_test.go:1136`. `eval_test.go` (384 lines, 12 tests), `eval_collector_test.go:135` and `eval_lifecycle_program_fuzz_test.go` test it. `eval_test.go:59` and 174 use the same two events.
Plan: delete `eval_test.go`, the self-test at 135, the fuzz file and `scripts/fuzz/fuzz-targets.txt:305`. Before deleting 322 and 351, confirm an ordinary session test asserts the `input_complete` and budget-termination SessionEnd reasons, or move those two there against the event itself. About -470.

### 6. deferred_tools_test.go is one topic in pasted setup and giant tests (high, organization)
2,845 lines. TestToolSearchSchemasStaticToolsAndOmission at 468 is 899 lines with about 13 unrelated scenarios. TestDeferredToolsTurn1ToolsAndPromptAvailability at 143 is 324 lines, with the same headless block pasted for three providers. Lines matching `NewSession(`: 68. Lines with `withTestSessionNamer(`: 46. Lines with the no-personal-AGENTS path: 43. `byName` maps are built about 10 times. `countMatches`/`countSchemaMsgs` closures are copied three times.
One true duplicate: the timed-out foreground shell case at the end of 2191 is a subset of the subtest in 2592, which also checks the guide.
Plan: adopt `newSession`, `toolNameSetFromDefinitions`, `findToolDef` and `toolResultTextForCall`; make the provider block a table; split 468 by scenario; drop the duplicate timeout case. Then split the file into stub/search, disclosure and preload files, and merge the six `deferred_schema_*_test.go` files (511 lines, 9 tests) into one disclosure file. Keep every distinct disclosure trigger. About -950.

### 7. plugin_agents_test.go tests another package (medium, duplicate-tests)
All 13 tests call `agent/plugin` parsing or loading. `plugin/agents_test.go:10, 79, 127, 142, 189, 373, 387, 402, 431, 464, 593, 656` cover them, including `parent_tasks` and `reasoning_effort` (24-68).
Two rows are not covered there and must move: `tools: [all, shell]` (131) and skipping a non-`.md` file (205). No `plugin/agents_test.go` test mentions a non-`.md` file.
Plan: move those two rows, delete the file. About -235.

### 8. Two full-plugin fixtures and overlapping load tests (medium, duplicate-tests)
`setupFullTestPlugin` (`plugin_e2e_test.go:20`) and `buildLiveTestPlugin` (`plugin_integration_live_test.go:31`, 128 lines) build the same kind of plugin. `plugin_e2e_test.go:73` and `plugin_integration_live_test.go:176` both check manifest, skills, agents, MCP names and hooks. `plugin_e2e_test.go:168` and live:344 both execute command hooks; the e2e one also checks a marker file and exit code. Registry `Restrict` is tested at `plugin_agents_integration_test.go:20, 46` and live:741.
Plan: one fixture, one load test (keep live:176 plus the tool-name assertion), one hook test with the e2e oracle. Move Restrict to `internal/tool`. About -330.

### 9. Deterministic tests are gated or named as live (medium, never-runs)
`plugin_integration_live_test.go:682` uses a fake adapter but calls `skipWithoutAPIKey`, so it never runs by default. 810 needs a hardcoded `superpowers/4.3.0`, so it never runs. 176, 270, 344 and 741 are named `TestLive_` but run by default with no model.
Six files carry `//go:build !short`, but no Makefile, script or workflow sets a `short` tag. `drainEvents` is declared in one of them (`integration_smoke_test.go:60`) and is used by untagged files, so `-tags short` would not compile.
Plan: delete 810; remove the gate on 682 or delete it with survivor `plugin_prompt_test.go:142`; move default tests to `plugin_integration_test.go`; keep only the three real model tests in the live file; remove the unused tags; move `drainEvents` to the kit. About -130.

### 10. A serial 21.88 s test in the agent package (medium, slow)
TestCodeModeAgentsE2E_ZeroGoroutineLeakOnSpawnAndTeardown (`codemode_agents_test.go:890`) is serial and took 21.88 s, while the next slowest test in this slice took 0.76 s. It is also the first to reach `realCodeModeEvenerBinary` (41), because the earlier callers are paused at `t.Parallel()`. So it pays for `go build ./cmd/evener` (65) with nothing else running. The split between build and test body was not measured.
Plan: time the build first. If it dominates, run the goleak body in a re-executed child process from a parallel parent, passing the built path by environment. The slice already uses that pattern (`memory_eval_test.go:1561`). Keep the goleak check. About +20.

### 11. Transparent-results setup is pasted (medium, duplicate-helpers)
`codemode_transparent_results_test.go` has 59 artifact-op plus fatal pairs, 21 `errors.As(*codemode.ArtifactHostError)` checks, 14 hook-config marshal blocks and 7 hand-built Code Mode sessions despite `transparentResultsSession` at 29.
API-log exclusion is checked at 546, 577 (subtest), 818 and 1279. Keep the 577 subtest, which goes through `execTool`, and one table for direct capture.
Plan: `mustArtifactOp`, `requireArtifactErrorCode`, and one hooked-session helper, all local to this file. About -400.

### 12. Hook tests depend on python3 (low, flaky-risk)
19 lines use `python3 -c` hook commands: `codemode_transparent_results_test.go` (9), `session_tools_codemode_test.go` (9), `session_codemode_nested_test.go` (1). A host without python3 fails for the wrong reason.
Plan: use `printf` for fixed output, and the existing `appendStdinHook` (`hook_field_corrections_test.go:48`) to capture input. About -20.

### 13. Tests and guards about other tests' source (medium, over-testing)
- `deadline_sweep_residue_test.go` (200 lines) reads two test files for literal text. It calls itself "RED guards" for issue 186. It has already distorted its subject: `job_watch_events_test.go:735` unrolls a three-fire loop so "a source-level guard" can count the receives. Delete the guard file and restore the loop. `deadline_audit_test.go:45` stays the timeout gate.
- `deadline_audit_test.go:59-286` has 11 near-identical fixture tests for the scanner. Keep the gate and fold them into one table.
- `git_fastpath_selftest_test.go` (116) tests a TestMain speed helper. Keep only the same-git-version check at 14.
- `image_fixture_test.go:88-247` is a PDF cross-reference parser used only by the fixture's own test at 223. Production detects PDFs by header bytes (`env_local_image_test.go:165`), and only this test calls the parser. Delete both, and keep the fixture.
- `entrykind_audit_test.go:133` and 391 are real behavior checks. 152, 415 and 436 guard an exemption list that is empty today. The file's comments record that deleting the `noProductionProducer` label was already considered and rejected, so ask before removing these three.
About -640 without the entrykind part.

### 14. Goal-interleave tests share one cloned script (medium, duplicate-tests)
`notification_test.go:778, 1083, 1219, 1289` each build the same seven-step script. 1083 (GoalContinuesInlineWithoutKickFunc) repeats 778: neither sets a kick function and both check inline completion. 778 also checks three continuations and one complete GoalEnded.
Plan: one script builder, delete 1083 with survivor 778 (mutation: drop the inline continue). Add `requireDeliveredOnce` for the state, count and history trio repeated in about eight tests. Keep 1219 and 1289. About -190.

### 15. Spawn-and-capture setup is repeated for one assertion (medium, duplicate-helpers)
`builtin_agents_test.go:431, 466, 500, 571, 664, 699, 740, 781` and `plugin_agents_integration_test.go:100, 151, 403, 526, 593` each build a session, namer and adapter, spawn a child, wait, and inspect one request.
Plan: `spawnAndCapture(t, cfg, args) llm.Request` in the subagent helpers. Fold the explorer definition tests at 165, 192, 225, 238 and 284. Delete `plugin_agents_integration_test.go:354`; the served-model subtest of 249 pins the same branch. About -330.

### 16. One-shot delegate resume tests repeat a long fixture (medium, duplicate-helpers)
`oneshot_ceremony_test.go:405` (397 lines) and 803 (299 lines). The create, save meta, close, restore sequence is written five times although `resumeRestoredChildTools` exists inside 803. The nested grandchild adapter script, about 70 lines, is copied between them.
Plan: lift `resumeRestoredChildTools` to file scope and share one grandchild script. Turn the denied, allowed and ceiling cases into rows. About -260.

### 17. Attachment integration tests repeat promotion branches (medium, duplicate-tests)
`attachment_persist_test.go:199, 239, 279` pin collision, symlink and exhaustion in `promoteStagedAttachment`. `image_persist_test.go:728, 775, 913, 566` drive the same function through a whole turn. The same fixture image and ProcessInput block appears throughout.
Plan: one ProcessInput table with a `plant` function for symlink, planted file and same-bytes symlink. Same-bytes is not covered at unit level, so it stays. Keep 566 (warning) and 534, 813, 954 (directory rules). Merge the restricted and read-only rows at 477 and 509. About -170.

### 18. Token-budget warning tests: pasted setup and a round-label file name (medium, organization)
`final_fix_warning_test.go` is named for a review round and holds 12 budget and compaction warning tests with 14 `NewSession(` lines. 327, 357 and 389 are the same no-context-manager case with three error sources.
Plan: rename to `token_budget_warning_test.go`, add one local session helper, and table those three with their request counts. Replace fragments such as "Output allocation reduced" with `WarningCodeContextBudget`, already asserted at 93. Rename `hook_field_corrections_test.go` to `hook_input_fields_test.go`. About -170.

### 19. API-log attribution setup is pasted (low, duplicate-helpers)
`apilog_session_attribution_test.go` creates a client and session logger 16 times and ends most cases with the same close-and-assert block. The attributed check is written inline at 63 and 153 although `assertSessionAPILogAttributed` exists at 230.
Plan: `newLoggedClient(t, adapter)` returning client, state dir and logger. Table the three subtests of 522. About -150.

### 20. The same tool-result finder has at least six copies (medium, duplicate-helpers, cross-cutting)
Find a tool result by call id in a request: `apilog_session_attribution_test.go:856`, `codemode_agents_test.go:96`, `delegate_disposal_hint_test.go:304`, `sandbox_delegate_live_test.go:41`, `session_invalid_image_test.go:112`, `provider_image_cap_recovery_test.go:72`, plus a hardcoded id at `session_document_rejection_test.go:30`. `builtin_skills_test.go` writes the loop inline five more times.
Plan: keep one pointer-returning finder and one text wrapper in `testkit_test.go`. Note that `codemode_agents_test.go:96` searches backward, so check ids that repeat. About -110.

### 21. Event collectors have many copies (medium, duplicate-helpers, cross-cutting)
- Lossless, joined: `file_attachments_test.go:46`, `session_budget_test.go:471`, `session_drain_as_steer_turn_boundary_test.go:100`.
- Goroutine over Events: `integration_smoke_test.go:60`, `session_parity_test.go:58`, `session_skill_activation_test.go:554`, `final_fix_warning_test.go:18`.
- Non-blocking: `delegate_inline_test.go:535`, `session_attention_test.go:4278`, `session_environment_rollback_regression_test.go:234`, `session_jobtree_drain_stall_test.go:17`, `session_slash_command_test.go:30`, `session_worktree_sweep_test.go:326`.
168 lines in 87 agent test files range over an `Events()` channel by hand.
Plan: three kit helpers (`recordEvents`, `drainEvents`, `drainPendingEvents`) and one `warningsIn` filter. The families differ: lossless marks a session served, so do not merge across them. About -170.

### 22. Setup the kit already provides (medium, missing-kit, cross-cutting)
- `AgentsDocPath: ... "no-personal-AGENTS.md"`: 75 lines in this slice, 128 in 36 agent test files. TestMain already pins HOME and XDG_CONFIG_HOME to an empty home, and an empty path resolves there (`session_init.go:2290`).
- `context.WithTimeout(context.Background()`: 62 lines in this slice, against `tripwireCtx`. Package-wide, 319 lines use the 30-second form.
- `NewSession(` with a pasted namer and error check: 97 `withTestSessionNamer(` lines in this slice.
Plan: prove the path redundant with one test that plants no file, then remove it file by file inside other PRs. Do not open a sweep PR. About -250 in this slice.

### 23. Prose and copy oracles (medium, weak-oracle)
testing.md bars matching prompt prose and human text. Sites: `builtin_agents_test.go:160, 225, 462, 496`; `deferred_tools_test.go:143` (prompt sentences); `codemode_transparent_results_test.go:911, 960`; `codemode_papercuts_test.go:223, 260`; `oneshot_ceremony_test.go:146`; `hook_warnings_test.go:56, 124`; `apilog_session_attribution_test.go:782` (refusal text); `final_fix_warning_test.go:93, 243, 424`.
`failure_steering_test.go:253` compares whole sentences, then 389, 405, 457, 483 and 501 check for fragments of the same composer. The exact table already implies them, except two cases in 405 (one silent stall, and a fallback content filter with no salvage).
Plan: move those two rows into the table and delete the five. Elsewhere assert codes, event names, tool names or prompt data. About -230.

### 24. Constant and JSON-tag readbacks (low, over-testing)
`events_test.go:27, 50, 70, 97, 109`. Keep 131, which pins that usage always ships. 97 repeats 70 with another exit code.
Plan: one table for the three wire shapes; delete 97 and 109. About -60.

### 25. History in comments (low, docs)
52 matches in 16 files for issue numbers, "kata", "PRE-FIX", "Before the fix" or "RED guard". Most: `deadline_sweep_residue` (9), `notification` (8), `entrykind_audit` (7), `apilog_session_attribution` (7), `git_snapshot` (5). AGENTS.md puts history in the commit message. The entrykind file spends about 25 lines on the history of one unused label (55-79).
Plan: when a file is edited for another finding, keep the invariant and cut the history. About -90.

## Recommended sequence

1. Fix the false oracles: 3, then 2.
2. Delete what never runs or tests itself: 1, 13 (without entrykind), 5, 7.
3. Put one plugin fixture in place: 8 and 9 together.
4. Decide on memory eval (4) with Jesse, since the docs describe it as intended.
5. Consolidate the finders and collectors: 20 and 21, before the large files adopt them.
6. Reshape the large files: 6, 11, 14, 15, 16, 17, 18, 19. Split files only as separate pure moves.
7. Do 12, 22, 23, 24 and 25 inside those PRs.
8. Measure 10 before changing it.

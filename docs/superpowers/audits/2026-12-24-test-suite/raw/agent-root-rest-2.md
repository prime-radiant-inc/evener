# Test audit slice: agent-root-rest-2

All paths are under `agent/` unless they say otherwise. No tests, builds or benchmarks were run. Net line changes are estimates.

## Health

The session-level tests here are mostly good: they drive real sessions through a scripted provider and check requests, transcripts and events. The largest cost is tests in the wrong package. Task store, provider profile and skill discovery tests were left in agent root after the code moved to subpackages with their own suites. A second cost is test-only code: former production methods live on in test files, some tests check only those, and one schema engine serves a shape no tool has. Several tests match prompt or error wording, and a few of those would pass after a rewording even if the behavior broke. No product defect was confirmed.

### What was read

- In full: task_store, registry_schemafuzz, test_only_helpers, wrappers_for_tests, profile, profile_overrides, s4cov_transcript_read, responses_continuation_eligibility, system_prompt_prefix, system_prompt_shell_guidance, read_transcript_description, skills, runtime_dir, both provider_instance files, and prompt_instruction_docs.
- Large part: tool_output_fold, task4_token_budget, system_prompt, registry_schema_projection, sandbox_delegate_degrade, sandbox_delegate_floor, testkit.
- Sampled: sandbox_delegate_create, sandbox_delegate_role_floor, settlement_salvage, wait_shaped, round_recorder, salvage, sdk_alignment, use_skill_doc, sandbox_infra, tree_counter, snapshot, post_tool_batch_hook, round_timings, task_reminders, steering_tool_gate, steering_kind_coverage, skills_live, upgrade_runbook and sessioninit_bench.
- Not opened beyond names, line counts and pattern searches: every other file, including tool_web_fetch, tool_call_wire_fixture, tool_mode, status, tools_only, workspace_commit, workspace_prefix_copy, provider_image_* and project_docs. No finding here is a verdict on those files.

The shared measurement run had not finished the agent package when it was read, so this report ranks nothing by time.

## Findings

### agent-root-rest-2-1: 40 TaskStore tests in the agent root package re-test agent/task

**high**, duplicate-tests, net -1000 lines

Where: task_store_test.go:21-1420, 2147-2215 (the TestTaskStore_*/TestTask_* functions); survivors in task/task_store_test.go

About 1,180 lines use only `taskpkg.NewTaskStore` and its exported API, never a Session. Most have a twin in `agent/task/task_store_test.go`:

| Root test (line) | Survivor in task/task_store_test.go |
|---|---|
| AppendAndView 85 | TestAppend_AssignsIDsStatusTypeAndStamps 25 |
| UpdateStatus 119, TimestampsMinted 21 (in-memory half) | TestUpdate_StatusNotesTimestampsAndCompletion 158, StampsCompletedAtOnTerminalSettle 189 |
| UpdateRejectsUnknownID 148, InvalidStatus 183, MultipleInProgressInBatch 198 | TestUpdate_RejectsInvalidStatusUnknownIDAndDoubleInProgress 447 |
| UpdateRejectsInProgressWhenOneAlreadyExists 230 | TestUpdate_DoubleInProgress_NamesTheBlockingTask 473 |
| UpdateDependsOn 1029 | TestUpdate_DependsOnChangeAndClear 426 |
| AppendRejectsInvalidDependency 1064, IntraBatchCycle 1151 | TestAppend_SelfDependencyAndCycleRejected 144, TestAppend_UnknownDependencyRollsBackNextID 129 |
| AppendRestoresNextIDOnFailure 1167 | TestAppend_UnknownDependencyRollsBackNextID 129 |
| UpdateRejectsNonexistentDependency 1090 | TestTaskUpdate_EmptyStatusStillValidates 931 |
| NextEligible 1206, Progress 1310, CurrentInProgress 2215 | 598, 583, 618 |
| PopulateFromTemplates* 672, 708, 754 | 635, 664 |
| ViewReturnsCopy 412, UpdateWithNotes 471 | 685 and 730, 896 |

Plan: Move the behaviors with no twin into `agent/task` as tables (about 120 lines): disk round trips of timestamps, depends_on, notes, reasoning_effort and Insert (320, 649, 998, 2147, 2175); session scoping (436); done-then-start-another (264); the two-update and transitive cycles (about 1109-1150); reasoning-effort update and omission (583, 611); NextEligibleSkipsInProgress 1255; NextEligibleCancelledSatisfiesDeps 1284; UpdateOmittedDependsOnPreserves 1347; UpdateOnlyChangesStatus 359; next ID after reload. Delete the root copies. Keep the TestTaskListTool_* and shared-store tests in agent root.

Risk and proof: A residue missed in the move. Seed at PR time: drop depends_on from the persisted record, accept a transitive cycle, let a cancelled dependency block, skip the next-ID rollback. Each must fail a test in agent/task.

### agent-root-rest-2-2: Test files hold about 50 production-shaped methods, and some tests cover only those methods

**high**, dead-code, net -600 lines

Where: wrappers_for_tests_test.go:31,77,81,183,209,252,277,284; test_only_helpers_test.go:39,56,87,109,138,146,169,196,217,242,266; historical_jobs.go:7; session.go:4074; jobs.go:642,1494; sandbox_delegate.go:660; jobs_activity_past.go:29

The two files (692 lines) keep former production functions alive as test-only methods. A test whose subject is one of these proves nothing about the product. Subjects and their tests:

- `localEnvPolicyFromName`: subagents_branches_test.go:304,511,519,527,535; subagents_covtest_test.go:353; cov_s5_subagents_helpers_test.go:55.
- `LoadSessionHistoricalJobRecords`: cov_s1_job_log_helpers_test.go:50,69,86,94; agent_misc_program_fuzz_test.go:250,361,374. Its seam `var historicalJobsStat = os.Stat` is the whole of production file `historical_jobs.go`, and no production code reads it.
- `cloneSandboxSnapshot`, `sandboxPolicyFromSnapshot`: sandbox_delegate_covtest_test.go:186,195,220,230,240,261.
- `watchSendArg`, `isEmptyWatchSend`: session_tools_jobs_covtest2_test.go:496,533; session_tools_jobs_seed100_range_d_test.go:55-58.
- `inputPersistFailureBatch`: delegate_tree_start_branches_test.go:445,480,494.
- `createJobOutputForID`: jobs_covtest2_test.go:163,192. `noteJobActivity`: jobs_cov_test.go:15, jobs_pure_covtest_test.go:160.
- `aggregateWatchStatuses`: watch_status_descendant_test.go:11,39. `resolveLiveModelProfile`: cov_s5_helpers_test.go:81. `isRootOnlyJobPresenceTool`: subagents_branches_test.go:142.

Production comments still describe these as live. `session.go:4074` says "writeTranscript and writeTranscriptDurable are the only two doors to the writer", but both are defined only in wrappers_for_tests_test.go:277,284.

Plan: 1. For each subject above, confirm the production path has its own behavior test, then delete the tests and the helper together. 2. Delete `historical_jobs.go`. 3. Correct the five stale production comments. 4. Keep the thin adapters with many callers (watchCount, writeTranscript, completionSnapshot, jobWatchTool, noteDelegateAttention) and merge both files into one `agent_helpers_test.go`. Check readOutputHead users one at a time: jobs_output_visible_test.go:46,82 uses it to reach real closed-output reads.

Risk and proof: Some fuzz targets call these helpers as part of a longer program; drop only the dead call. Coordinate with the slices that own the cov_* files.

### agent-root-rest-2-3: A 400-line schema projection engine supports a schema shape no tool ships

**high**, dead-code, net -615 lines

Where: registry_schema_projection_test.go:18-633; registry_schemafuzz_test.go:86

Lines 235-633 implement a JSON-schema `oneOf` projector in test code. The file says at 46-50 that "no core tool ships a oneOf disjunction" and that the delegate tool's old `oneOf` was replaced by an enum. `TestProjectToolSchemaUsesRealCapableToolShape` (53) asserts every core tool returns `errProjectionNotNeeded`. The other five tests check the projector against synthetic schemas. The only outside caller, registry_schemafuzz_test.go:86, therefore always takes the branch at 356 that returns `schemagen.Generator(root, schemagen.Valid)`. testing.md names tests of test-only helpers as deletion candidates.

Plan: Call `schemagen.Generator(td.params, schemagen.Valid)` directly in the fuzz test and delete the file. If wanted, keep a short loop in the fuzz setup that fails when a core schema contains `oneOf`, so the generator gap is noticed.

Risk and proof: A future combinator schema would need generator support in fuzz/schemagen. The optional loop makes that loud.

### agent-root-rest-2-4: Fold tests set model context windows from a hand-measured prompt size

**medium**, flaky-risk, net +10 lines

Where: tool_output_fold_test.go:477-483 (good pattern), 540, 583-590, 654, 727-735

The first tight-budget case computes `baseEst := llm.EstimateInputTokens(req).Tokens` and sets the window to `baseEst+3_500`. Its siblings use fixed windows: 9_500 (540), 15_200 (590, with the comment "Preview request totals ~14,731 tokens (including tool schemas); window=15,200 leaves ~469 output tokens"), and 18_500 (about 727-735). The totals include the live system prompt and every tool description. A prompt or tool edit of a few hundred tokens breaks the test, or moves it onto a different admission branch while it still passes.

Plan: Compute each window from the measured request, as the first case does. For the fallback subtests, capture the estimate in the primary adapter call and set the fallback cap from it. Assert the premise: the preview request is over budget and the digest request is under.

Risk and proof: None to coverage; the same branches are reached by construction.

### agent-root-rest-2-5: Prompt, steering and error wording is used as the oracle

**medium**, weak-oracle, net -180 lines

Where: system_prompt_shell_guidance_test.go:13-68; read_transcript_description_test.go:13-44; profile_test.go:216,230,1034,1104; system_prompt_test.go:680,699; settlement_salvage_test.go:270,319-322,433,442,605; sandbox_delegate_create_test.go:187,310,332,360,636; sandbox_delegate_floor_test.go:33,109,123,130,212; task_reminders_test.go:167; steering_tool_gate_test.go:246,283; task_store_test.go:225,257

testing.md forbids asserting on copy or prompt prose. Examples: settlement_salvage_test.go:319 defines the full interrupt sentence "rather than read from the production constant so the test pins the text a model actually reads"; sandbox_delegate_create_test.go:310 compares the whole line "restricted (network on) — fixed for this session"; system_prompt_shell_guidance_test.go checks for "run tests/linters bare". Eight files in the slice match `err.Error()` or `.Err.Error()` text.

Negative checks are the worse half: settlement_salvage_test.go:360 and 527 assert that the interrupt sentence is absent, so a rewording makes them pass whatever happens.

Plan: Use `SteeringKind` for steering turns (the same file already checks SteeringKindInterruptedSalvage at 436). Assert the sandbox mode, network and scratch path as separate values. Keep tool-name and tag checks, which are structural. For sandbox floor errors, keep the `invalid_request:` code and check the returned policy; drop the sentence matches. Delete the pure prose pins (shell guidance bullets, transcript description, diagram guidance).

Risk and proof: For each edited test, remove the behavior in production (for example, stop emitting interrupt steering) and confirm it fails.

### agent-root-rest-2-6: profile_test.go and profile_overrides_test.go re-test agent/provider

**medium**, duplicate-tests, net -800 lines

Where: profile_test.go:37,139,260-445,454,512,571,595,673,682,689,710,730,740,910,1210,1248,1260; profile_overrides_test.go:37,77,93,139,188,208; survivors provider/profile_test.go:91,133,176,195,234 and provider/profile_overrides_test.go:16,153

Both files call functions defined in `agent/provider` (`WithModel`, `WithCommunicateOutputSchema`, `WithAllowedDecisions`, provider options, caps).

- Surfaces and toolsets 37, 673 -> TestResolveProfileSurfaceConventions:91
- Provider options 682, 689 -> TestProfileProviderOptionsByProtocol:176
- MaxOutputTokens 710, SupportsReasoning 730, KnowledgeCutoff 740, effort levels 1248, 1260 -> TestProfileFactsComeFromCaps:133
- WithModel variants 260-445, 571, 595 -> TestWithModelAndCrossProviderRef:195 (419 also repeats the rows of 317)
- Schema carry 454, 512 -> TestWithModelCarriesCommunicateOverrides:234
- Override schema 37, 77, 93, 139, 188, 208 -> TestWithCommunicateOutputSchema:16, TestWithAllowedDecisions:153

Inside the file, 139 is contained by the exact list at 65, and 1210 by 1220. Six comments only say that a test moved elsewhere (297, 410, 586, 630, 647, 1243).

Plan: Delete the copies. Add any missing row (namespaced OpenRouter model, block_only_high thresholds from 910) to the provider tables. Move RejectsInvalidSchema:225 and BothApplied:296 to provider. Keep the tests that need agent code: wire-name mapping (176, 776-908), tool registry (1042-1121) and RegistryPreservesDecisionSchema:104.

Risk and proof: Seed: drop the namespace on WithModel; lose the schema override on WithModel; ignore caps.MaxOutputTokens. The provider tests must fail.

### agent-root-rest-2-7: task_list effort-enum schema is checked by three tests

**low**, duplicate-tests, net -85 lines

Where: task_store_test.go:516; profile_test.go:1273,1299; provider/profile_reasoning_resolution_test.go:158

All three walk the task_list schema and compare the effort enum with the model's ladder. The profile_test.go copy has a 54-line extractor that stops at its first match, so it checks only the update branch. The one at 516 checks add, update and the type enum.

Plan: Delete profile_test.go:1273 and its extractor. Keep 516 for the full schema shape and 158 for the per-ladder rows.

Risk and proof: Seed: hard-code the enum in the update branch only; 516 must fail.

### agent-root-rest-2-8: Two provider-instance integration files cover the same switch and routing behavior

**medium**, duplicate-tests, net -280 lines

Where: provider_instance_1b_integration_test.go:86,125,166,276,354; provider_instance_integration_test.go:76,144,216

TestPhase1b_SetModel_Work2_PreservesOutputSchema:276 and TestProviderInstance_CrossInstanceSwitch_PreservesOverrideAndIdentity:144 run the same steps with the same `my_field` schema and the same assertions; they differ in the resolver (real registry versus a hand-written one). Prompt-cache stamping is checked at 1b:166 and at 76. TestPhase1b_ClientRouting:86 tests llm.Client routing over fake adapters, and TestPhase1b_PerInstanceOAuth:220 tests only `auth/openai`; neither uses agent code. The names carry a phase label, and the headers cite spec sections and assertion numbers.

Plan: Merge into `provider_instance_test.go` on the registry-backed fixture. Keep one switch test (276, real resolver), the resolve table 125, resume 354, the full-turn test 76 and the Google wire-name switch 216. Delete 144 and the prompt-cache half of 166. Before removing 86 and 220, check that llm and auth/openai cover per-name routing and per-instance auth files; move them there if they do not.

Risk and proof: Seed: drop the communicate override in SetModel; stamp req.Provider with the base provider id.

### agent-root-rest-2-9: Transcript reader tests repeat the same malformed inputs per reader

**medium**, duplicate-tests, net -200 lines

Where: s4cov_transcript_read_test.go:125,146,155,164,174,183,192,235,247,258,281,311,349,359-450; transcript_test.go:488,549,601,616

The file covers three readers with separate functions for empty file (146, 174, 235), bad header (155, 183, 258), open failure (164, 192, 349) and corrupt interior line (125, 281). Its first two tests already show the table form over all readers. UnknownKind:311 repeats the 'unknown record' case of TestTranscriptReadersRejectUnsupportedFormat:24. The empty-file case also exists at transcript_test.go:601. The file name is a coverage-wave label.

Plan: One table of (input, expected outcome) run over the three readers; one table for parentBucketAndID. Rename to `transcript_read_test.go`. Replace the six error-text matches with error presence or typed errors. Remove transcript_test.go:601 once the table has the row.

Risk and proof: Readers may differ in how they treat a bad interior line; keep the expected outcome per reader in the table.

### agent-root-rest-2-10: Continuation eligibility tests are one table written as 20 functions

**medium**, duplicate-tests, net -230 lines

Where: responses_continuation_eligibility_test.go:80,96,112,128,152,167,181,196,215,234,261,278,305,329,503,535 and 405-480

The first group builds a history and config, calls one function, and compares HistoryMode, Reason and sometimes the delta kinds. The five reservation tests at 405-480 have the same shape as each other. The Reason codes are structured tokens and make a good oracle.

Plan: Two tables with named rows. Keep 17, 64 and 361 as they are. No case is dropped.

### agent-root-rest-2-11: Token-budget tests repeat a two-provider setup, and the file is named after a plan task

**medium**, duplicate-helpers, net -200 lines

Where: task4_token_budget_test.go:21,76,129,227,277,326,492,523,556,604,675,709,771,826,868

The file has 25 tests. `sess.strategy = nil` appears 14 times. Fallback tests repeat a primary and a fallback adapter, two profiles, a `Resolved()`/`Caps`/`WithResolved` edit, a session, `ModelFallbacks` and `resolveProfile`. Tests 492 and 523 differ in one scripted response. Line 59 logs with t.Logf, and 76 and 129 mostly check that no error came back.

Plan: Add file-local `budgetProfile(id, model, window, maxOut)` and `newBudgetFallbackSession(t, primary, fallback)`; each has more than ten callers. Table 492 with 523. Rename to `session_token_budget_test.go` and rename `task4LargePNG`.

### agent-root-rest-2-12: Fold tests repeat corpus, config and tool-call literals

**medium**, duplicate-helpers, net -350 lines

Where: tool_output_fold_test.go (18 `no-AGENTS.md` configs, for example 494-499 and 555-561; tool-call literals 485-490, 519-524, 591-596)

The 1,949-line file has 14 tests. It builds the same state, memory and AGENTS path config 18 times and about 15 inline sentinel corpora, and it repeats full ToolCallData literals. About 24 single-file tool-call builders exist across the agent root package (for example liveDelegateToolCall at sandbox_delegate_live_test.go:36 and useSkillDocCall at use_skill_doc_test.go:43).

Plan: Add file-local `foldConfig(t, projectID)` and `writeSentinelCorpus(...)`. Put one `toolCall(id, name, args)` beside ToolCallResponse in agenttest and replace the single-file builders as their files are touched.

### agent-root-rest-2-13: Task tool tests repeat setup, and two of them cannot fail for their stated reason

**medium**, weak-oracle, net -220 lines

Where: task_store_test.go:1427-1505,1686,1726,1771,1812,1989,2038,2077

About 12 tests write out a client, an adapter, `newSession` options that match its defaults, and raw `sess.reg.ExecuteCall` blocks. The four completion tests at 1686-1812 share their add, finish and assert steps. The auto-advance test at 1427 loops over ToolState and checks task 2 only if it finds it, so a response that omits task 2 passes. SharedTaskStore_IsolatedByDefault:2077 never spawns a child: it builds a second, unrelated session with `newSession` and finds its store empty, so it passes even if children always share the parent's store. SharedTaskStore_ChildUsesParentStore:1989 injects the shared store by hand while 2038 goes through the real config path.

Plan: Use plain `newSession(t)` and the existing `callTool` helper (wait_shaped_test.go:25). Fail at 1427 when task 2 is absent. Rewrite 2077 on `prepareStableChild`, as 2038 does. Delete 1989 after confirming 2038 checks a child write reaching the parent. Move the result to `task_list_tool_test.go`.

Risk and proof: Seed: omit the auto-advanced task from ToolState; the fixed test must fail. Always pass the parent store to children; the rewritten isolation test must fail.

### agent-root-rest-2-14: skills_test.go tests the skill package from agent root

**medium**, organization, net -220 lines

Where: skills_test.go:62-293; survivors skill/discovery_test.go:30,43,249, skill/metadata_test.go:101,240, skill/load_test.go:16,52, skill/cov_s5_skills_test.go:34,68

All ten tests call only `skill.Discover` and `skill.Load`. TestSkillDiscoveryPrecedence walks every root in order, including nested cwd over project root and extra dirs over project, which covers DeeperShadows, ExtraDirs and ExtraDirShadows. InvalidWinnerAndDiagnostics:249 passes a missing extra dir. ValidateRequiredMetadata:101 has the missing name and description rows. AllowedToolsForms:240 covers the array form.

Plan: Delete the ten tests. Keep the shared fixture writers and `loadSkillBody` where other agent tests use them. If no skill test checks that two skills in one root are both listed, add that assertion to discovery_test.go.

Risk and proof: Seed: reverse extra-dir order; stop at the first skill in a root.

### agent-root-rest-2-15: Delegate sandbox policy tests exist twice

**medium**, duplicate-tests, net -110 lines

Where: sandbox_delegate_floor_test.go:16,116,141,184,226 (survivors, this slice); sandbox_delegate_covtest_test.go:14,24,36,50,60,70,81,95,106 (other slice)

I read both files. Unknown mode is tested with the same call at covtest:50 and floor:226. Off with a network argument is covtest:70 and floor:116. Off without one is covtest:81 and floor:56. Net-only requests are covtest:14,24,36 and floor:184, where the floor version also checks the mode and network values that covtest:36 leaves as `pol != nil`. Net escalation is covtest:95 and floor:141.

Plan: Delete the nine covtest functions. Add two rows to the floor tests: off under a read-only parent, and read-only net-off under a read-only parent. This is a cov_* prune that Jesse has already approved in principle.

Risk and proof: Seed: return the parent's network when the request sets it; allow off under read-only.

### agent-root-rest-2-16: Sandbox delegate setup is written out in each file

**low**, duplicate-helpers, net -110 lines

Where: sandbox_delegate_test.go:43,57,214-235; sandbox_delegate_create_test.go:200-222,245-262; sandbox_delegate_degrade_test.go:211-233,453; sandbox_delegate_role_floor_test.go:16-39

Twelve files (4,147 lines) cover delegate sandboxing. `sbxDelegateSessionWithProber` already builds the usual config, but four places repeat the same testConfig block to add a client factory or a lane. The two spawn-failure scratch tests, create:200 and degrade:211, differ in host facts and delegate arguments only. The shared helpers are spread over three files.

Plan: Let the existing helper take extra session options and use it at the four sites. Table create:200 with degrade:211. Move the sbx* helpers to `sandbox_delegate_helpers_test.go`.

### agent-root-rest-2-17: Five local fake adapters repeat the shared kit

**low**, duplicate-helpers, net -70 lines

Where: snapshot_test.go:20-53; post_tool_batch_hook_test.go:35-75; round_timings_test.go:18-35; tree_counter_test.go (firstCompleteThenBlockAdapter); provider_idle_config_test.go (visionIdleCaptureAdapter)

`choiceAdapter` records requests, calls a function and stamps provider and model. `agenttest.ModelTrackingAdapter` (internal/agenttest/agenttest.go:110) does the same; the one difference is that choiceAdapter passes the round number. A search finds 34 agent test files that contain a `Complete(ctx context.Context, req llm.Request)` line.

Plan: Replace snapshotFakeAdapter and choiceAdapter with the kit types, counting rounds in the closure. Leave the blocking and latency adapters unless a second user appears.

### agent-root-rest-2-18: The paced re-drive test relies on a fixed 100 ms sleep

**low**, flaky-risk, net +0 lines

Where: tree_counter_test.go:506,186-189,528-531

The test sleeps 100 ms and then asserts that nothing has launched. Its own comment explains that the counter check alone can pass after an early launch. The production wait is `s.sclock().After(driveRedriveMinInterval)` (subagents.go:2377), so the clock can already be faked. A slow host can run past the pacing interval and fail; a stalled goroutine can pass without reaching the code. The poll loops at 186 and 528 have a five-second limit.

Plan: Build the session with the testkit `withClock` option and a fake clock. Wait until the re-drive is blocked on the clock, assert nothing launched, then advance by `driveRedriveMinInterval`. No production change is needed.

Risk and proof: The fake clock also drives other timers in the session; check that none fires early. Seed: remove the pacing wait.

### agent-root-rest-2-19: Tests for Windows do not run on any supported platform

**low**, never-runs, net -80 lines

Where: state_dir_anchor_windows_test.go:1-63; sandbox_delegate_degrade_test.go:76-93

Evener ships for Linux and Darwin only. The first file has three tests behind a Windows build constraint, so no gate runs them. The second is a normal test that feeds `HostFacts{OS: "windows"}`; its refusal behavior is also covered by the openat2 case at 99-116.

Plan: Delete the file and the Windows-facts test. Keep the secure-open test.

### agent-root-rest-2-20: Other tests sit in the wrong package, or repeat a neighbor

**low**, organization, net -130 lines

Where: sdk_alignment_test.go:13-123; runtime_dir_test.go:14,33,64,112; workspace_test.go, workspace_info_test.go, workspace_info_meta_test.go, workspace_info_include_test.go; round_recorder_test.go:40-145; salvage_test.go:37-112

sdk_alignment_test.go tests only `agent/internal/tool` registration, and internal/tool/cov_s4_tool_test.go:434 already checks the bridged Execute. RuntimeDir_NoGit:33 makes the same assertion as ProjectIdentity:14, since neither has a git repo; XDGDefault:64 is contained in the last part of 112. ScanWorkspace tests (25) are split over four files with two file-writing helpers (touchFile, writeWorkspaceFile).

Plan: Move sdk_alignment's preset-Execute and non-map cases to internal/tool and delete the bridge copy. Delete the two runtime-dir copies. Merge the workspace files into `workspace_info_test.go` (918 lines) with one helper. Table the six salvageText cases.

### agent-root-rest-2-21: File and test names carry plan, phase and coverage labels

**low**, organization, net +0 lines

Where: task4_token_budget_test.go; s4cov_transcript_read_test.go; provider_instance_1b_integration_test.go (TestPhase1b_*); recoverable_tool_output_e2e_test.go (task7* helpers); task_store_test.go ("Task 4:" to "Task 8" and "WS3" comments)

AGENTS.md says no test file or name carries a sprint, round, pass or coverage label, and that history belongs in commit messages.

Plan: Rename in the same PR that refactors each file, never separately. Rename the task7* helpers by what they build.

Estimated net change if all are done: about -5470 lines. Some removals fall in files owned by other slices.

## Recommended sequence

1. Delete the schema projection engine (3) and the Windows tests (19). They are self-contained.
2. Move or delete the tests that belong to subpackages: task store (1), profiles (6, 7), skills (14). One PR per package, each with seeded mutations.
3. Remove the test-only methods and their tests (2), together with the approved cov_* prune (15).
4. Fix the fold-test windows (4) and the wording checks (5). These improve what the tests catch.
5. Fold the clone families and setup (8 to 13, 16, 17, 20), renaming files in the same PRs (21).
6. Move the paced re-drive test to the fake clock (18).

For each removal, list the tests before and after with `scripts/ops/test-inventory.sh` and record the mutation proof in the PR.

## Inventory

110 files, 39250 lines, 741 tests, 0 fuzz targets, 4 benchmarks. Parallel counts every `t.Parallel()` call, subtests included.

| File | Lines | Tests | Bench | Parallel calls | Sleeps |
|---|---:|---:|---:|---:|---:|
| task_store_test.go | 2251 | 59 | 0 | 57 | 0 |
| tool_output_fold_test.go | 1949 | 14 | 0 | 24 | 0 |
| profile_test.go | 1480 | 55 | 0 | 55 | 0 |
| status_test.go | 1132 | 22 | 0 | 19 | 0 |
| use_skill_doc_test.go | 997 | 27 | 0 | 28 | 0 |
| tool_web_fetch_test.go | 962 | 16 | 0 | 13 | 0 |
| task4_token_budget_test.go | 933 | 25 | 0 | 25 | 0 |
| tool_call_wire_fixture_test.go | 924 | 3 | 0 | 3 | 0 |
| tool_mode_test.go | 821 | 6 | 0 | 7 | 0 |
| system_prompt_test.go | 800 | 11 | 0 | 15 | 0 |
| tools_only_test.go | 794 | 7 | 0 | 7 | 0 |
| snapshot_test.go | 673 | 12 | 0 | 12 | 0 |
| sandbox_delegate_create_test.go | 642 | 13 | 0 | 10 | 0 |
| settlement_salvage_test.go | 639 | 8 | 0 | 8 | 0 |
| registry_schema_projection_test.go | 633 | 6 | 0 | 6 | 0 |
| sandbox_delegate_test.go | 633 | 10 | 0 | 7 | 0 |
| skills_live_test.go | 595 | 1 | 0 | 0 | 0 |
| provider_image_cap_recovery_test.go | 581 | 10 | 0 | 13 | 0 |
| post_tool_batch_hook_test.go | 580 | 9 | 0 | 9 | 0 |
| workspace_prefix_copy_test.go | 577 | 1 | 0 | 10 | 0 |
| responses_continuation_eligibility_test.go | 572 | 24 | 0 | 26 | 0 |
| sandbox_delegate_contract_test.go | 559 | 9 | 0 | 9 | 0 |
| tree_counter_test.go | 537 | 13 | 0 | 11 | 3 |
| sandbox_delegate_degrade_test.go | 491 | 12 | 0 | 9 | 0 |
| project_docs_test.go | 479 | 21 | 0 | 15 | 0 |
| sandbox_infra_test.go | 475 | 12 | 0 | 0 | 0 |
| workspace_commit_test.go | 462 | 1 | 0 | 7 | 0 |
| task_workflow_test.go | 451 | 13 | 0 | 13 | 0 |
| s4cov_transcript_read_test.go | 450 | 23 | 0 | 31 | 0 |
| reap_background_jobs_unix_test.go | 447 | 11 | 0 | 11 | 2 |
| provider_failure_e2e_test.go | 444 | 3 | 0 | 3 | 0 |
| skill_reload_selection_test.go | 440 | 14 | 0 | 14 | 0 |
| provider_image_recovery_test.go | 439 | 1 | 0 | 2 | 0 |
| sandbox_delegate_role_floor_test.go | 439 | 6 | 0 | 4 | 0 |
| registry_schemafuzz_test.go | 431 | 2 | 0 | 2 | 0 |
| provider_instance_1b_integration_test.go | 402 | 6 | 0 | 6 | 0 |
| tool_web_search_test.go | 402 | 2 | 0 | 5 | 0 |
| test_only_helpers_test.go | 400 | 0 | 0 | 0 | 0 |
| summary_failure_journey_test.go | 394 | 4 | 0 | 0 | 0 |
| steering_notification_wire_fixture_test.go | 376 | 1 | 0 | 1 | 0 |
| testkit_test.go | 368 | 0 | 0 | 0 | 0 |
| result_tool_name_test.go | 366 | 11 | 0 | 1 | 0 |
| recoverable_tool_output_e2e_test.go | 351 | 2 | 0 | 1 | 0 |
| profile_overrides_test.go | 338 | 11 | 0 | 11 | 0 |
| serialization_test.go | 317 | 8 | 0 | 8 | 0 |
| wait_shaped_test.go | 312 | 11 | 0 | 14 | 0 |
| plugin_revision_preservation_test.go | 311 | 2 | 0 | 2 | 0 |
| workspace_test.go | 310 | 12 | 0 | 13 | 0 |
| provider_refusal_warning_test.go | 304 | 4 | 0 | 4 | 0 |
| skills_test.go | 293 | 10 | 0 | 11 | 0 |
| steering_tool_gate_test.go | 293 | 11 | 0 | 11 | 0 |
| round_recorder_test.go | 292 | 10 | 0 | 10 | 0 |
| system_event_wire_fixture_test.go | 292 | 1 | 0 | 1 | 0 |
| wrappers_for_tests_test.go | 292 | 0 | 0 | 0 | 0 |
| post_tool_use_failure_test.go | 290 | 2 | 0 | 0 | 0 |
| profile_testhelpers_test.go | 281 | 0 | 0 | 0 | 0 |
| provider_instance_integration_test.go | 268 | 3 | 0 | 3 | 0 |
| workspace_info_test.go | 256 | 6 | 0 | 8 | 0 |
| task_reminders_test.go | 247 | 11 | 0 | 11 | 0 |
| snapshot_golden_test.go | 240 | 6 | 0 | 6 | 0 |
| round_timings_test.go | 235 | 2 | 1 | 2 | 1 |
| sandbox_delegate_floor_test.go | 233 | 7 | 0 | 7 | 0 |
| salvage_test.go | 212 | 13 | 0 | 13 | 0 |
| upgrade_runbook_test.go | 210 | 1 | 0 | 1 | 0 |
| sandbox_delegate_live_test.go | 203 | 1 | 0 | 0 | 0 |
| workspace_info_meta_test.go | 203 | 4 | 0 | 4 | 0 |
| result_tool_schema_test.go | 201 | 2 | 0 | 4 | 0 |
| plugin_selection_snapshot_test.go | 200 | 3 | 0 | 2 | 0 |
| stop_failure_hook_test.go | 190 | 2 | 0 | 1 | 0 |
| sandbox_worktree_test.go | 188 | 3 | 0 | 3 | 0 |
| turn_ends_process_test.go | 181 | 6 | 0 | 6 | 0 |
| resource_caps_boundary_test.go | 180 | 3 | 0 | 4 | 0 |
| steering_kind_coverage_test.go | 162 | 3 | 0 | 3 | 0 |
| result_tool_placeholder_test.go | 152 | 2 | 0 | 3 | 0 |
| workspace_info_include_test.go | 149 | 3 | 0 | 4 | 0 |
| prompt_instruction_docs_test.go | 147 | 2 | 0 | 4 | 0 |
| system_prompt_prefix_test.go | 145 | 3 | 0 | 3 | 0 |
| runtime_dir_test.go | 133 | 8 | 0 | 1 | 0 |
| warning_body_canary_test.go | 132 | 1 | 0 | 6 | 0 |
| summary_failure_wire_test.go | 124 | 1 | 0 | 0 | 0 |
| sdk_alignment_test.go | 123 | 3 | 0 | 3 | 0 |
| provider_idle_config_test.go | 120 | 4 | 0 | 4 | 0 |
| status_tools_test.go | 118 | 3 | 0 | 0 | 0 |
| sandbox_net_test.go | 117 | 4 | 0 | 4 | 0 |
| sandbox_delegate_unconfirmed_test.go | 111 | 4 | 0 | 4 | 0 |
| system_notification_test.go | 110 | 8 | 0 | 8 | 0 |
| synthetic_call_id_test.go | 94 | 1 | 0 | 1 | 0 |
| sandbox_probe_shared_test.go | 93 | 1 | 0 | 0 | 0 |
| provider_idle_auxiliary_test.go | 91 | 2 | 0 | 1 | 0 |
| round_id_test.go | 86 | 4 | 0 | 0 | 0 |
| superseded_entries_test.go | 81 | 1 | 0 | 0 | 0 |
| resource_caps_sandbox_linux_test.go | 80 | 1 | 0 | 1 | 0 |
| sandbox_delegate_scratch_unix_test.go | 79 | 2 | 0 | 2 | 0 |
| responses_continuation_fingerprint_test.go | 72 | 2 | 0 | 0 | 0 |
| system_prompt_shell_guidance_test.go | 68 | 3 | 0 | 3 | 0 |
| state_dir_anchor_windows_test.go | 63 | 3 | 0 | 0 | 0 |
| sessioninit_bench_test.go | 56 | 0 | 3 | 0 | 0 |
| status_delegate_wire_test.go | 54 | 3 | 0 | 0 | 0 |
| read_transcript_description_test.go | 44 | 2 | 0 | 2 | 0 |
| wire_fixture_test.go | 43 | 0 | 0 | 0 | 0 |
| prompt_data_role_test.go | 40 | 1 | 0 | 1 | 0 |
| status_commands_test.go | 37 | 1 | 0 | 0 | 0 |
| plugin_support_test.go | 34 | 0 | 0 | 0 | 0 |
| turns_test.go | 34 | 2 | 0 | 2 | 0 |
| strategy_test_helpers_test.go | 33 | 0 | 0 | 0 | 0 |
| project_identity_propagation_test.go | 26 | 1 | 0 | 1 | 0 |
| prompt_template_test.go | 23 | 1 | 0 | 1 | 0 |
| skill_fixture_root_test.go | 23 | 0 | 0 | 0 | 0 |
| race_disabled_test.go | 5 | 0 | 0 | 0 | 0 |
| race_enabled_test.go | 5 | 0 | 0 | 0 | 0 |

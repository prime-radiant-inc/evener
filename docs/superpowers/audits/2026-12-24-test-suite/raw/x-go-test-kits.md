# Go test kits, all modules

## What was covered

Read in full: `agent/internal/agenttest` (adapters, script, env, golden, counting reader, countdown context; heads of `clock.go` and `env_deny.go`), `agent/testkit_test.go`, `providertest`, `transporttest`, `testwait`, `testfs`, `hubtestenv`, non-test `hubtest`, `appwiretest`, `gittest`, `fuzz/fault`, and every `TestMain`. Read by type or function body: the hub adapters, most server and agent adapters, the llm adapters, git helpers, and the filesystem wrappers cited below. The rest of the 4,646 Go test files were covered by regex and normalized-clone scans only. No tests, builds or lints were run. Counts are regex counts; net line figures are estimates.

## Inventory

| Kit | Importing files | Hand-rolled equivalents | Why people hand-roll |
|---|---|---|---|
| `agent/internal/agenttest` | 398, none outside `agent` | about 147 provider fakes, 4,445 lines | `internal` hides it from root; steps get no context and return no error |
| `agent/testkit_test.go` | package `agent` only | 788 direct `NewSession(` calls | lives in a `_test` file; some callers need the git snapshot it turns off |
| `internal/testwait` | 160 | 982 `select` + `time.After` waits, 41 private helpers, 112 sleep loops | no channel receive |
| `gittest` | 70 | 56 direct git commands | adoption only |
| `internal/testfs` | 68 | 4,107 write blocks, 2,411 mkdir blocks | has one function, no writer |
| `cmd/evener-hub/internal/hubtestenv` | 5 | 2 full copies in `cmd/evener` | `internal` path hides it |
| `cmd/evener-hub/internal/testperm` | 25 | 2 probe pairs in `agent`, many root checks | `internal` path hides it |
| `appwire/appwiretest` | 46 | hub initialize blocks | adoption; its scripted transport has no users |
| `cmd/evener-hub/internal/hubtest` | 69 | 189 literal project ids | adoption |
| `fuzz/fault` | 21 | 132 afero wrapper types, 2,344 lines | schedules faults by byte, cannot target one operation |
| `llm` `providertest`, `transporttest`, `auth/openai/oaitest` | 5, 15, 31 | small | healthy |
| `sandboxtest`, `schematest` | 39, 12 | transcript writers | healthy; precedent for public kits in `agent` |

Module limits:

- `agent/internal/*` is visible only under `primeradiant.com/evener/agent/...`. Root commands and `server` cannot use it.
- Root `internal/*` is usable from `agent`, which requires root (`agent/go.mod:20`). `llm`, `auth` and leaf modules do not require root and cannot use `testwait`, `testfs` or `gittest`.
- `agenttest` imports `agent/execenv`, so in-package `execenv` tests cannot import it. It does not import `agent`, and must stay that way.
- In-package `llm` tests cannot import a kit that imports `llm`. They keep local fakes.
- `fuzz` may import no evener package. It can hold evener-agnostic filesystem and byte helpers.

## Smallest kit set

1. `agent/agenttest`, moved out of `internal`: one scripted adapter, tool-call builders, clocks, environments.
2. `internal/testwait` plus one receive function.
3. `internal/testfs` plus one file writer, and the permission probes from `testperm`.
4. `gittest`, unchanged.
5. `internal/testenv`, moved from `hubtestenv`.
6. `fuzz/fault` plus one hook filesystem.
7. A transcript seeder beside `agent/schema/schematest`.
8. `hubtest`, `appwiretest` typed calls, and the hub RPC helpers, adopted further.

The earlier ruling to adopt existing kits first and add an adapter kit only above ten copies is respected: item 1 is the existing kit, and the copies are far above ten.

## Findings

### 1. The scripted provider kit is invisible outside `agent`, so root writes its own (high, missing-kit)

`agent/internal/agenttest` has 398 importing files and none outside the agent module. Outside it there are 20 fakes in `cmd/evener-hub`, 12 in `server`, 10 in `cmd/evener`, 3 in launchcheck, 3 in tool-fluency, 2 in `cmdutil`. 35 of those have nothing beyond `Name`, `Complete`, `Stream` and request recording. `cmd/evener/scripted_provider_test.go:31-125` is a second full engine with the same recording, stamping and "done" fallback. Tool-call builders repeat too: `cmd/evener-hub/app_session_activity_relay_test.go:44` and `server/transcript_parity_test.go:135-160`.

Plan: move the package to `agent/agenttest`, as `sandboxtest` and `schematest` already are. That is one import line in each of 398 files, with no behavior change. Then convert plain root fakes to it. Update `scripts/fuzz/fuzz-targets.txt:159-163` and `testing-budget.json` paths. Keep fakes that implement a real protocol or inspect live session state (`activityRelayAdapter`). Net about -900 after conversion.

At risk: per-fake request assertions. Mutation proof per converted test: make the scripted reply carry the wrong tool name; the test must fail as before.

Decision for Jesse: this makes `agenttest` importable by anyone using the `agent` module. The alternative, `llm/llmtest`, puts it in the smaller public SDK.

### 2. Three copies of the scripted engine inside `agent`, because its steps cannot block or fail (high, duplicate-helpers)

Copies: `agent/internal/agenttest/agenttest.go:32`, `agent/session_test.go:37`, `agent/internal/contextmgr/testhelpers_test.go:134`. The kit's step is `func(llm.Request) llm.Response`, `Complete` discards the context, and it holds its mutex while the step runs. Tests that need an error or a block write a type:

- Errors only: `agent/session_dod_test.go:28,47`, `agent/session_goal_progress_classifier_test.go:2168`, `agent/session_vision_effort_test.go:580`, `agent/memory_eval_test.go:1445`, `agent/session_namer_program_fuzz_test.go:297`, `agent/cov_w2tail_namer_test.go:19`.
- Block until cancelled: `agent/session_shutdown_preserve_test.go:22`, `agent/session_vision_effort_test.go:574,582`, `agent/subagents_test.go:370`, `agent/session_stop_and_queued_work_test.go:145`.
- Function-backed: `agent/session_namer_temperature_test.go:20`, `agent/post_tool_batch_hook_test.go:40`, `agent/session_execution_test.go:23`.

Plan: one adapter whose step is `func(context.Context, llm.Request) (llm.Response, error)`, run without the lock held, keeping the existing `Script`, `LiveModels` and continuation hooks. Keep the old step shape through one small wrapper so the 1,215 `fakeAdapter` uses change mechanically. Delete both copies and the tests that only test the copy (`agent/session_test.go:147,171`), since `Script` has its own unit tests. Streaming fakes stay. Net about -700.

At risk: tests that rely on the lock serializing two sessions. Check callers sharing one adapter between sessions before unlocking; those keep an explicit serializing step. Mutation proof: return nil instead of `ctx.Err()` from a cancelled step; the shutdown and cancel tests must fail.

### 3. Tests recognize the session-namer request in at least four ways (medium, flaky-risk)

`cmd/evener/scripted_provider_test.go:96` checks the JSON schema shape. `agent/session_goal_progress_classifier_test.go:83` has its own recognizer. Others use `len(req.Tools) == 0`, an empty `req.SessionID`, a non-nil `ResponseFormat`, or the absence of `communicate` (`server/appwire_rejoin_test.go`, `server/pending_user_input_wake_test.go`, `server/transcript_authorship_test.go`). A side call added later matches some of these and silently consumes or skips scripted steps.

Plan: one recognizer in the kit, used by an optional namer answer on the adapter. Remove the local tests as each fake converts. Net about -80.

Mutation proof: add a tool to the namer request; only tests of the namer should fail.

### 4. No channel receive in `testwait`, so 982 waits carry private deadlines (high, flaky-risk)

`testwait` has `Until`, `UntilSeen` and `Budget`. Waiting on a channel is written as `select` with `time.After` 982 times: hub 271, agent 180, `cmd/evener` 66, appsource 63, appwire 58, sshconn 53, `internal/appserver` 50. 368 fail after two seconds or less (site list below). The repo has already hit this: `cmd/evener-hub/app_rpc_relay_recovery_test.go:2324-2331` says a request-sized bound "can expire while the resync is genuinely on its way" under race, and added a race-only floor for one helper.

41 private helpers wrap the same `select`. Generic ones: `agent/mcpauth/oauth_helpers_test.go:171`, `internal/appserver/websocket_dispatch_test.go:50` (5 seconds), `internal/acpclient/session_test.go:432`.

Plan: add `testwait.Receive[T](t, what, ch) T` on the shared budget. Convert the sites at two seconds or less first, then private helpers, then the rest as files are touched. `llm` and `auth` keep a local helper. Leave "nothing arrives" checks alone. Net about -2,500 if all convert, about -1,000 for the first pass.

At risk: tests where the short bound is itself the assertion, such as "returns promptly". Read each before converting. Mutation proof: drop the send on one converted path; the test must fail naming what it waited for.

### 5. 112 sleep loops remain despite the written rule (medium, flaky-risk)

`testing.md` says not to write a package-local poll loop. Hub has 49, `cmd/evener` 18, `agent` 15. Examples: `agent/acpdelegate/fence_test.go:282`, `agent/subagent_owned_job_drain_test.go:1611`, `cmd/evener-hub/app_host_deploy_test.go:316`, `app_host_manage_test.go:1690`, `app_relay_alias_test.go:543`, `app_threadread_cold_replacement_test.go:1018`, `cmd/evener/serve_ask_test.go:100,119`, `scripts_merge_enqueue_unix_test.go:392,406,444,465`.

Plan: convert to `testwait.Until`. Leave loops in helper child processes, which have no `testing.T`. Net about -350.

### 6. 132 single-purpose filesystem wrappers (high, duplicate-helpers)

2,344 lines: jobstore 45 types, `agent` 38, transcript 13, installid 10, hubcore 9. Each forwards `Create` or `OpenFile`, wraps the file and overrides one method. `agent/delegate_tree_steer_test.go:754` and `agent/session_tool_round_test.go:347` are the same sync barrier; the first also checks that a lock is free. `agent/transcript/deferred_door_test.go:20` counts syncs. `agent/session_deferred_door_test.go:21` records which turn each sync covered. `jcpHookFS` (`agent/internal/jobstore/jobstore_program_fuzz_test.go:1252-1375`) is nearly the general form. `fuzz/fault` injects by byte schedule and cannot say "fail the second sync".

Plan: add one `HookFS` to `fuzz/fault` with optional callbacks before open, write, sync, truncate, rename and close; an error return is injected, nil passes through. About 120 lines. Convert the sync, write and truncate types; keep wrappers that produce torn or short reads. Do this after the coverage-wave files are pruned. Net about -1,200.

At risk: the exact operation and count that fails. Mutation proof per converted test: remove the production error check after that operation; the test must fail.

### 7. `hubtestenv` is copied into `cmd/evener` and policed by source scanners (medium, duplicate-helpers)

`cmd/evener/testmain_test.go:24-131` and `cmd/evener/internal/launchcheck/testmain_test.go:13-58` repeat the scrub, with comments saying they mirror the hub. Two copies of `testmain_scrub_test.go` (35 lines each) read their sibling's source to catch drift. Launchcheck moves `XDG_CACHE_HOME` without pinning the Go build cache, which `cmd/evener` and the hub do pin.

Plan: move `hubtestenv` to root `internal/testenv`, use it in both packages, delete both scanners. Net about -150. The CLI slice reports the same copy; count it once.

Mutation proof: skip the scrub of one declared variable; `hubtestenv`'s own test must fail.

### 8. Direct `NewSession` calls bypass the agent test factory (medium, duplicate-helpers)

`newSession` has 1,741 calls and `newTestSession` 476, against 788 direct `NewSession(` calls. 283 are plain construct-and-check; 124 are the full client, register, construct, close block (978 lines), most often in `session_namer_hook_test.go` (9), `session_config_test.go` (8) and `session_model_availability_test.go` (8). Existing options already cover them.

Plan: convert the 124 full blocks first, then the plain ones. `newSession` skips the git snapshot and adds a namer reply, so check each test for reliance on either and use `withEnvironmentSnapshot` where needed. Leave tests of construction errors direct. Net about -1,000. Runtime: converted tests stop probing git at construction.

Mutation proof: break the setting under test in one converted file per batch; the test must fail.

### 9. No shared file writer (medium, missing-kit)

4,107 three-line `os.WriteFile` blocks and 2,411 `os.MkdirAll` blocks; 567 are adjacent pairs. The same create-parents-and-write helper exists 12 times: `agent/doctor/testhelpers_test.go:26`, `agent/session_client_mutation_doctor_drift_test.go:55`, `agent/session_tools_doctor_test.go:32`, `agent/use_skill_doc_test.go:52`, `cmd/evener-fuzz-harvest/harvest_test.go:78`, `internal/plugins/managed_publication_test.go:18`, `agent/execenv/file_op_arm_parity_test.go:92`, `agent/execenv/project_files_test.go:749`, `cmd/evener-hub/app_files_search_test.go:647`, `internal/devtool/repoaudit/scriptmktemp_test.go:11`, `loadawareworkers_test.go:153`, `repofixture_test.go:42`.

Plan: `testfs.WriteFile(t, path, content)` creating parents, mode 0644, about 12 lines. Replace the 12 clones and the 535 root and agent pairs. Sites that care about modes keep `os.WriteFile`. Do not sweep the single-write blocks; convert when touched. Net about -2,700.

At risk: tests that need a private directory mode. Check for 0700 or 0600 before converting.

### 10. Transcript seeding has no shared writer outside package `agent` (medium, missing-kit)

271 `transcript.NewWriter` blocks (1,502 lines): agent 156, hub 51, apptranscript 19, transcript 17, transcriptindex 10. `seedTestTranscript` (`agent/testkit_test.go:342`) does the job but sits in a test file.

Plan: move `seedTestTranscript` and its turn recorder to a public test package beside `agent/schema/schematest`, and convert callers that write a header and turns, then close. Tests of the writer itself stay in `agent/transcript`. Net about -600.

Mutation proof: have the seeder drop the last turn; converted readers must fail.

### 11. `appwiretest.ScriptedTransport` has no users (medium, dead-code)

No Go file outside its package refers to it. 87 lines of code, 122 of tests, 120 of fuzz. The Swift type of the same name is unrelated.

Plan: delete `scripted_transport.go`, its test and its fuzz file, and rows 450-451 of `scripts/fuzz/fuzz-targets.txt`. Move the package comment to `client_calls.go`. No production behavior is covered. Net -331.

### 12. Hub tests hand-write the dial and initialize steps (medium, duplicate-helpers)

132 `dialHubRPC`, close, `Initialize` blocks (510 lines) where `dialHubRPCInitialized` exists with 336 uses. 24 hand-built unstarted servers (148 lines), about 14 of them in `app_rpc_relay_recovery_test.go:342-1173`, where `startHubRPCTestServer` exists. The 1,643 web config literals average 1.7 lines and need no builder.

Plan: convert to the existing helpers. Keep sites that set initialize parameters or test the handshake. Also merge four identical "no notification" checks: `app_launch_commit_test.go:64`, `app_rpc_agents_doc_test.go:180`, `app_rpc_keybindings_test.go:364`, `app_rpc_transcript_display_test.go:426`. Net about -480.

### 13. Git fixtures bypass `gittest` (low, duplicate-helpers)

`gittest.Run` has 327 calls. Private runners remain at `agent/project_docs_test.go:80`, `agent/plugin_revision_preservation_test.go:26`, `agent/sandbox_delegate_test.go:27`, `agent/sandbox_infra_test.go:330`, `agent/execenv/gitpath_test.go:10`, `agent/execenv/sandbox_escape_test.go:329`, `agent/internal/tool/apply_patch_sandbox_test.go:250`, `cmd/evener-hub/app_plugin_autoupgrade_test.go:23,50`, `cmd/evener-hub/doc_worktree_integration_test.go:629`, `cmd/evener-hub/project_delete_test.go:696`, `cmd/evener-hub/internal/hubcore/tree_test.go:338`, `cmd/evener/resume_cross_bucket_test.go:797`, `cmd/evener/serve_clear_lane_test.go:185`, `tools/tool-fluency/cmd/evener-fluency/fixture_test.go:195`, `version_manifest_test.go:23` beside it. Several pass the developer's environment through unless their `TestMain` isolates git.

Plan: use `gittest`. Exceptions: `identifier/git_test.go` (module boundary), `agent/internal/worktree` (needs exit codes), `buildinfo/dirty_check_test.go` (already layers on `gittest.Env`), `tools/commit-provenance/main_test.go` (needs stdin). Net about -200.

### 14. Permission probes live under the hub and are copied in `agent` (low, organization)

`cmd/evener-hub/internal/testperm/testperm.go:29,50` probes whether the host enforces modes. `agent/mcpauth/store_unix_test.go:477-506` has its own pair, `agent/mcpauth/logout_test.go:709`, `agent/internal/mcp/oauth_recovery_test.go:51` and `agent/sandbox/mcp_oauth_mask_test.go:515` probe inline, and others only check for root (`agent/execenv/gitpath_cache_unix_test.go:18,62`, `agent/plugin/evenerwide_covtest_test.go:46,76`).

Plan: move `testperm` to root `internal/testperm`, update 25 imports, replace the copies. Net about -60.

### 15. Small helper clones (low, duplicate-helpers)

- Eight `manage_worktree` operation methods on `wtRepo` differ only by operation name and arguments, listed under site lists. One `op(t, name, args)` replaces all eight.
- One TLS client helper copied four times: `agent/internal/mcp/manager_test.go:784`, `agent/internal/mcphttp/mcphttp_test.go:504`, `agent/mcpprobe/mcpprobe_test.go:81`, `agent/session_mcp_auth_test.go:162`.
- Nine string-slice comparisons that are `slices.Equal`, three map comparisons that are `maps.Equal`, and 18 sorted-key helpers that are `slices.Sorted(maps.Keys(m))`.

Plan: one operation method, one TLS helper in `agent/internal/agenttest`'s successor, standard library for the rest. Net about -330.

### 16. Environment fakes write out all 13 methods (low, duplicate-helpers)

About nine of 23 `ExecutionEnvironment` fakes implement everything to override one method: `agent/session_tools_worktree_test.go:182`, `agent/session_tooldeps_test.go:18`, `agent/cov_w3sub_session_tools_file_test.go:18`, `agent/session_dod_test.go:69,141`, `agent/git_snapshot_test.go:40`.

Plan: embed `agenttest.FakeEnv` and override the one method. Check that the test does not depend on "not implemented" errors, since `FakeEnv` returns empty successes. The two in `agent/execenv` stay, because of the import cycle. Net about -120.

### 17. Fuzz byte readers are redefined about 40 times (low, duplicate-helpers)

23 are in package `agent`. Twenty share one `next()` body that returns zero at the end; others wrap around (`agent/internal/hooks/runner_program_fuzz_test.go:136`, `agent/internal/jobstore/jobstore_program_fuzz_test.go:72`). Many hosts are coverage-wave files due for pruning.

Plan: prune first, then recount. If at least ten zero-at-end readers survive, add one to the `fuzz` module and convert only those. Never merge the wrap-around readers, or saved corpus entries change meaning. Net about -200.

### 18. Hub tests hand-write ids that `hubtest` mints (low, organization)

189 literal `-0000000000` project ids in hub tests against 33 uses of `hubtest.ProjectDir`. `testing.md` tells authors to mint ids.

Plan: use `hubtest.ProjectDir` and `hubtest.SessionID` when a file is next touched. Tests of id parsing keep literals. No separate PR. Net 0.

## Looks fine

- `llm` provider kits, `oaitest`, `schematest` and `sandboxtest` have clear owners and good adoption.
- Hub source stubs embed shared bases (64 of 105 embed `scriptedAppSource`, `relayLifecycleSource` or `relayBroadcastSource`).
- Fake AppWire transports (15 types, 376 lines) mostly pin different failures. Leave them.
- `agenttest` self-tests exceed the kit in size. The agent-internal slice covers that.

## Sequence

1. Delete the unused scripted transport. Move `testperm` and `hubtestenv`.
2. Add `testwait.Receive` and convert waits of two seconds or less.
3. Widen the scripted adapter inside `agent` and delete the two copies.
4. Move `agenttest` to a public path in a PR containing only the move, then convert `server`, `cmd/evener` and hub fakes in separate PRs with the namer recognizer.
5. Add `testfs.WriteFile` and the transcript seeder; convert per package.
6. After coverage-wave pruning, add the hook filesystem and recount the byte readers.
7. Session factory, hub dial, git and small-clone conversions per file group.

Each conversion PR names its mutation proof and touches one package group.

## Site lists

Generated by regex scan; review each entry before changing it.

### Types with a provider `Complete` method (line of the method) (160)

- `agent/apilog_session_attribution_test.go`: 33 sessionAttributionAdapter
- `agent/cov_w2tail_namer_test.go`: 22 erroringAdapter
- `agent/delegate_attention_seen_test.go`: 488 failingRequestAdapter
- `agent/delegate_close_drain_asynchook_test.go`: 181 gatedNotificationHookClient
- `agent/delegate_inline_test.go`: 1202 inlineBlockingAdapter
- `agent/delegate_messaging_test_helpers_test.go`: 109 messagingAdapter
- `agent/delegate_resource_create_test.go`: 1874 task6TranscriptBarrierAdapter, 1907 task6FrozenDescriptorAdapter
- `agent/delegate_send_deferred_head_test.go`: 45 deferredHeadAdapter
- `agent/delegate_tree_retirement_test.go`: 226 retirementDelegateAdapter, 846 retirementModelBarrier
- `agent/internal/contextmgr/attempt_group_test.go`: 26 contextManagerAttemptAdapter
- `agent/internal/contextmgr/manager_lifecycle_program_fuzz_test.go`: 556 cmgpAdapter
- `agent/internal/contextmgr/summarize_fold_test.go`: 207 fallbackSummaryAdapter, 258 cancelingSummaryAdapter, 621 errorAdapter
- `agent/internal/contextmgr/task8_strategy_fuzz_test.go`: 283 t8StrategyAdapter
- `agent/internal/contextmgr/testhelpers_test.go`: 112 stubSummarizeAdapter, 152 fakeAdapter
- `agent/internal/hooks/clientadapter_test.go`: 76 fakeProviderAdapter
- `agent/internal/hooks/runner_program_fuzz_test.go`: 211 hookRunnerProgramProviderAdapter
- `agent/internal/singlecall/caller_test.go`: 39 recordingAdapter, 78 chatBodyAdapter, 128 responsesBodyAdapter
- `agent/internal/singlecall/complete_test.go`: 423 contextTrackingAdapter, 735 completeAttemptAdapter
- `agent/memory_eval_support_test.go`: 534 memoryEvalAdapter
- `agent/memory_eval_test.go`: 1451 memoryEvalFailureAdapter
- `agent/notification_test.go`: 948 sustainedNotificationAdapter
- `agent/post_tool_batch_hook_test.go`: 53 choiceAdapter
- `agent/provider_idle_config_test.go`: 94 visionIdleCaptureAdapter
- `agent/round_timings_test.go`: 26 benchAdapter
- `agent/session_activity_delegate_wait_test.go`: 94 subagentDrainAdapter
- `agent/session_attention_test.go`: 5175 delegateAttentionPanicProvider
- `agent/session_communicate_test.go`: 309 communicateSessionRoutedAdapter
- `agent/session_conversation_provenance_test.go`: 162 conversationRetryAdapter
- `agent/session_dod_test.go`: 35 errAdapter, 54 flaky429Adapter
- `agent/session_drain_as_steer_turn_boundary_test.go`: 48 heldLegAdapter
- `agent/session_execution_test.go`: 33 executionAdapter
- `agent/session_go_tail_coverage_fuzz_test.go`: 61 tailCoverageAdapter
- `agent/session_goal_progress_classifier_test.go`: 50 goalEvalDispatchAdapter, 2154 blockingEvalAdapter, 2174 failingAdapter
- `agent/session_listing_budget_test.go`: 25 listingBudgetAdapter
- `agent/session_model_call_unhealthy_test.go`: 31 scriptedStreamAdapter
- `agent/session_model_round_config_test.go`: 34 barrierFallbackAdapter
- `agent/session_model_stream_fuzz_test.go`: 384 msfzStreamAdapter
- `agent/session_model_switch_queue_test.go`: 101 pickFailingStreamAdapter
- `agent/session_namer_program_fuzz_test.go`: 301 namerFuzzErrorAdapter
- `agent/session_namer_temperature_test.go`: 27 temperatureSpyAdapter
- `agent/session_openai_continuation_phase9_test.go`: 417 phase9RetryAdapter, 470 phase9PlanningOpenAIAdapter
- `agent/session_quota_wait_test.go`: 1697 quotaFallbackAdapter
- `agent/session_retirement_evidence_test.go`: 210 retirementAttentionAdapter, 3137 retirementHeldAttentionAdapter
- `agent/session_retirement_preservation_test.go`: 516 nestedDelegateAdapter, 791 nestedSendAdapter
- `agent/session_script_adapter_test.go`: 57 sessionScriptAdapter
- `agent/session_shutdown_preserve_test.go`: 33 signalBlockingAdapter
- `agent/session_skill_delivery_test.go`: 1369 skillContinuationAdapter
- `agent/session_stop_and_queued_work_test.go`: 167 stopHoldAdapter
- `agent/session_test.go`: 70 fakeAdapter, 260 streamingAdapter, 325 fakeErrAdapter, 362 blockingAdapter, 378 closeRaceAdapter
- `agent/session_tools_codemode_test.go`: 2112 codeModeCallbackAdapter
- `agent/session_turn_completion_program_fuzz_test.go`: 128 tfpAdapter
- `agent/session_vision_effort_test.go`: 590 firstFailureThenBlockAdapter, 606 immediateVisionFailureAdapter, 616 contextBlockingAdapter
- `agent/snapshot_test.go`: 39 snapshotFakeAdapter
- `agent/subagents_test.go`: 381 cancelBlockAdapter, 589 resumeBlockAdapter
- `agent/tree_counter_test.go`: 417 firstCompleteThenBlockAdapter
- `cmd/evener-doctor/reconstruct_test.go`: 899 reconstructionRequestCapture
- `cmd/evener-hub/app_models_test.go`: 38 modelMetadataAdapter, 60 modelListAuthRecorder
- `cmd/evener-hub/app_retirement_resume_test.go`: 479 retirementAdapter, 534 retirementNamerAdapter
- `cmd/evener-hub/app_rpc_descendant_discovery_test.go`: 70 childDiscoveryProvider
- `cmd/evener-hub/app_session_activity_relay_test.go`: 49 activityRelayAdapter
- `cmd/evener-hub/app_threadread_tasks_test.go`: 25 taskAggregateScriptedAdapter
- `cmd/evener-hub/app_threadstart_idempotency_test.go`: 46 idempotencyTurnAdapter
- `cmd/evener-hub/attention_roster_reconnect_test.go`: 29 rosterReconnectAdapter
- `cmd/evener-hub/doc_child_worktree_integration_test.go`: 36 childDocumentAdapter
- `cmd/evener-hub/doc_worktree_integration_test.go`: 88 worktreeDocumentAdapter
- `cmd/evener-hub/e2e_manager_descendant_watch_test.go`: 54 descendantWatchProvider
- `cmd/evener-hub/manager_await_answer_watch_test.go`: 43 awaitAnswerPagingProvider
- `cmd/evener-hub/manager_readiness_interruption_test.go`: 222 readinessWorkerProvider, 247 readinessManagerProvider
- `cmd/evener-hub/memory_preservation_test.go`: 35 memoryPreservationAdapter
- `cmd/evener-hub/schedule_adapter_test.go`: 54 scheduleScriptedProvider
- `cmd/evener-hub/session_observation_test.go`: 633 bareReplyObservationAdapter
- `cmd/evener-hub/session_tools_test.go`: 44 managerReadAdapter
- `cmd/evener-hub/summary_failure_daemonlog_test.go`: 135 summaryFailureAdapter
- `cmd/evener/codemode_flags_test.go`: 401 codeModeEndToEndProvider
- `cmd/evener/internal/launchcheck/coverage_test.go`: 304 launchCheckFakeAdapter
- `cmd/evener/internal/launchcheck/launchcheck_budget_test.go`: 30 listingBudgetAdapter
- `cmd/evener/internal/launchcheck/launchcheck_test.go`: 38 listingOnlyAdapter
- `cmd/evener/memharness_test.go`: 273 memHarnessAdapter
- `cmd/evener/scripted_provider_test.go`: 50 scriptedProvider
- `cmd/evener/serve_delegate_send_interrupt_test.go`: 57 waiterInterruptAdapter
- `cmd/evener/serve_fast_cheap_model_test.go`: 18 stubFastCheapAdapter
- `cmd/evener/serve_listing_budget_test.go`: 25 listingBudgetAdapter
- `cmd/evener/serve_retirement_process_test.go`: 520 daemonRetirementProcessAdapter
- `cmd/evener/serve_state_test.go`: 39 closedStreamAdapter
- `cmd/evener/serve_stop_parks_queued_message_test.go`: 40 stopParkAdapter
- `cmd/evener/serve_test.go`: 991 serveLoggingAdapter, 1034 shutdownBlockingAdapter
- `cmd/llmcall/main_test.go`: 27 fakeAdapter
- `cmdutil/api_logging_test.go`: 22 loggingTestAdapter
- `cmdutil/cov_rp_listmodels_test.go`: 21 listerAdapter
- `llm/apilog_ownership_test.go`: 128 ownershipBindingTestAdapter
- `llm/client_capabilities_fuzz_test.go`: 27 fuzzCapAdapter
- `llm/client_config_edges_fuzz_test.go`: 99 clientEdgeAdapter
- `llm/client_dispatch_fuzz_test.go`: 18 fuzzDispatchAdapter
- `llm/client_prepared_token_budget_test.go`: 550 recordingPriceAdapter
- `llm/client_registry_test.go`: 91 recordingAdapter
- `llm/client_test.go`: 34 fakeAdapter, 51 recordReqAdapter, 83 planReqAdapter, 116 stepAdapter, 386 streamAdapter, 522 nilStreamAdapter, 859 instanceAdapter
- `llm/client_token_budget_test.go`: 20 tokenBudgetRecordingAdapter
- `llm/closed_schema_test.go`: 285 stubAdapter
- `llm/errors_provider_copy_test.go`: 28 sharedErrAdapter
- `llm/example_test.go`: 18 exampleAdapter, 96 jsonAdapter
- `llm/generate_apilog_group_test.go`: 26 logicalGroupScriptedAdapter
- `llm/generate_core_fuzz_test.go`: 98 scriptedFuzzAdapter
- `llm/generate_google_preflight_test.go`: 26 preflightSpyAdapter
- `llm/generate_object_residual_fuzz_test.go`: 105 residualObjectAdapter
- `llm/generate_test.go`: 22 scriptedAdapter, 49 blockingAdapter
- `llm/provider_operations_apilog_test.go`: 532 localOnlyAdapter
- `llm/stream_generate_coverage_fuzz_test.go`: 30 streamGenerateCoverageAdapter
- `llm/stream_generate_test.go`: 23 scriptedStreamAdapter
- `llm/token_count_dispatch_fuzz_test.go`: 21 fuzzCountAdapter
- `llm/token_count_test.go`: 262 countAdapter
- `server/appwire_environment_replay_test.go`: 68 environmentReplayAdapter
- `server/appwire_rejoin_test.go`: 219 mutationProjectionAdapter
- `server/appwire_retirement_admission_test.go`: 255 retirementGoalSettlementAdapter
- `server/appwire_session_tools_test.go`: 180 bindingProbeAdapter
- `server/appwire_steering_owner_replay_test.go`: 150 steeringOwnerReplayAdapter
- `server/askpending_live_notification_test.go`: 44 oneShotAskUserAdapter
- `server/context_facet_test.go`: 79 contextFacetScriptedAdapter
- `server/image_attachments_test.go`: 185 blockingServerAdapter
- `server/pending_user_input_wake_test.go`: 197 queuedInputRecordingAdapter
- `server/quota_wait_projection_test.go`: 144 quotaWaitProvider
- `server/thread_envelope_test.go`: 1465 gatedTurnServerAdapter
- `server/thread_read_provenance_test.go`: 117 readFrontierProvider
- `server/transcript_authorship_test.go`: 265 namedParentAuthorshipProvider
- `server/transcript_parity_test.go`: 71 parityProvider
- `tools/tool-fluency/cmd/evener-fluency/coverage_program_fuzz_test.go`: 32 coverageAdapter
- `tools/tool-fluency/cmd/evener-fluency/respond_test.go`: 63 respondFakeAdapter
- `tools/tool-fluency/cmd/evener-fluency/sandbox_live_test.go`: 459 failingLiveAdapter

### Channel waits that fail after 2 seconds or less {'time.Second': 259, '2*time.Second': 99, '500*time.Millisecond': 9, '100*time.Millisecond': 1} (368)

- `agent/acpdelegate/controller_test.go`: 492, 505
- `agent/acpdelegate/fence_test.go`: 937
- `agent/execenv/codemode_fs_admission_unix_test.go`: 196, 379
- `agent/execenv/detach_test.go`: 154
- `agent/execenv/grep_cancel_unix_test.go`: 118
- `agent/execenv/read_capped_stall_test.go`: 110
- `agent/execenv/securepath_grant_target_test.go`: 341
- `agent/execenv/streaming_test.go`: 340
- `agent/internal/agenttest/clock_test.go`: 54, 115
- `agent/internal/clock/clock_test.go`: 21, 31, 49, 61, 73
- `agent/internal/codemode/bridge_test.go`: 2089, 2568
- `agent/internal/linecap/linecap_test.go`: 236
- `agent/internal/mcp/oauth_recovery_test.go`: 211, 2062
- `agent/internal/mcp/oauth_session_test.go`: 801, 1751
- `agent/jobs_panel_unix_test.go`: 59
- `agent/session_codemode_nested_test.go`: 1391
- `agent/session_tools_shell_test.go`: 196, 206
- `agent/session_vision_effort_test.go`: 392, 399, 406, 438, 448, 478
- `appwire/appwiretest/scripted_transport_test.go`: 113
- `appwire/client_keepalive_log_test.go`: 49
- `appwire/client_keepalive_test.go`: 66, 102
- `appwire/client_presend_test.go`: 246
- `appwire/client_session_tools_test.go`: 557, 575
- `appwire/client_test.go`: 65, 80, 90, 131, 153, 330, 356, 401, 415, 422, 520, 954
- `appwire/client_wire_result_test.go`: 66, 80
- `appwire/cov_rhub_appwire_test.go`: 37, 54, 331, 373, 398, 428
- `appwire/daemon_test.go`: 312, 325
- `appwire/search_test.go`: 32, 71, 122, 150
- `appwire/ws_transport_test.go`: 141
- `auth/openai/device_test.go`: 291, 303
- `cmd/evener-hub/app_file_input_test.go`: 560
- `cmd/evener-hub/app_files_search_test.go`: 490, 597
- `cmd/evener-hub/app_force_stop_exit_faults_test.go`: 254
- `cmd/evener-hub/app_launch_commit_test.go`: 58
- `cmd/evener-hub/app_notices_test.go`: 315, 320
- `cmd/evener-hub/app_relay_alias_test.go`: 521, 526
- `cmd/evener-hub/app_relay_identity_test.go`: 61
- `cmd/evener-hub/app_relay_navigation_test.go`: 283
- `cmd/evener-hub/app_relay_read_progress_test.go`: 590
- `cmd/evener-hub/app_relay_test.go`: 87, 128, 222, 294, 338, 343, 2404, 2618, 3007, 3115, 3267, 3372, 3437, 3660, 3668
- `cmd/evener-hub/app_relay_view_switch_test.go`: 80
- `cmd/evener-hub/app_restart_fifo_unix_test.go`: 48, 77
- `cmd/evener-hub/app_restart_test.go`: 855
- `cmd/evener-hub/app_restart_unix_test.go`: 43, 75
- `cmd/evener-hub/app_retained_subscription_test.go`: 100, 123, 133, 138, 243, 255
- `cmd/evener-hub/app_rpc_agents_doc_test.go`: 637
- `cmd/evener-hub/app_rpc_helpers_test.go`: 258
- `cmd/evener-hub/app_rpc_image_test.go`: 68
- `cmd/evener-hub/app_rpc_instance_broadcast_test.go`: 119, 389, 529, 607, 642
- `cmd/evener-hub/app_rpc_keybindings_test.go`: 358
- `cmd/evener-hub/app_rpc_relay_helpers_test.go`: 48
- `cmd/evener-hub/app_rpc_relay_recovery_test.go`: 51, 264, 288, 324, 434, 484, 545, 736, 824, 897, 928, 1003, 1027, 1061, 1121, 1133, 1152, 1196, 1251, 1327, 1343, 1348, 1353, 1378, 1426, 1434, 1439, 1444, 1449, 1463, 1473, 1511, 1604, 1618, 1623, 1628, 1709, 1714, 1785, 1823, 1869, 1897, 1953, 1961, 1970, 2025, 2039, 2091, 2101, 2112, 2156, 2174, 2289, 2320, 2426
- `cmd/evener-hub/app_rpc_relay_stop_test.go`: 67, 78, 101, 123, 250, 355, 498, 519, 524, 545, 757, 898, 1001, 1222, 1234, 1241, 1267, 1272, 1277, 1285, 1292, 1301, 1390, 1396, 1406, 1411, 1419, 1424, 1431, 1439, 1493, 1528, 1577, 1594, 1599, 1609, 1645
- `cmd/evener-hub/app_rpc_resume_test.go`: 815, 1126
- `cmd/evener-hub/app_rpc_thread_read_test.go`: 3764
- `cmd/evener-hub/app_rpc_thread_start_test.go`: 722, 757
- `cmd/evener-hub/app_rpc_transcript_display_test.go`: 420
- `cmd/evener-hub/app_write_applied_test.go`: 146
- `cmd/evener-hub/attention_subscriptions_test.go`: 89
- `cmd/evener-hub/internal/appsource/local_daemon_test.go`: 1026
- `cmd/evener-hub/internal/appsource/relay_session_outline_test.go`: 226
- `cmd/evener-hub/internal/appsource/remote_hub_subscription_aliased_relay_test.go`: 245, 267
- `cmd/evener-hub/internal/appsource/remote_hub_subscription_aliased_retire_test.go`: 198, 321
- `cmd/evener-hub/internal/appsource/remote_hub_subscription_effective_identity_test.go`: 145, 167
- `cmd/evener-hub/internal/appsource/remote_hub_subscription_test.go`: 136, 393, 651, 683, 962, 971, 981, 1140, 1925, 1934, 1953, 2377, 2432, 2523, 2592, 2780, 2806
- `cmd/evener-hub/internal/hostlock/hostlock_test.go`: 55
- `cmd/evener-hub/internal/hostlock/wait_unix_test.go`: 140, 161
- `cmd/evener-hub/internal/hubcore/prober_pool_test.go`: 230, 371, 384
- `cmd/evener-hub/internal/hubcore/roster_test.go`: 1148
- `cmd/evener-hub/internal/sshconn/manager_test.go`: 1011, 1023
- `cmd/evener-hub/navigation_publisher_test.go`: 25
- `cmd/evener-hub/navigation_service_test.go`: 1688, 1735, 1864, 1872, 2601, 2638, 2672, 2683, 2808
- `cmd/evener-hub/resume_lifetime_test.go`: 872
- `cmd/evener-hub/voice_realtime_test.go`: 292, 455, 549, 604
- `cmd/evener/run_test.go`: 968
- `cmd/evener/serve_clear_lane_test.go`: 158
- `cmd/evener/serve_retirement_process_test.go`: 267
- `internal/appserver/admission_uniform_test.go`: 410
- `internal/appserver/after_write_test.go`: 62
- `internal/appserver/appstack_seqfuzz_test.go`: 273
- `internal/appserver/hydration_commit_race_test.go`: 53, 72, 88, 98, 105
- `internal/appserver/request_admission_test.go`: 54
- `internal/appserver/server_test.go`: 390, 475, 485, 1752, 1762, 1773, 1781
- `internal/appserver/session_tools_bind_lock_test.go`: 57
- `internal/appserver/subscriptions_departure_test.go`: 26, 70, 89, 103
- `internal/appserver/websocket_dispatch_test.go`: 117, 158, 304
- `internal/appserver/websocket_keepalive_test.go`: 83, 118, 185, 206, 209, 215
- `internal/appserver/websocket_send_test.go`: 54, 62, 67, 90, 97
- `internal/appserver/websocket_test.go`: 176, 219, 245, 295
- `internal/appserver/websocket_worker_cap_test.go`: 1049
- `internal/appserver/websocket_worker_test.go`: 74
- `internal/codeworker/worker_test.go`: 2379, 2422
- `internal/hubendpoint/verify_test.go`: 107, 167, 221, 231, 240, 246
- `internal/reviewmcp/relay_progress_test.go`: 217
- `internal/schedule/cron_test.go`: 582
- `internal/schedule/loop_test.go`: 1539
- `internal/transcriptindex/cache_test.go`: 255
- `llm/adapter_timeout_test.go`: 611, 624
- `llm/chan_stream_test.go`: 42, 47
- `llm/client_test.go`: 477, 489
- `llm/generate_test.go`: 461, 494, 510, 539, 555, 581, 598
- `llm/provider_wall_timeout_test.go`: 86, 131, 206
- `llm/providers/google/interactions_settlement_test.go`: 733, 794
- `llm/providers/google/protocol_transport_test.go`: 971, 984
- `llm/providers/internal/transport/api_attempt_test.go`: 840, 848, 856, 867, 895
- `llm/stream_generate_test.go`: 988, 1023, 1048
- `server/appwire_cancel_test.go`: 193, 263
- `server/appwire_clear_test.go`: 330, 390
- `server/appwire_notes_gate_test.go`: 129
- `server/appwire_promote_test.go`: 169, 280
- `server/appwire_server_test.go`: 1787, 1885
- `server/bridge_test.go`: 374
- `server/image_attachments_test.go`: 101, 173
- `server/server_test.go`: 26, 44, 63, 81

### Direct git commands (56)

- `agent/execenv/gitpath_test.go`: 15
- `agent/execenv/sandbox_escape_test.go`: 331
- `agent/git_fastpath_selftest_test.go`: 16, 27
- `agent/git_fastpath_test.go`: 83
- `agent/internal/tool/apply_patch_sandbox_test.go`: 255
- `agent/internal/worktree/porcelain_test.go`: 27
- `agent/internal/worktree/predicates_test.go`: 23, 780
- `agent/plugin_revision_preservation_test.go`: 28
- `agent/project_docs_test.go`: 84
- `agent/sandbox_delegate_test.go`: 32
- `agent/sandbox_infra_test.go`: 332
- `agent/session_memory_test.go`: 1383, 1390
- `agent/session_tools_worktree_create_test.go`: 188, 1239
- `agent/session_worktree_lane_lock_test.go`: 66
- `buildinfo/dirty_check_test.go`: 72
- `cmd/evener-cilanes/plan_test.go`: 420, 436, 437, 464, 495, 525
- `cmd/evener-hub/app_git_head_test.go`: 252
- `cmd/evener-hub/app_host_deploy_e2e_test.go`: 536, 541
- `cmd/evener-hub/app_plugin_autoupgrade_test.go`: 29, 55
- `cmd/evener-hub/internal/hubcore/tree_test.go`: 340
- `cmd/evener-hub/project_delete_test.go`: 698
- `cmd/evener-hub/update_e2e_test.go`: 117
- `cmd/evener/codemode_flags_test.go`: 782
- `cmd/evener/memory_launch_test.go`: 36, 156
- `cmd/evener/resume_cross_bucket_test.go`: 801, 830
- `cmd/evener/serve_clear_lane_test.go`: 190
- `identifier/git_test.go`: 17
- `install_test.go`: 1415
- `internal/devtool/repoaudit/scenariocitations_test.go`: 99
- `internal/plugins/list_test.go`: 68
- `internal/plugins/upgrade_test.go`: 35, 120
- `scripts_fuzz_bisect_test.go`: 146
- `scripts_fuzz_shared_test.go`: 48
- `server/appwire_environment_replay_test.go`: 104
- `timingbudget_classes_test.go`: 67
- `tools/commit-provenance/main_test.go`: 16, 219
- `tools/tool-fluency/cmd/evener-fluency/fixture_test.go`: 105, 197
- `tools/tool-fluency/cmd/evener-fluency/version_manifest_test.go`: 27, 147, 223

### Test wrappers over afero.Fs or afero.File (132)

- `agent/cov_w3init_fork_test.go`: 95 w3init_childTranscriptCreateFailFS
- `agent/delegate_tree_steer_test.go`: 754 delegateSteerBarrierFS, 772 delegateSteerBarrierFile
- `agent/execenv/read_capped_stall_test.go`: 20 stalledAferoFile
- `agent/execenv/read_window_cost_test.go`: 19 bytesCountedFS, 35 bytesCountedFile
- `agent/internal/installid/installation_id_covtest_test.go`: 13 failingSyncFile, 22 failingSyncFs, 55 failingCloseFile, 70 failingCloseFs, 102 erroringStatFs
- `agent/internal/installid/installation_id_fuzz_test.go`: 100 installationIDWriteFailFS
- `agent/internal/installid/installation_id_test.go`: 282 installationIDOverlapFS, 374 installationIDContentionFS, 379 installationIDAlwaysContendedFS, 403 installationIDPhaseFailFS
- `agent/internal/jobstore/cov_s4_jobstore_test.go`: 460 rollbackFaultFS, 475 rollbackFaultFile
- `agent/internal/jobstore/cov_w3sub_output_test.go`: 186 badWriteFs, 200 badWriteFile
- `agent/internal/jobstore/jobstore_program_fuzz_test.go`: 1252 jcpHookFS, 1305 jcpHookFile
- `agent/internal/jobstore/output_compaction_test.go`: 18 tailRewriteCountingFS
- `agent/internal/jobstore/output_fsync_batch_test.go`: 15 outputSyncCensus, 40 outputSyncCensusFile
- `agent/internal/jobstore/output_handoff_test.go`: 18 compactionHandoffCensus, 52 compactionHandoffFile, 103 closeFlushFailFS, 125 closeFlushFailFile, 234 compactionJournalOrderCensus, 265 logSyncWatcher
- `agent/internal/jobstore/output_hash_test.go`: 103 shortWriteFile
- `agent/internal/jobstore/output_page_test.go`: 287 pageOutputGateFS, 305 pageMetadataGateFS
- `agent/internal/jobstore/output_snapshot_fd_test.go`: 404 fdPostReadObservationFaultFS, 471 metaOpenCountingFS
- `agent/internal/jobstore/output_syncdir_test.go`: 12 dirSyncFS, 25 dirSyncFile
- `agent/internal/jobstore/output_test.go`: 124 sameIDOutputCreateFS, 192 outputMetadataRenameErrorFS
- `agent/internal/jobstore/output_torn_suffix_test.go`: 223 countingOutputOpenFS
- `agent/internal/jobstore/output_window2_covtest_test.go`: 68 nonLstaterFs
- `agent/internal/jobstore/package_union_fuzz_test.go`: 233 jobstorePackageOpenFaultFS
- `agent/internal/jobstore/store_incremental_test.go`: 576 frozenTimeFs, 597 adjustableTimeFs, 623 adjustableTimeFile, 871 staleStatFs, 1000 countingFs, 1013 countingFile, 1885 handleCountingFs, 1898 handleCountingFile, 2067 recordingFs, 2099 recordingFile, 2288 frozenStatFs, 2317 frozenStatFile, 2634 unreachableHandleFs, 2652 unreachableHandleFile, 2738 preStatBlindFs, 2760 preStatBlindFile
- `agent/internal/jobstore/task8_output_recovery_fuzz_test.go`: 477 t8SyncFaultFS, 491 t8SyncFaultFile
- `agent/internal/sessionlog/fault_lifecycle_fuzz_test.go`: 204 sessionlogFaultFS, 251 sessionlogReadFaultFile, 265 sessionlogWriteFaultFile
- `agent/internal/sessionlog/sessionlog_test.go`: 594 partialWriteFS, 609 partialWriteFile
- `agent/schema/persistence_fault_program_fuzz_test.go`: 90 schemaFuzzFaultFS
- `agent/schema/snapshot_observed_by_test.go`: 105 blockingRenameFS
- `agent/session_assistant_persistence_test.go`: 139 transcriptWriteFailFS, 152 transcriptWriteFailFile
- `agent/session_attention_test.go`: 5149 attentionSyncBarrierFS, 5231 attentionSyncBarrierFile, 5254 attentionFailNextSyncFS, 5303 rootAttentionResolutionFailFS, 5332 rootAttentionResolutionFailFile, 5407 attentionFailNextSyncFile, 5412 attentionAmbiguousSyncFS, 5464 attentionAmbiguousSyncFile, 5788 attentionPathOrderFS, 5820 attentionPathOrderFile
- `agent/session_compaction_withheld_marker_test.go`: 32 foldTailFaultFS, 39 foldTailFaultFile
- `agent/session_deferred_door_test.go`: 21 syncCountingFS, 37 syncCountingFile
- `agent/session_envctx_compaction_write_error_test.go`: 15 failAfterCreateFile
- `agent/session_environment_rollback_regression_test.go`: 25 environmentSyncFailureFS, 39 environmentSyncFailureFile
- `agent/session_fail_closed_test.go`: 127 entryRefusingFs, 140 entryRefusingFile, 456 syncTrackingFs, 471 syncTrackingFile, 537 retainedBarrierFs, 557 retainedBarrierFile
- `agent/session_fold_publication_test.go`: 1893 syncSnapshotFS, 1923 syncSnapshotFile
- `agent/session_frontier_producers_test.go`: 43 frontierTestFS, 61 frontierTestFile
- `agent/session_namer_test.go`: 513 metaWriteCountingFS
- `agent/session_notes_adversarial_test.go`: 185 notesRenameFailureFS
- `agent/session_retirement_admission_test.go`: 260 retirementBarrierFS, 266 retirementBarrierFile
- `agent/session_tool_round_test.go`: 347 delegateToolResultBarrierFS, 371 delegateToolResultBarrierFile
- `agent/transcript/deferred_door_test.go`: 20 syncCountingFS, 34 syncCountingFile
- `agent/transcript/resume_decode_test.go`: 53 failingReadFS, 73 failingReadFile
- `agent/transcript/shared_create_rollback_test.go`: 18 afterFirstWriteFs, 31 afterFirstWriteFile, 143 afterOpenFs
- `agent/transcript/transcript_append_bench_test.go`: 21 discardFS, 33 discardFile
- `agent/transcript/writer_boundaries_test.go`: 21 zeroProgressFS, 35 zeroProgressFile, 133 partialWriteFS, 147 partialWriteFile
- `cmd/evener-hub/app_threadread_search_test.go`: 22 historySearchFS
- `cmd/evener-hub/internal/hubcore/deletion_store_write_test.go`: 12 faultFile, 41 faultCreateFs, 57 faultRenameFs
- `cmd/evener-hub/internal/hubcore/keybindings_store_write_test.go`: 15 keybindingsReadFaultFs
- `cmd/evener-hub/internal/hubcore/live_sessions_store_test.go`: 158 countCreateFs
- `cmd/evener-hub/internal/hubcore/recovery_store_test.go`: 204 recoverySyncFS, 208 recoverySyncFile
- `cmd/evener-hub/internal/hubcore/store_fault_helpers_test.go`: 27 failingFs
- `cmd/evener-hub/internal/hubcore/transcript_display_store_write_test.go`: 15 transcriptDisplayReadFaultFs
- `cmd/evener-hub/project_delete_test.go`: 246 failingMkdirAllFS
- `cmd/evener/serve_acp_mcp_tasks_test.go`: 621 failOnNthRenameFS
- `internal/launchconfig/coverage_test.go`: 86 statFailureFS
- `rendezvous/rendezvous_persistence_fuzz_test.go`: 133 rendezvousFaultFS
- `server/history_boundary_test.go`: 724 boundaryTearingFs, 737 boundaryTearingFile

### wtRepo operation methods (8)

- `agent/session_tools_worktree_adopt_test.go`: 22 adoptOp
- `agent/session_tools_worktree_create_test.go`: 470 create
- `agent/session_tools_worktree_prune_test.go`: 30 listOpArgs, 255 pruneOpArgs
- `agent/session_tools_worktree_remove_test.go`: 58 removeOp
- `agent/session_tools_worktree_switch_test.go`: 80 switchOp, 100 exitOp
- `agent/session_tools_worktree_unlock_test.go`: 16 unlockThroughTool

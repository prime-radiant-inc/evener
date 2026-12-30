# Test audit: agent-session-rest-2

Scope: 87 files, 28,241 lines, all `agent/session_*_test.go`; 500 `Test*` functions and 9 `Fuzz*` targets. Paths below are relative to `agent/` unless they start with another directory. Nothing was run: evidence is from reading, grep and wc. Line savings are estimates.

## Health

The behavior tests in this slice are mostly good: real sessions over scripted providers, real stores, strong state oracles. Three things drag it down.

1. A few tests pass without proving their claim (discarded `SetModel` errors, a "cross-provider" test that never crosses providers, comparisons of a value with itself).
2. Two registered fuzz targets ignore their input. One replays 93 ordinary tests by function value, which also pins the `cov_*` files DECISIONS.md says to prune.
3. Copy-paste: the same scenario re-asserted one property at a time, and the same 15 to 50 line fixture pasted 4 to 13 times when a kit already exists.

No product defect found.

### What was read

- Read in full or full function bodies: every file except those below.
- Partly read: `session_turn_completion_program_fuzz_test.go` (285-400 and 485-717 read; 1-285 and 400-485 only by function list), `session_voice_presentation_live_test.go` (first 80 of 369), the head of `session_voice_presentation_test.go` (1-50), `session_state_goal_exact_fuzz_test.go:68-80`.
- Outside the slice, only the survivors, kits and production lines cited below.

## Inventory

| Topic | Files (lines) | State |
|---|---|---|
| Bare-text fallback | root_bare_text_fallback 1426, subagent_bare_text_fallback 829 | good behavior, heavy fixture repetition |
| Model switching | set_model 956, resolve_profile 759, set_model_alternatives 273, live_model_metadata 228, set_model_live_roster 191, set_model_explicit_provider 153, set_model_covtest 90, listing_budget 82, set_model_namespace 76, strategy_degrade 75 | scattered, duplicated, weak spots |
| Replay | replay_provenance 1283, thinking_replay 439, orphaned_tool_repair 328 | table candidates, misplaced tests |
| Compaction | self_compact 1158, rollover_guard 289, task_effort 715 | fixture repetition |
| Durable turn and wake | poisoned_wake_gate 1142, turn_boundary 654, notification_standdown 427, steer_always_lands 413, pending_user_input 271, running_turn_release 213, input_actor 210, livelock_release 86, legacy_claimed_steer 65 | strong oracles, repeated seeding, some copy oracles |
| Event delivery | lossless_events 774, round_events 278, observation 75, publication 97, transcript_ready 165, transcript_warning_ordering 86 | good |
| Restore and state | workmillis 408, turn_failure_state 323, state 222, usage_attribution 201, last_message 114, resting_failure 94, turn_ended 90, origin 75, rest_equivalence 72 | overlapping restore-seed tests |
| Grab bags | perf 1189, parity 954, test 438 | split or slim |
| Streaming | stream_attempt 290, stream_communicate_preview 217, stream 173, stream_tool_cap 156 | sleeps, one tautology |
| Fuzz | turn_completion_program 717, persistence_init 519, misc 289, state_goal_exact 216, init_worktree_seed100 204 | first two healthy; last two ignore input |
| Voice | voice_presentation 588, voice_presentation_live 369, voice_pending_ask 362 | decoder repeated |
| Tools, prompts, hooks | read_repeat 582, instruction_truncation 254, prompt_warning_lock 297, tooldeps 223, surface_behavior 138, manager_guidance 105, recorded_hook 179, prompt_retention 56, links_prompt 38 | copy oracles; some misplaced |
| Lifecycle | scratch_end_unix 524, shutdown_preserve 256, installid_durability 93, sync_race 138, pair_log_retention 86, sandbox_gate 104 | good, serial scratch file |
| Loop control | loopdetect 114, loopdetect_failure 175, recursion 113, timer_fold 108 | copy oracles |
| Other | mcp_auth 422, request_measurement 403, provenance 366, inline_answer_link 179, subagent_livetree 165, invalid_image 158, pending_question 125, script_adapter_behavior 108, script_adapter 88, rename 34, manager_fixture 24 | fine unless cited |

## Findings

### 1. Two fuzz targets ignore their input; one replays 93 ordinary tests (high, over-testing, cross-cutting)

- `session_init_worktree_seed100_fuzz_test.go`: `FuzzInitWorktreeSeed100` (`scripts/fuzz/fuzz-targets.txt:560`) takes `_ byte` and calls `t.Run` on 93 `Test*` functions from 23 untagged files, plus `fuzzInitWorktreePureEdges`. About 22 come from `cov_s2_*`, `cov_s5_*`, `cov_w3init_*` and `subagents_covtest`, so deleting those files breaks the `evenerfuzz` build.
- `session_state_goal_exact_fuzz_test.go`: `FuzzSessionStateGoalExactCoverage` (`fuzz-targets.txt:304`) does `_ = seed`. Several steps assert nothing, including the two `terminateGoalOnError` calls at :60 and :64. Those branches are covered with real assertions in `session_goal_gate_test.go:235,295` and `session_goal_par_test.go:77,108,209`.
- The floor (`scripts/coverage/coverage-floor.sh`) unions the ordinary test profile with the fuzz profile, so replaying ordinary tests adds nothing to the union.
- Nine files outside the slice have ignored-input bodies too: job_shell_seed100, session_go_tail_coverage, session_init_seed100_exact, session_lifecycle_tail_coverage, session_queue_stream_tail, session_tool_round_tail_coverage, session_tools_aux_exact, session_tools_worktree_seed100_exact, transcript_read_tools_exact.

Plan: move the asserted edges that have no ordinary test (from `fuzzInitWorktreePureEdges` and the goal body) into the owning topic files, then delete both targets and their rows. Do this before the `cov_*` prune. Compare the agent union percentage in CI before and after. About -380.

### 2. SetModel errors are discarded, so a refused switch can pass (high, weak-oracle)

`session_resolve_profile_test.go:76,241,278,385,421,446,686,716,746` ignore the returned error. In the tests at 401 and 430 the only later assertion is that `web_search` is absent, which was already true before the switch. Same pattern outside the slice: `provider_instance_integration_test.go:179,247,260`, `session_config_test.go:78,110,1655,1718`.

Plan: check the error and assert the resulting profile ID and model at each site. The deliberate discard in `session_sync_race_test.go` stays. About +25.

### 3. The no-resolver cross-provider test never crosses providers (high, coverage-gap)

`session_resolve_profile_test.go:219-245` says it switches `anthropic/claude-opus-4-6` without a resolver. The body calls `sess.SetModel("", "openai/gpt-4.1-mini") // self-prefix strip — fine`. A grep found no other test of an unqualified cross-provider `SetModel` with a nil resolver. The production branch is `session.go:2374-2402`: `resolved` stays nil and it falls through to `base.WithModel`.

Plan: pass the anthropic ref and assert the outcome (error or not, profile, model). Mutation: treat a nil resolver as a successful cross-provider swap. Zero net lines.

### 4. Some oracles cannot fail (medium, weak-oracle)

- `session_stream_communicate_preview_test.go:101-110`: the final-message comparison feeds the whole args to both decoders, so it compares a value with itself. Line 127 skips the comparison for splits before the value.
- `session_scratch_end_unix_test.go:149-160`: asserts inside `if sess, err := ...; err == nil`, so a failed restore passes. The sibling at 167 asserts the parent's identity properly. Second restores at 451 and 469 swallow errors too.
- `session_shutdown_preserve_test.go` around 243: `_ = err` discards the process error.
- `session_pending_question_test.go:118-125`: reflects that deleted methods are absent.

Plan: feed the split decoder in two pieces and compare with the whole; require restore success; delete the scratch test at 149 (survivor 167) and the reflection test. About -20.

### 5. Assertions on production sentences (medium, weak-oracle, cross-cutting)

- `session_loopdetect_failure_test.go:136,139,157,160-164` asserts whole sentences from `session_loopdetect.go:26,55`.
- `session_running_turn_release_test.go:95-122,168,209` and `session_notification_standdown_test.go:246,286,326,364,379` find warnings by substring. Three of those checks expect zero matches (246, 326, release 114), so rewording the copy makes them pass forever.
- Also `session_orphaned_tool_repair_test.go:89`, `session_set_model_test.go:56,209,212,324,328,490,614,654,778`, `session_set_model_alternatives_test.go:42,97,172,229,267`, `session_instruction_truncation_test.go:54-176`, `session_read_repeat_test.go:402,405`, `session_poisoned_wake_gate_test.go:501`.

`events.WarningData` already has a `Code` field (`events/payloads.go:826`), and the rollover tests use it. `LoopDetectionData` (`events/payloads.go:708`) has only a message.

Plan: give the turn-release and held-name warnings a `Code` and match on it. For loop detection, assert which branch was chosen. Assert typed errors and offered model IDs in the SetModel tests. This is the existing error-text work (W1-50); do the zero-match cases first. About -30.

### 6. Fixed sleeps and long negative windows (medium, slow)

- `session_stream_attempt_test.go:261,264`: 200 ms and 40 ms sleeps in an in-process stream.
- `session_stream_test.go:166`: 5 ms sleep so `GroupElapsedMS` is non-zero. Production reads `time.Now`/`time.Since` directly at `session_stream.go:124,141`.
- `session_poisoned_wake_gate_test.go:106`: waits the full 500 ms on every pass.
- `session_lossless_events_test.go:514`: 1 ms x 32.

Plan: run the two stream tests under `testing/synctest`. Keep the `contentWindowClock` seam while `settlement_salvage_test.go:47` uses it. The poisoned-gate check waits on a mutex, which synctest does not treat as durably blocked, so it needs a signal seam or a shorter window. About -10.

### 7. About 48 tests are serial with no visible reason (medium, slow)

No `t.Parallel()` and no visible process-wide state: scratch_end_unix 13 of 16 (307, 318, 336 need Setenv or Chdir), request_measurement 9, round_events 8, voice_presentation 6, input_actor 4, recorded_hook 3, rollover_guard 2, stream_communicate_preview 2, prompt_retention 1. testing.md makes parallel the default and asks for a comment when the reason is not visible. Most of the same fixtures already run in parallel tests elsewhere.

Plan: add `t.Parallel()`, and a one-line reason where a test stays serial. Validate with the race lane in CI. `recordingEscalationSession` and the scratch helpers have no parallel user yet, so check those first. Leave prompt_warning_lock, pair_log_retention, the heap-stat tests and the Setenv tests serial. About +48.

### 8. ExpandHistory replay tests are one table written 17 times (medium, duplicate-tests)

`session_replay_provenance_test.go:174-485`: 17 tests, each one turn, one replay scope and one `hasContentKind` check. The WebSearch cases at 424 and 441 hit the same branch.

Plan: one table `{name, turn, scope, kind, wantKept}` that always checks text survives. Keep 487, 531, 560, 618, 642, 685 and 813 separate. Mutations: flip the keep/drop decision per content kind. About -170.

### 9. A 429-line migration test sits in the replay file (medium, organization)

`session_replay_provenance_test.go:855-1283` tests pruning of retired cheap models and fallbacks on restore. It repeats a `ResolveProfile` closure about 11 times and an environment registry load three times; the load also appears at `session_set_model_alternatives_test.go:136-153,180-197`. Migration coverage stays.

Plan: move it to `session_restore_model_migration_test.go` with one local fixture and a table. Every current case stays as a named row. About -150.

### 10. SetModel tests are spread over ten files with repeated cases (medium, organization)

- Document accept tests (`session_set_model_test.go:497,532,552,574,726`) and reject tests (455,597,622,758) are two sides of one table.
- Fail-open tests at 220, 240, 263 are three rows. Alternatives 105/121 differ by one argument pair. `session_set_model_live_roster_test.go:79,137` differ by one disabled row.
- `session_resolve_profile_test.go:21` `testResolver` is a subset of `testResolverFull` at 568; more copies at 27, 668, 790.
- `session_set_model_covtest_test.go` carries a coverage label; its unknown-protocol test repeats a row of `session_set_model_test.go:689`.
- Listing fakes at `session_set_model_test.go:163-190`, `session_live_model_metadata_test.go` and `session_listing_budget_test.go` re-create the existing `fakeAdapter.liveModels` hook.

Plan: three files by behavior: resolution, history representability, live membership and alternatives. One resolver fixture. Keep both CheapRoute tests (alternatives 108, 176). About -350.

### 11. web_search absence is tested seven times here (medium, over-testing)

`session_perf_test.go:183` (its `want` column is false in every row), `session_surface_behavior_test.go:34,52,69,89`, `session_resolve_profile_test.go:401,430`. Survivors: `tool_web_search_test.go:19`, `provider_instance_integration_test.go:216`, `provider/profile_test.go:673`.

Plan: delete these seven tests and `webSearchIsWired`. Keep surface_behavior 111 and 127. Mutation: re-register a `web_search` function tool, both at init and on switch. If the switch mutation survives, keep one resolve_profile case with finding 2's error check. About -150.

### 12. session_perf_test.go is seven topics under a misleading name (medium, organization)

Tool-definition cache (25-292), history copy (295), AfterAction (345), prompt components (427-586), project docs (594-716), session metadata (743-950), restore (978-1189). Tests 79/102/142 are clones. The metadata tests at 743-887 exercise package `schema`; `agent/snapshot_golden_test.go:116,129`, `schema/snapshot_id_validation_test.go:141,167` and `schema/cov_s5_snapshot_test.go:79` cover much of it. No ordinary schema test checks `UpdatedAt` order.

Plan: split by topic; move `TestListSessionMetas_SortedByUpdatedAt` (846) and the missing-directory case into `schema`, since the cov_s5 survivor may be pruned; drop the rest of 743-887 after mutation proof; share the setup at 978/1057/1096. About -180.

### 13. The bare-text fallback files paste their harness (medium, duplicate-helpers)

`session_root_bare_text_fallback_test.go` has 13 `collectEvents` setups and 17 drain blocks, and its tables at 76-262 and 594-754 dispatch on `tc.name`. `session_subagent_bare_text_fallback_test.go` repeats a ~16-line create, decode, look up and wait block 11 times; `countSubagentTranscriptTurns` returns six positional values.

Plan: one `runBareTextTurn` helper returning events and requests, one subagent start helper built on the existing `spawnRuntimeAgent`/`waitForRuntimeSubagent`, a struct for the counts, and closures in the table rows. About -300.

### 14. At least a dozen ways to collect session events (medium, duplicate-helpers, cross-cutting)

`collectEvents` (`session_parity_test.go:58`) returns slice pointer, mutex and done channel, which forces the drain blocks above. Others include `captureEvents`, `captureSessionEvents`, `recordEvents`, `drainEvents`, `drainEventsLossless`, `drainPendingEvents`, `pifDrainEvents`, `tfpDrainSessionEvents`, `drainSessionEvents`, `transcriptWarningOrderingDrainAll`, and `serveAndRecord` (`session_turn_boundary_test.go:44`). Agent tests contain 168 `range x.Events()` loops.

Plan: keep one recorder in `testkit_test.go` whose close-and-return method hides the mutex and channel. Convert this slice first and delete each old helper with its last caller. About -200 in this slice.

### 15. Blocked-fold fixture pasted five times (medium, duplicate-helpers)

`session_self_compact_test.go:453,556,622,710,784` each build a ~18-line blocking cheap-model provider; `session_model_test.go:1494` already has a shared version. 506 is a copy of 391, 453/556 are two rows, 167/196 can merge, 886/917/938 share the nudge setup.

Plan: extend the `session_model_test.go` fixture and use it in all five. Keep the four distinct race outcomes: append during fold, concurrent compaction, removed attention turn, side effects not consumed. About -130.

### 16. Work-time and restore-seed tests overlap (medium, duplicate-tests)

- `session_workmillis_test.go:48` is a line-for-line prefix of 196, which makes the same in-memory check and more.
- `session_workmillis_test.go:162,254` and `session_turn_ended_test.go:66` share one close-mid-turn setup.
- `session_state_test.go:53`, `session_turn_ended_test.go:41`, `session_last_message_test.go:95` and `session_origin_test.go:69` each restore a session from metadata to check one field.

Plan: delete 48 (survivor 196); one close-mid-turn test asserting state, memory and disk; one restore-seed test with all fields set. Mutations: drop each field from the restore path in turn. About -170.

### 17. Provider parity tests repeat literals for three providers (medium, over-testing)

`session_parity_test.go` runs 14 scenarios, most across three providers, with about 14 raw `llm.Response` literals that `agenttest.ToolCallResponse` can build. The test at 661 is a superset of 118. Single-step and multi-step cases differ only in strings. 849 runs only openai. The background-shell test asserts the copy "running in background".

Plan: use the agenttest builders, drop 118 (survivor 661), fold single-step into multi-step, and assert the background job's state. About -250.

### 18. Stand-down tests hand-seed what a harness already does (medium, duplicate-helpers)

`session_turn_boundary_test.go:267,323,367,407,482,526` repeat the claimed-turn `mutate` block; 141, 222, 267, 526 repeat the job notification. `newStandDownHarness`/`seedOwnedRunningTurn` in `session_notification_standdown_test.go` does this. 78, 108 and 177 run the same scenario. `session_poisoned_wake_gate_test.go` repeats accept x5, claim-and-check x6, record-turn x3. `session_running_turn_release_test.go` repeats a ~25-line retry-exhaustion block.

Plan: move the harness to a helpers file and use it in these files plus `session_steer_always_lands_test.go:157`; merge 78/108/177 with all three assertions. About -200.

### 19. Small clone groups to fold (medium, duplicate-tests)

- `session_steer_always_lands_test.go:33,121,157,197` repeat a mutex counter; 99 and 121 are one scenario.
- `session_pending_user_input_test.go:207,246` are clones that each build a 20,000-record fixture.
- `session_orphaned_tool_repair_test.go:139,172` differ by one steering kind.
- Attempt-cap tests in `session_stream_test.go` (five), Observation tests in `session_stream_attempt_test.go` (four), `session_round_events_test.go:161,191`.
- `session_task_effort_test.go:288,335` are two rows; 443 and 620 discard the result of `stuckEscalation(1)`.
- Park-an-emitter block x4 in `session_lossless_events_test.go:103,163,214,283`.

Plan: one table or helper per group, keeping every row. About -270.

### 20. Voice presentation tests repeat the evidence decoder (medium, duplicate-helpers)

`session_voice_presentation_test.go:98,239,380,566` decode the evidence inline although `checkVoicePresentationRestoredRequest` exists. Steer-and-drain loops at 172, 283, 298, 466; 20-turn padding loops x5; raw tool-call responses x6.

Plan: one decoder, one padding helper, and `agenttest.ToolCallResponse(communicateCall(...))`. About -120.

### 21. Tests of fakes, and a dead cleanup hook (low, over-testing)

`session_test.go:147,171` test `fakeAdapter`; `session_script_adapter_behavior_test.go` (108 lines) tests `sessionScriptAdapter`. testing.md:51 says never to test test-only helpers. The shared script engine keeps its direct test in `internal/agenttest/script_test.go`. `cleanupTrackingEnv.Cleanup` (`session_test.go:410-426`) sleeps 100 ms but never runs: its only user, `checkpointTrackingEnv` (`session_lifecycle_test.go:874-896`), overrides it.

Plan: delete these tests, merge the tracking env into its one user, and rename the remaining `session_test.go` to `session_fakes_helpers_test.go`. About -180.

### 22. Tests filed under the wrong topic, with history in comments (low, organization)

- `session_read_repeat_test.go` holds `memory_read` tests; `session_thinking_replay_test.go` holds model-fallback tests with one adapter/resolver closure repeated four times.
- `session_tooldeps_test.go` copies a fake read guard twice; real-session coverage exists in the read-repeat tests.
- A grep for issue numbers, review rounds, kata IDs and spec sections finds 84 lines in the slice, 28 in `session_poisoned_wake_gate_test.go`. `session_recursion_test.go` still says "Red today", and its doc gives a default that disagrees with its row.

Plan: move the tests, share the closures, and clean comments only in files another PR already touches. About -80.

### 23. Hand-rolled timeouts beside existing helpers (low, duplicate-helpers, cross-cutting)

41 sites in the slice (319 in agent) write a 30 s context by hand where `tripwireCtx(t)` exists. 27 lines in the slice use `time.After`, most of them plain waits that `waitForTestSignal` (`job_watch_test.go:87`) covers.

Plan: convert file by file inside the PRs above. Keep the deliberate bounds in `session_lossless_events_test.go:385-393,455`. About -120 in this slice.

### 24. Two healthy-looking fuzz targets overstate what they check (low, weak-oracle)

`session_turn_completion_program_fuzz_test.go`: the `FuzzTurnFallbackLifecycleProgram` doc says every adapter request has a matching transcript record, but the body at 311-350 does not check that. `FuzzSessionLoopRecoveryProgram` (678-689) re-implements `looksLikeQuestion` as its oracle; `session_lifecycle_test.go:1107` has the real table. `FuzzSessionMetadataHelpers` in `session_misc_fuzz_test.go` checks constants and `*new(text) != text` on every input.

Plan: add the transcript check or correct the doc; drop the re-implemented oracle and the constant checks. About -40.

## Recommended sequence

1. Findings 2, 3, 4: make weak tests prove their claim before anything is deleted on their strength.
2. Finding 1: delete the input-ignoring targets, before the `cov_*` prune.
3. Findings 8, 11, 16, 17, 19: deletions and tables, each with a named survivor and seeded mutation.
4. Findings 14, 13, 15, 18, 20: event recorder first, then the fixtures that depend on it.
5. Findings 9, 10, 12, 21, 22: moves and splits, with a `scripts/ops/test-inventory.sh` diff in the PR.
6. Findings 6, 7: sleeps, then parallelism, validated in the CI race lane.
7. Findings 5, 23, 24: 5 needs small production changes (warning codes); 23 rides along with other PRs.

Estimated net for the slice: about -3,400 lines. Findings 10, 11 and 2 touch the same resolve_profile tests, so the totals overlap slightly.

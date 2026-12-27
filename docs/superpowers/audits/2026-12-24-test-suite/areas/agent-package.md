# Area: package `agent` (the flat directory, not its subpackages)

Audited at e07fce9ff7, 2026-12-24. Read-only: no tests or builds were run. Covers 18 slices and 408 verified findings. Agent subpackages, sandbox, execenv and MCP slices belong to another lead.

## Health

The behavior tests are good. They drive real sessions, journals and controllers below a scripted provider, and no slice proved a product defect. The package is hard to work in because it accretes: each incident, plan phase and coverage push added its own file, fixture and near-copy.

| Measure | Value |
|---|---|
| Test files / lines | 1,292 / 517,811 |
| Production lines | 148,915 |
| Top-level tests / fuzz functions | 9,512 / 146 |
| Files named `*cov*`, `*_branches` or `*seed100*` | 180 files, 50,130 lines |
| Files behind the `evenerfuzz` tag | 121 |
| Files over 2,500 lines | 18 (largest 6,229) |
| Serial tests in the measured run | 1,850, 344 s of work before any parallel test starts |

**Net lines after removing double counting: about -57,756.** The slices add up to -60,476; 2,720 lines were counted twice. -3,180 of the net needs a decision from Jesse, leaving -54,576 that can start under existing rulings. These are estimates by reading. The overlap deductions are this report's estimates too. Every deletion still needs its proof at PR time.

That is about 11% of the test lines. The rest is mostly real behavior coverage, and this plan does not try to shrink it.

| Work | Net lines |
|---|--:|
| A. Make tests able to fail, close gaps | -951 |
| B. Hot tests, sleeps, host-dependent fixtures | -716 |
| C. Test-only copies of production code | -1,565 |
| D. Unit scripts registered as fuzz targets | -7,632 |
| E. Unreachable or unneeded engines | -3,215 |
| F. Tests in the wrong package, tests of the harness | -7,432 |
| G. Folds by topic | -35,048 |
| H. Shared kit | -665 |
| I. Copy oracles | -788 |
| J. Moves, names, comments | -710 |
| K. `t.Parallel` on the long tail | +966 |

## High-severity items, checked against the code

I opened the code behind all 12 items the slices rated high. Ten stay high. Two drop to medium.

| Finding | What the code shows | Verdict |
|---|---|---|
| wt-1 | `session_tools_worktree_errors_test.go:21-28` says the behavior is "already covered in depth" elsewhere and the file exists "to make the error-TEXT contract explicit", which testing.md bans. | high |
| wt-2 | `FuzzWorktreeFaultLifecycleProgram` picks one of 17 scenarios from byte 0. `FuzzWorktreeSeed100ExactProgram` takes `_ []byte`. 2,109 lines. | high |
| sr1-2 | `FuzzSessionEngineCoverage` runs 21 named `Test*` functions "so their session-engine statements participate in the strict tagged fuzz union". `FuzzForkExactFaultProgram` discards `_, _ = forkSessionWithDeps(...)`. | high |
| jw2-1 | `execReadTranscript` rejects `source`, `attempt_id` and `body` (`session_tools_transcript.go:355`) and is the only production caller of `execReadSessionTranscript` (:399). So the API-log branch at :851 and `apilog_read.go` (782 lines) cannot run. `evener doctor apilog` has its own reader in `agent/doctor/apilog.go`. The dead reader was still being optimized on 2026-11-16 (6697ff035d, "perf(doctor)"). | high, needs Jesse |
| rr2-1 | 40 `TestTaskStore_*` and `TestTask_*` functions in `agent/task_store_test.go` use only `agent/task`, which has its own 37-test file. | high |
| rr1-1 | `plugin_real_test.go:26` hardcodes one developer's home-directory plugin cache; 20 of the 21 tests skip without that cache. | high |
| rr1-2 | `TestInitPlugins_CombinesMultiplePlugins` rebuilds the merge inline under the comment "Simulate initPlugins". It would pass if `initPlugins` stopped merging. | high |
| mem1-3 | `NoWarningAfterRead` and `NewFileNoWarning` fail only if a `write_file` event contains "WARNING". No event at all also passes. | high |
| jw1-1 | Two tests build about 2,000 sessions each. The continuation test (13.62 s) asserts only that siblings stay unopened, which three siblings prove. The budget test (12.75 s) does need more children than `activityMaxWorkUnits`. | high |
| goal-4 | `ForeignSweepPreservesOccupiedLanes` repeats `NestedColdRestore` on the same real-git fixture and adds only `branchExists` (5.48 s and 5.27 s, both serial). | high |
| jw1-4 | `TestLoadHistoricalActivityBase_StatError` calls `t.Logf` when the expected error is missing, so it cannot fail. Real, but contained to one coverage file. | medium |
| dra-1 | About 286 serial tests could take `t.Parallel()`. The timing data below says most of that buys little. | medium |

## Root causes

Ids are slice-number: wt = session-tools-worktree, exec = session-tools-exec, rest = session-tools-rest, caa1 and caa2 = session-client-attention-ask, goal = session-goal-retirement-activity, mem1 and mem2 = session-model-skill-memory, sr1 and sr2 = session-rest, dra = delegate-resource-attention, dt1 and dt2 = delegate-tree-rest, jw1 and jw2 = jobs-watch-transcript, cov = cov-fuzz-files, rr1 and rr2 = root-rest.

1. **Some tests cannot fail for the reason they state.** They rebuild production logic in the test, check only that text is absent, log instead of failing, or never reach the branch. A few named gaps sit beside them. Members: mem1-3, mem1-4, mem1-5, mem1-9, rr1-2, rr1-3, cov-7, sr2-2, sr2-3, sr2-4, sr2-24, mem2-2, mem2-3, dra-2, dra-14, dt1-1, dt1-2, jw1-4, jw1-15, jw1-16, jw2-7, rest-5, goal-3, goal-19, exec-6, exec-15, exec-23, cov-18, caa1-1, caa2-2, caa2-3, caa2-20, caa1-3, caa1-4, rest-7, sr1-1, wt-23, caa2-17.
2. **Production code moved into test files, or stopped being reachable, and its tests stayed.** `test_only_helpers_test.go` and `wrappers_for_tests_test.go` hold 692 lines of former production functions. `createShell`, a drifted copy of the shell start path, is used by 54 test files. Members: cov-1, rr2-2, exec-2, exec-3, dt2-1, dt2-3, dt2-4, jw2-2, jw2-15, caa2-1, caa2-6, caa2-9, dt1-9, mem2-14, jw2-3, jw2-1, rr2-3.
3. **Unit scripts were registered as fuzz targets to raise coverage.** The input is ignored or only picks a scenario. They run in `make fuzz` but not in `make test`. They also call ordinary tests by name (93 from 23 files in `session_init_worktree_seed100_fuzz_test.go`), so pruning a `cov_*` file breaks the tagged build. Members: exec-1, jw2-10, jw1-3, goal-2, cov-5, sr1-2, sr2-1, goal-1, mem1-20, caa2-23, wt-2, jw1-2, jw2-12, jw2-22, exec-21, rest-6, rest-8, rest-9, dt1-12, dt1-19, cov-2, cov-3, cov-4, cov-8, cov-9, exec-20, jw2-13.
4. **The coverage wave wrote one function per branch.** Most need a table, some need deletion, and a real minority are the only test of their branch. Members: dt1-6, dt1-7, dt1-8, dt2-2, dt2-5, dt2-6, dt2-7, dt2-9, dt2-18, dra-5, jw1-11, jw2-8, jw2-11, caa1-3, caa1-5, caa1-6, caa2-18, mem1-19, cov-6, cov-10, cov-11, cov-12, wt-7, wt-8, wt-9, exec-4, exec-5, rest-1, rest-2, rest-3, rest-10.
5. **Each regression brought its own scenario and fixture.** Tests that differ by one input sit in separate functions with 20 to 60 lines of copied setup, often beside a helper that already does it. Members: wt-1, wt-4, wt-5, wt-6, wt-11, wt-12, wt-13, wt-15, wt-16, wt-17, wt-21, dt1-4, dt1-5, dt1-10, dt1-14, dt1-17, dt1-18, dt1-25, dt2-8, dt2-16, dt2-19, rr2-15, dra-6, dra-7, dra-8, dra-9, dra-10, dra-11, dra-12, dra-13, dra-18, dt1-11, dt1-13, dt1-15, dt1-16, dt1-24, dt2-11, dt2-14, dt2-15, dt2-20, rr2-16, rr1-15, rr1-16, jw1-5, jw1-6, jw1-7, jw1-10, jw1-12, jw1-14, jw1-17, jw1-18, jw2-14, jw2-17, exec-7, goal-22, rest-4, rest-16, jw2-4, jw2-5, jw2-6, jw2-16, jw2-23, rr2-9, exec-8, exec-9, exec-11, exec-13, exec-14, exec-18, exec-19, exec-22, rest-11, rest-12, rest-13, rest-15, rest-18, rest-20, rr2-13, rr1-11, sr1-21, caa1-2, caa1-7, caa1-8, caa1-9, caa1-10, caa1-11, caa1-14, caa1-15, caa1-16, caa1-17, caa1-18, caa2-4, caa2-5, caa2-7, caa2-8, caa2-11, caa2-12, caa2-13, caa2-14, caa2-15, caa2-16, caa2-19, caa2-21, caa2-25, goal-5, goal-6, goal-7, goal-8, goal-10, goal-11, goal-12, goal-13, goal-14, goal-15, goal-16, goal-18, goal-23, goal-24, mem1-2, mem1-7, mem1-8, mem1-10, mem1-14, mem1-15, mem1-16, mem1-17, mem1-18, mem1-21, sr1-22, sr2-15, mem2-1, mem2-6, mem2-7, mem2-8, mem2-9, mem2-10, mem2-11, mem2-12, mem2-13, mem2-15, mem2-16, mem2-18, mem2-19, mem2-20, mem2-21, mem2-25, sr1-3, sr1-4, sr1-5, sr1-6, sr1-11, sr1-15, sr1-16, sr1-17, sr1-18, sr1-23, sr2-8, sr2-9, sr2-10, sr2-11, sr2-12, sr2-13, sr2-16, sr2-17, sr2-18, sr2-19, sr2-20, rr2-8, rr2-10, rr2-11, rr2-12, rr2-17, rr1-6, rr1-14, rr1-17, rr1-18, rr1-19, cov-13.
6. **Tests stayed behind when their code moved to a subpackage, or they test the harness.** Members: rr2-1, rr2-6, rr2-7, rr2-14, rr2-19, rr2-20, rr1-7, rest-10, jw2-9, rr1-1, rr1-8, rr1-9, rr1-24, cov-16, dra-3, dra-17, rr1-5, rr1-13, wt-19, mem1-22, sr2-21, dt1-3, rr1-4, mem2-17.
7. **Shared helpers are hard to find**, so they are rewritten: at least a dozen event collectors, seven tool-result finders, about eighteen fault filesystems. Members: sr1-12, sr1-13, sr1-14, sr2-14, sr2-23, rr1-20, rr1-21, rr1-22, goal-25, mem1-23.
8. **Prose is used as the oracle.** Refusals often have no typed error to match. Members: wt-10, exec-10, rest-19, caa1-12, caa1-13, caa2-22, goal-17, mem2-23, sr1-7, sr1-20, sr2-5, dra-16, dt1-20, dt2-17, jw1-13, cov-15, rr1-23, rr2-5.
9. **Time is spent in a few places.** Twenty serial tests hold a third of the serial work. Others sleep, or always wait out a window when they pass. Members: jw1-1, jw1-8, goal-4, goal-20, rr1-10, sr1-8, sr1-9, wt-14, dra-19, dt1-22, rest-14, rest-17, mem1-6, mem1-11, mem1-12, exec-17, jw2-19, dra-15, dt2-12, sr2-6, rr2-4, rr2-18, exec-16, exec-24, mem1-13, mem2-4, mem2-22, jw2-18, caa1-20, wt-22, rr1-12, dra-1, dt1-23, dt2-10, caa1-19, caa2-10, goal-21, sr1-10, sr2-7, mem2-24, jw1-9, wt-20.
10. **Layout hides the topic.** Coverage, phase and issue labels, helpers and `TestMain` inside topical files, and 18 oversized files. Members: wt-3, wt-18, exec-12, rest-21, caa1-21, goal-9, mem1-1, mem2-5, sr1-19, sr2-22, dra-4, dra-20, dt1-21, dt2-13, jw2-20, cov-14, rr2-21, exec-25, caa1-22, caa2-24, goal-26, sr1-24, jw2-21, cov-17, rr1-25.

## Conflicts settled

- **Parallelize everything, or not.** Ten slices propose about 1,000 added `t.Parallel()` lines. The recorded history in `docs/developing-evener/agent-test-serial-prefix.md` says a 340-test sweep failed 2 of 12 stress runs, while converting 25 costly tests gained the same time. The new run agrees: the top 20 serial tests hold 118 s of 344 s, and 1,387 tests under 0.15 s hold only 56 s together. So fix hot tests first (B1), prune second, and convert the tail by measured file cost last (K1).
- **Timing caveat.** That run used coverage instrumentation on a host at load 35 to 40 and hit its one-hour limit. Use it to rank, not to budget.
- **Two of the slowest tests may just pay for a build.** `TestCodeModeAgentsE2E_ZeroGoroutineLeak...` (21.88 s) and `TestColdRestoreRecoversAReachabilityExcludedCLITool` (16.25 s) both call `sync.Once` helpers that run `go build` (`codemode_agents_test.go:43`, `cov_intg_mcp_test.go:46`), so the first caller pays. The second also waits out the 15 s stop deadline according to x-runtime-2. Measure both parts before changing either. No slice reported the second test.
- **Fold the task tests or move them whole.** package-boundaries-agent-1 moves them whole; rr2-1 deletes twins and ports the behaviors with no twin. Follow rr2-1, since moving duplicates would only relocate them.
- **Which event collector wins.** rr1-21 is right that they are not interchangeable. Keep three: `recordEvents` (lossless, closes the session, marks it served), `drainEvents` (collect until close) and `drainPendingEvents` (non-blocking).
- **A new fault filesystem.** sr1-13 wants one hooked wrapper; caa1-17 defers because of the ruling to phase out `afero` (G7). Do not write a new `afero` wrapper here. Reuse the existing wrappers and add only the transcript-swap helper.
- **Survivors that another finding deletes.** Move and rename these before pruning their files: `delegate_runtime_covtest4_test.go:144` (survivor for cov-1, file pruned by dt1-7); the asserting tests in `session_tools_jobs_cov` and `_covtest2` (survivors for exec-1, files split by exec-5); `watch_pure_covtest_test.go:736` (survivor for jw2-22, file split by jw2-11); `cov_s4_tool_test.go:434` (survivor for rr2-20); `TestCovMarshalBoundedJSON2` and the other cov survivors named by exec-4 and cov-8.
- **Real git for removes.** wt-12 converts many tests to the scripted model; wt-13 shows the force-dirty case must stay real, because the model deletes the directory with or without `--force`.
- **"Never runs" claims.** The verifiers corrected these: tagged targets do replay in `make fuzz`. The defect is misplacement and poor failure location.

## Target organization

- One file per topic, named `<subject>_<behavior>_test.go`. No coverage, branch, seed, phase, issue or round labels.
- Topical files import helpers files, never each other.
- Fuzz targets only where input reaches a real property. One tagged byte reader for the package.
- Error paths live in ordinary tests that inject one fault and check it with `errors.Is`, plus the side effect that did not happen.
- Files that end over 2,500 lines after the folds are split by topic, as ruling W2-19 already allows.

### Shared kit

Everything here exists today except the rows marked new. A new helper lands only in the PR where it replaces at least three real callers and removes more lines than it adds.

| Home | Contents | Now lives in |
|---|---|---|
| `testkit_test.go` | `newSession` and options, `tripwireCtx`, `seedTestTranscript`, the three event collectors, `toolResultTextForCall`, `waitForTestSignal`, `newTestSession` | testkit, `subagents_test.go`, `job_watch_test.go`, `delegate_disposal_hint_test.go`, `session_environment_rollback_regression_test.go` |
| `testkit_test.go`, new | `restoreSession(t, stateDir, id, cfg, opts...)`, replacing more than 20 local restore helpers | |
| `testmain_test.go` | `TestMain` and its shard-run test | `session_tools_worktree_create_test.go:65`, `:1246` |
| `session_worktree_helpers_test.go` | `newWorktreeRepo`, `newScriptedLaneRepo`, one dispatch driver `manage(t, op, args)` | worktree create and scripted files |
| `delegate_controller_helpers_test.go` | `newDelegateControllerTestHarness`, `reopenDelegateController`, one path-based opener | `delegate_tree_controller_test.go:760`, `delegate_tree_restore_test.go:773` |
| `delegate_supervision_helpers_test.go` | cold delegate fixture, `restoreSupervisionRoot`, `loadDelegateTerminalPacket`, a warm-delegate builder (new) | supervision, runtime and drain files |
| `jobs_helpers_test.go` | `newTestJM`, `failAppendN`, the job-log writer (renamed from `s1cov_writeJobLog`), the batch append fault | `jobs_test.go`, `cov_s1_job_log_helpers_test.go`, `cov_w2watch_detached_test.go` |
| `job_watch_hub_testhelpers_test.go` | hub-watch fixture (new) and roster helpers | five near-identical setups |
| `session_tools_helpers_test.go` | tool-call helper (renamed from `s3cov_exec`), `toolResultJSON`, background-shell starter, `newTestCodeWorkerPoolStub` | cov_s3 and topical files |
| `session_client_mutation_helpers_test.go` | `steerText` and `startText` (new; 57 and 34 plain call sites), wire-code check, fence arm and disarm | queue files |
| `hook_helpers_test.go` | hook session fixture (renamed from `intg_hookSession`) | `cov_intg_hooks_test.go:28` |

`waitForTestSignal` can become a thin caller of a generic receive in `internal/testwait` if x-determinism-2 lands. Do not write a second one here.

## PR steps, in order

Rules for every step:
- Name the survivor and run `dev test-redundancy unique`, `mutate` and `proof` for deletions. Pure moves show an empty `scripts/ops/test-inventory.sh` diff.
- Remove fuzz registry, budget and coverage-ignore rows in the same PR as the target. The findings touch or cite at most 76 of the 146 `agent` root targets, and some of those stay; count the rows per PR.
- Keep deletions, folds and moves in separate commits. Clean history comments only in files already open.
- File lists come from the findings' cited locations. They include some survivors and production files that are only read.

### Phase 1: make tests truthful (no dependencies)

**A1. Session, plugin and memory oracles.** 2 PRs, -309. mem1-3, mem1-4, mem1-5, mem1-9, rr1-2, rr1-3, cov-7, sr2-2, sr2-3, sr2-4, sr2-24, mem2-2, mem2-3.
- Proof: drop the second plugin in `initPlugins`; never warn, then always warn, on an unread overwrite; allow `..` in the memory environment; delete the byte clause at `session_codemode_refs.go:78`; pass 0 at `session.go:2928`. Each must fail a rewritten test that passes today.
- For mem1-3, sample the guard before the write runs. Afterwards it is empty for every row.
- Tests (21): codemode_transparent_results, cov_s2_getters, cov_s2_modelcall, cov_w2conc_progresstick, cov_w3init_subagents, cov_w3sub_session_tools_shell, plugin_integration, session_dod_definition, session_fold_publication, session_lifecycle, session_memory, session_misc_fuzz, session_model_switch_images, session_notes_refine, session_notes_roborev4, session_pending_question, session_resolve_profile, session_scratch_end_unix, session_shutdown_preserve, session_stream_communicate_preview, session_turn_completion_program_fuzz. Other: session.go, session_codemode_refs.go.

**A2. Delegate, jobs and transcript oracles.** 2 PRs, -412. dra-2, dra-14, dt1-1, dt1-2, jw1-4, jw1-15, jw1-16, jw2-7, rest-5, goal-3, goal-19, exec-6, exec-15, exec-23, cov-18.
- Proof: delete each guard in `admitLeaseLocked` (`delegate_tree_controller.go:1514-1524`) and see only its row fail; swallow the jobs stat error (require the `*fs.PathError` path to be `jobs.jsonl`, or the delegate read hides it); emit a bogus ref for a legacy bucket.
- Tests (37): delegate_delivery, delegate_freshness_delegation_gate, delegate_freshness_revision, delegate_inline, delegate_resource_supervision, delegate_resource_watch, delegate_runtime_covtest3, delegate_tree_attention_branches, delegate_tree_controller_covtest, delegate_tree_controller_covtest2, delegate_tree_finish_branches, delegate_tree_finish_covtest, delegate_tree_reclaim_branches, delegate_tree_reclaim_covtest, fuzz_ar_outline, job_delegate_covtest, job_transcript_read, job_transcript_read_covtest, jobs_activity_incremental_fold, jobs_activity_past_covtest, session_close_lock_order, session_jobtree_drain_backoff, session_jobtree_drain_serve_lifecycle, session_jobtree_drain_stall, session_jobtree_drain_stopped_delegate, session_jobtree_drain_terminal, session_lifecycle, session_tool_repair_integration, session_tool_repair_issue621, session_tool_repair_oneof, session_tools_codemode_nodefs, session_tools_covtest2, session_tools_doctor, session_tools_file_bundled, session_tools_transcript_branches, skill/discovery, transcript_lookup. Other: delegate_tree_controller.go, delegate_tree_intents.go, subagents.go.

**A3. Client-side oracles.** 1 PR, -255. caa1-1, caa2-2, caa2-3, caa2-20.
- Proof: emit the resolved escalation event twice; compute kept URLs from the first read; accept a boolean `output.message`.
- Tests (13): session_attention, session_attention_branches, session_awaiting, session_client_mutation_queue_branches, session_client_mutation_recovery_outcome, session_client_mutation_wrapper, session_communicate, session_communicate_await_answer, session_communicate_issue627, session_communicate_issue831, session_escalation, session_escalation_invariants, session_queue_skills_projection. Other: session_attention.go, session_client_mutation.go, session_state.go, session_tools_communicate.go.

**A4. Named gaps.** 2 PRs, +25. caa1-3, caa1-4, rest-7, sr1-1, wt-23, caa2-17.
- Eight session-start and restore fault points, three snapshot-validator branches, web-fetch faults, two adopt refusals, macOS escalation. The caa1-3 table lands with caa1-4 because the gaps are rows in it.
- Proof: swallow the error at each `sessionInitFault` site; delete each validator block. Must land before D2.
- The macOS change is useful only when someone runs it there: CI has no macOS Go job (x-never-run-4).
- Tests (9): execenv/securepath_grant_target, session_client_mutation_persist, session_client_mutation_persist_covtest, session_escalation_e2e, session_escalation_exec, session_escalation_invariants, session_init_seed100_exact_fuzz, session_tools_aux_exact_fuzz, session_tools_worktree_adopt. Other: execenv/securepath_darwin.go, session_client_mutation_persist.go, session_tools_worktree_switch.go, tool_web_fetch.go.

**B1. Hot tests.** 3 PRs (activity and retirement; close and manager windows; the rest), -471. jw1-1, jw1-8, goal-4, goal-20, rr1-10, sr1-8, sr1-9, wt-14, dra-19, dt1-22, rest-14, rest-17, mem1-6, mem1-11, mem1-12, exec-17, jw2-19.
- Proof: recompute the revision by a tree walk on resume (jw1-1); make the foreign sweep delete an occupied branch (goal-4); delete `disposeWG.Wait()` and `sweepWG.Wait()` separately (sr1-9). Record before and after times on a quiet host.
- Keep the budget test's child count above `activityMaxWorkUnits` and build its fixture with raw files.
- Tests (31): codemode_agents, delegate_isolation_close, delegate_resource_runtime, delegate_tree_reclaim, execenv/list_dir_budget, job_notify, job_stop_live_watches, job_watch_hub, job_watch_hub_outage, job_watch_hub_roster_rebind, jobs_activity_past, retirement_timer, session_close_warning, session_compaction_withheld_marker, session_dispose_close, session_env_swap, session_frontier_resolutions_wire, session_frontier_wire, session_hub, session_hub_config, session_memory, session_retirement_preservation, session_tools_codemode_nodefs, session_tools_doctor, session_tools_hook_numbers, session_tools_hub_exponent, session_tools_hub_numbers, session_tools_hub_prevalidate, session_tools_hub_question, session_worktree_close, transcript_lookup. Other: delegate_tree_steer.go, execenv/listdir.go, job_watch_hub.go, jobs_activity.go, schema/snapshot.go, session_model_call.go, session_tools_doctor.go, session_tools_jobs.go, session_worktree_close.go.

**B2. Sleeps and ceilings.** 2 PRs, -245. dra-15, dt2-12, sr2-6, rr2-4, rr2-18, exec-16, exec-24, mem1-13, mem2-4, mem2-22, jw2-18, caa1-20, wt-22, rr1-12.
- Prefer the existing fake clock or `testing/synctest`. A goroutine blocked on a mutex is not durably blocked, so those cases need a signal.
- Proof: remove the pacing wait (rr2-18); skip the fallback digest retry (rr2-4); have Stop withdraw an inline waiter without resolving it (dra-15).
- Tests (31): closegrace_norace, closegrace_race, codemode_transparent_results, delegate_inline, delegate_resource_supervision, hook_field_corrections, jobs, sandbox/mcp_oauth_mask, session_attention, session_awaiting, session_lossless_events, session_memory, session_memory_refresh, session_namer, session_namer_quota, session_namer_temperature, session_notes_adversarial, session_notes_committed, session_poisoned_wake_gate, session_stream, session_stream_attempt, session_tools_codemode, session_tools_file_edit, session_tools_shell, session_tools_worktree_remove, session_worktree_close, subagent_intent_report, subagents, testkit, tool_output_fold, tree_counter. Other: cmd/evener-hub/internal/testperm/testperm.go, delegate_activity_report.go, delegate_inline.go, docs/developing-evener/testing.md, session_namer.go, session_stream.go, subagents.go.

### Phase 2: remove what pins the rest

**D2. Session replay targets.** 2 PRs, -1,870. sr1-2, sr2-1, goal-1, mem1-20, caa2-23. After A4. Do this first in the phase: it releases the `cov_*` tests that later steps rename.
- Port the asserting cases first: stale retry generation, model change on a closing session, three transcript warnings, the autosave warning, and fork append, close and child-meta faults.
- Proof: drop the warning in the append and autosave paths; swallow `persistErr` and `afterErr` in `session_lifecycle.go`.
- Tests (12): session_aux_exact_fuzz, session_engine_coverage_fuzz, session_go_tail_coverage_fuzz, session_init_error_restore_program_fuzz, session_init_seed100_exact_fuzz, session_init_worktree_seed100_fuzz, session_lifecycle_tail_coverage_fuzz, session_model_call_tail_coverage_fuzz, session_model_round_contract_fuzz, session_queue_lifecycle_program_fuzz, session_queue_stream_tail_fuzz, session_state_goal_exact_fuzz. Other: scripts/coverage/coverage-floor.sh, scripts/fuzz/fuzz-targets.txt, session_lifecycle.go, session_notifications.go.

**D3. Worktree targets.** 1 PR, -1,450. wt-2. After D2, which removes one user of the fault helpers. Keep `FuzzWorktreeSessionProgram`.
- `session_restore_close_status_program_fuzz_test.go` still needs `worktreeFaults`, so move those helpers first.
- Proof: drop the rollback when unlocking the departed lane fails.
- Tests (2): session_tools_worktree_fault_fuzz, session_tools_worktree_seed100_exact_fuzz. Other: scripts/fuzz/fuzz-targets.txt.

**D1. Job seed100 scripts.** 2 PRs, -1,335. exec-1, jw2-10, jw1-3, goal-2, cov-5. Before C1, because the scripts call its helpers.
- Port the asserting blocks: schema, prepare and forward faults, reconcile faults, drain contracts. Then make the batch append path unconditional.
- Proof: swallow the reconcile error; ignore the `appendEvents` error in `appendWatchRegistryEvents`; count a stop-gated child as outstanding.
- Tests (17): cov_s1_configure_watch, cov_w2watch_configure, job_manager_error_recovery_fuzz, job_shell_seed100_fuzz, jobs_nested_seed100_more, jobs_seed100_fuzz, jobs_seed100_more, jobs_seed100_range_a, jobs_seed100_range_b, jobs_seed100_range_c, session_jobtree_drain_seed100_more, session_tools_jobs_seed100_final, session_tools_jobs_seed100_more, session_tools_jobs_seed100_range_a, session_tools_jobs_seed100_range_b, session_tools_jobs_seed100_range_c, session_tools_jobs_seed100_range_d. Other: jobs.go, watch_registry.go, watch_send_rail.go.

**D4. Job, watch and transcript scenarios.** 3 PRs, -1,177. jw1-2, jw2-12, jw2-22, exec-21, rest-6, rest-8, rest-9, dt1-12, dt1-19.
- Most asserting bodies move to ordinary tests rather than disappear. The `stm*` helpers are tagged, so use `newSession`.
- Proof: make `readTranscriptFull` swallow a body read error; return a malformed raster as success.
- Tests (24): delegate_lifecycle_differential, delegate_lifecycle_model, delegate_tree_controller_fuzz, delegate_tree_reclaim_fuzz, job_shell_seed100_fuzz, job_watch_core_config_fuzz, job_watch_drain_render_fuzz, job_watch_events_output_fuzz, job_watch_seams_fuzz, job_watch_timers_observe_fuzz, jobs_fc2_seqfuzz, session_tool_round_tail_coverage_fuzz, session_tools_aux_exact_fuzz, session_tools_core_exact_fuzz, session_tools_discovery_read_fuzz, session_tools_misc_contract_fuzz, session_tools_shell_program_fuzz, session_tools_stateful_program_fuzz, transcript_read_tools_exact_fuzz, transcript_render_lookup_exact_fuzz, watch_attach_terminal_program_fuzz, watch_config_validation_program_fuzz, watch_pure_covtest, watch_restore_clear_history_program_fuzz. Other: scripts/fuzz/fuzz-targets.txt.

**D5. Program and finite-domain targets.** 3 PRs, -1,800. cov-2, cov-3, cov-4, cov-8, cov-9, exec-20, jw2-13.
- Add the timeout-plus-wait-error row to the shell table before deleting its fuzzer. Leave wrap-around readers alone so stored corpora keep their meaning.
- Proof: one seeded fault per named table (`TestClassifyStopOutcome`, `TestRouteNoToolCalls` and the others in cov-8); net-off `web_fetch` must never call its dependency.
- Tests (33): agent_misc_program_fuzz, cov_s1_watch_validate, cov_s3_misc, cov_s5_helpers, cov_stweb_fuzz, delegate_resource_supervision, eval_lifecycle_program_fuzz, fuzz_fc2_dispatch, fuzz_fc2_shellterminal, fuzz_jd_keep_listed_job_row, fuzz_jd_rearm_terminal_notification_decision, fuzz_lf_roundcontent, fuzz_mc_classify_model_error, fuzz_mc_effective_recorded_input_tokens, fuzz_wv_validate_send_target, fuzz_wx_watch, job_shell, jobs_covtest2, jobs_pure_covtest, lifecycle_covfuzz, nested_drain_branches_fuzz, remaining_exact_coverage_fuzz, session_tools_jobs_cov, session_tools_jobs_fuzz, session_tools_jobs_lifecycle_fuzz, session_tools_shell_program_fuzz, status_support_program_fuzz, watch_attach_terminal_program_fuzz, watch_config_validation_program_fuzz, watch_observer_fuzz, watch_pending_frame_program_fuzz, watch_restore_clear_history_program_fuzz, workspace_prompt_program_fuzz. Other: atif.go, builtin_agents.go, core_tool_names.go, scripts/fuzz/fuzz-targets.txt, scripts/fuzz/run-fuzz.sh, session_model_call.go, session_outline.go, watch_fire.go, workspace_info.go.

**C1. Test-only production shadows.** 3 PRs (jobs and watch; sandbox and delegate; client-mutation wrappers), -1,465. cov-1, rr2-2, exec-2, exec-3, dt2-1, dt2-3, dt2-4, jw2-2, jw2-15, caa2-1, caa2-6, caa2-9, dt1-9, mem2-14. After D1.
- Repoint tests at production functions, then delete the helper. Keep widely used adapters such as `watchCount` and `writeTranscript`.
- Proof: make `readOutputEdge` ignore `fromHead`; drop the session check in `watchListToolResultForReceiverShapes`; change the outcome in `delegatePermanentStartFailure`; reject an idle drain in `prepareDrainAsSteerInput`.
- Tests (40): cov_s1_job_log_helpers, cov_s1_watchlist_receiver, cov_s3_communicate, cov_s5_subagents_helpers, cov_stweb_fuzz, cov_w2watch_list, delegate_runtime_branches, delegate_tree_start, delegate_tree_start_branches, events_queue_covtest, jobs, jobs_cov, jobs_covtest2, jobs_output_visible, jobs_pure_covtest, sandbox_delegate_covtest, sandbox_delegate_program_fuzz, session_client_mutation, session_client_mutation_turn_namespace, session_communicate_issue627, session_go_tail_coverage_fuzz, session_lifecycle, session_lifecycle_slots_fuzz, session_openai_continuation_phase9, session_queue_cancel, session_queue_entrypoints, session_queue_lifecycle_program_fuzz, session_queue_promote, session_skill_delivery, session_tools_aux_exact_fuzz, session_tools_jobs_contract_program_fuzz, session_tools_jobs_covtest2, session_tools_worktree_covtest, subagent_start_hook, subagents_branches, subagents_covtest, test_only_helpers, watch_pure_covtest, watch_status_descendant, wrappers_for_tests. Other: delegate_create.go, delegate_fork_context.go, delegate_send.go, delegate_shell_repair.go, delegate_tree_attention.go, delegate_tree_controller.go, delegate_tree_finish.go, delegate_tree_start.go, historical_jobs.go, job_notify.go, jobs.go, jobs_activity_past.go, sandbox_delegate.go, session.go, session_client_mutation.go, session_client_mutation_input.go, session_jobtree_drain.go, session_notifications.go, session_queue.go, session_tool_round.go, session_tools_communicate.go, watch_clear.go, watch_fire.go, watch_projection.go.

**C2. `createShell`.** 1 PR, -100. jw2-3. After C1.
- Rebuild it on `newDelayedShell` and `commitDelayedShell`. First assert the durable failed record, so removing `appendStartForwardFailure` is caught. 54 files call it, so expect a few tests to change behavior.
- Tests (5): cov_s1_createshell, job_manager_error_recovery_fuzz, jobs, jobs_testhelpers, session_worktree_orphan. Other: job_shell.go.

**E2. Schema projection.** 1 PR, -615. rr2-3. Call `schemagen.Generator` directly. Survivor: the schema fuzz test.
- Tests (2): registry_schema_projection, registry_schemafuzz.

### Phase 3: tests that belong elsewhere

**F1. Send tests home.** 4 PRs, one per target package, `agent/task` first, -3,260. rr2-1, rr2-6, rr2-7, rr2-14, rr2-19, rr2-20, rr1-7, rest-10, jw2-9.
- Port what has no twin before deleting: disk round trips, transitive cycles, cancelled dependencies, template effort and insert, unchanged state after a refused second in-progress task; for the transcript writer, one `Writer` shared across goroutines and on-disk header fields.
- Proof: drop `depends_on` from the record; accept a transitive cycle; remove the writer mutex; lose the schema override on `WithModel`.
- Tests (29): internal/tool/cov_s4_tool, internal/tool/tool_covtest, plugin/agents, plugin_agents, profile, profile_overrides, provider/profile, provider/profile_overrides, provider/profile_reasoning_resolution, runtime_dir, salvage, sandbox_delegate_degrade, sdk_alignment, session_tools_ask_covtest, skill/discovery, skill/load, skill/metadata, skills, state_dir_anchor_windows, task/task_store, task_store, transcript, transcript/cov_s4_transcript_fault, transcript/format_v2, transcript/header_only_reopen, transcript/record, transcript/shared_file, workspace, workspace_info_meta.

**F2. Plugin tests.** 2 PRs, -1,142. rr1-1, rr1-8, rr1-9, rr1-24, cov-16. After A1. Delete `TestLive_Session_RealSuperpowersPlugin` with `plugin_real_test.go`, or the build breaks.
- Proof: drop skill discovery in `plugin.Load`; skip hook command execution.
- Tests (10): cov_intg_mcp, delegate_tool_ceiling_reachability_mcp, events, integration_smoke, mcp_first_connect_retry, plugin_agents_integration, plugin_e2e, plugin_integration_live, plugin_real, session_goal_live. Other: make/testing.mk.

**F3. Harness tests.** 2 PRs, -2,450. dra-3, dra-17, rr1-5, rr1-13, wt-19, mem1-22, sr2-21.
- Before dra-3, confirm that skipping the paced arm retry fails a supervision test. Keep the scripted-git honesty tests and the entry-kind audit.
- Tests (21): deadline_audit, deadline_sweep_residue, delegate_resource_supervision, delegate_resource_supervision_diagnostics, delegate_resource_supervision_stall_report, delegate_update_live, entrykind_audit, eval, eval_collector, eval_lifecycle_program_fuzz, git_fastpath_selftest, image_fixture, job_watch_events, memory_eval_support, session, session_lifecycle, session_model_call_alloc, session_script_adapter_behavior, session_tools_worktree_create, session_worktree_close, session_worktree_orphan. Other: .github/workflows/ci.yml, docs/developing-evener/testing.md, jobs.go, make/linting.mk, scripts/fuzz/fuzz-targets.txt.

### Phase 4: folds by topic

These can run side by side, because each owns its files. Each table keeps one row per current input unless a survivor is named.

| Step | PRs | Net | Must stay separate or be added first | Mutations |
|---|--:|--:|---|---|
| G1 Worktree | 3 | -1,830 | Create outside a repo (errors:46); zero-git-call checks; the livelock hold-then-release tests; `isolation_disposed` literal | Move the name check after the first git call; treat closed resumability as disposed; skip subagent recursion in the watch predicate |
| G2 Delegate tree | 5 | -3,889 | Add a reclaim `releasing` row and two sandbox floor rows; trace callers before removing any nil guard | Invert each predicate clause; allow `off` under a read-only parent; skip appending the pending notification |
| G3 Delegate resource | 4 | -3,220 | `warmDelegateUnservedRoot` sites; the raw-journal opener; the close races | Construct the child before the commit; sample the worktree before stopping shells; re-dispatch the hook on close retry |
| G4 Jobs and watch | 4 | -3,360 | Every clear topology; page-size check moves to :1345 | Admit siblings in clear authority; always append the pending event; mint a page-relative resume index |
| G5 Transcript | 5 | -3,365 | Entry points with their own symlink guard; `offset > total` in artifact search; one corrupt-line assertion | Remove each layout guard; rename each JSON tag; drop `needProjectID` from the key |
| G6 Tools | 4 | -2,450 | Rows pinning `offendingField`; the two `run_code` ordering tests | Skip publication when steer fails; swap repair branch order; report the window size as `total_bytes` |
| G7 Ask and attention | 4 | -2,155 | The five persisted method names; the plain-error Conflict row; append `attn_1` first in the fold table | Always tag, then never tag, the carrier; drop the disposition check; settle idle with a pending ask |
| G8 Queue and communicate | 4 | -2,143 | Restored-error half of await_answer :312; approve path for history | Ignore `next`; drop `SteeringHeld` guards; count a waited attempt as a round |
| G9 Goal and retirement | 4 | -2,390 | All four RefusedRearms tests; exact joined output in lifecycle | Credit a failed result as progress; key stop records by delegate only; skip each prepare load error |
| G10 Model and memory | 3 | -1,633 | The panic-exit flush; both cancellation branches; the request-definition check | Drop the normal flush; change `>=` in the turn check; omit each boundary correction |
| G11 Notes, skills, vision | 4 | -2,185 | Legacy persisted-note rows; ruling #6190 cases; `testRegistryWith` must not meet `ApplyLive` | Enqueue steering on replay; keep the old skill identity; ignore media type in fallback |
| G12 Session core | 6 | -6,428 | Mid-call effort change; failing resolver; the 577 api_log subtest; `TestArtifactsListOp` | Treat 429 as permanent; count an empty response as a tool round; flip each replay keep/drop decision |

Files and members:

- **G1**: wt-1, wt-4, wt-5, wt-6, wt-7, wt-8, wt-9, wt-11, wt-12, wt-13, wt-15, wt-16, wt-17, wt-21. Tests (23): delegate_messaging_test_helpers, session_queue_entrypoints, session_tools_worktree, session_tools_worktree_adopt, session_tools_worktree_branches, session_tools_worktree_covtest, session_tools_worktree_create, session_tools_worktree_dispose_branches, session_tools_worktree_dispose_covtest2, session_tools_worktree_errors, session_tools_worktree_prune, session_tools_worktree_remove, session_tools_worktree_scripted, session_tools_worktree_switch, session_tools_worktree_unlock, session_worktree_close, session_worktree_create_refusal, session_worktree_orphan, session_worktree_stranded_own_marker, session_worktree_switch_ctx_refusal, session_worktree_switch_refusal, worktree_scripted_failures, worktree_scripted_lane. Other: docs/developing-evener/testing.md.
- **G2**: dt1-4, dt1-5, dt1-6, dt1-7, dt1-8, dt1-10, dt1-14, dt1-17, dt1-18, dt1-25, dt2-2, dt2-5, dt2-6, dt2-7, dt2-8, dt2-9, dt2-16, dt2-18, dt2-19, cov-6, rr2-15. Tests (50): cov_s5_subagents_helpers, delegate_lane_handoff_fence, delegate_legacy_dormancy, delegate_legacy_state_covtest, delegate_name_label, delegate_runtime_covtest2, delegate_runtime_covtest3, delegate_runtime_covtest4, delegate_shell_repair_covtest, delegate_shell_repair_durable_prefix, delegate_shell_repair_finish_prefix, delegate_tool_ceiling_reachability, delegate_tree_attention_branches, delegate_tree_attention_covtest, delegate_tree_children_index, delegate_tree_controller_covtest, delegate_tree_controller_covtest2, delegate_tree_finish, delegate_tree_finish_branches, delegate_tree_finish_covtest2, delegate_tree_finish_fold, delegate_tree_reclaim_branches, delegate_tree_reclaim_covtest, delegate_tree_reclaim_covtest2, delegate_tree_restore, delegate_tree_restore_branches, delegate_tree_start_branches, delegate_tree_steer, delegate_tree_steer_covtest, delegate_tree_stop, delegate_tree_stop_branches, delegate_tree_watch_branches, delegate_tree_work, delegate_tree_work_covtest, fork, retained_apilog_covtest, retained_output_read, retained_output_size_acc, sandbox_delegate_covtest, sandbox_delegate_covtest2, sandbox_delegate_floor, subagent_manager, subagent_manager_covtest, subagent_policy_program_fuzz, subagents, subagents_branches, subagents_classify_run_end, subagents_cov, subagents_covtest, worktree_porcelain_cache_covtest. Other: delegate_tree_reclaim.go.
- **G3**: dra-5, dra-6, dra-7, dra-8, dra-9, dra-10, dra-11, dra-12, dra-13, dra-18, dt1-11, dt1-13, dt1-15, dt1-16, dt1-24, dt2-11, dt2-14, dt2-15, dt2-20, rr2-16, rr1-15, rr1-16. Tests (54): builtin_agents, delegate_attention_consume_on_present, delegate_attention_drive, delegate_close_drain_expiredhook, delegate_close_drain_hookbound, delegate_close_drain_hookrecord, delegate_close_drain_incompletehook, delegate_close_drain_incompletehookbound, delegate_close_drain_warning, delegate_delivery, delegate_delivery_branches, delegate_freshness_delegation_gate, delegate_freshness_request_bound, delegate_freshness_revision, delegate_freshness_revision_join, delegate_intent_channel, delegate_legacy_state_covtest, delegate_mcp_project_env, delegate_no_user_skills, delegate_probe_single_flight, delegate_report_size, delegate_resource_create, delegate_resource_retention_stop, delegate_resource_runtime, delegate_resource_supervision, delegate_resource_supervision_stall_report, delegate_resource_tools, delegate_resource_watch, delegate_root_unknown, delegate_send_deferred_head, delegate_shell_repair_covtest, delegate_skill_append_projection, delegate_startup_plan, delegate_tool_ceiling_workspace, delegate_tool_round_ack_retry, delegate_tree_finish, delegate_tree_reclaim, delegate_tree_restore, delegate_tree_retirement, delegate_tree_start, delegate_tree_stop, delegate_tree_watch_covtest2, job_watch, oneshot_ceremony, plugin_agents_integration, sandbox_delegate, sandbox_delegate_create, sandbox_delegate_degrade, sandbox_delegate_role_floor, session_client_mutation_persist_covtest, subagent_intent_report, subagent_owned_job_drain, subagent_start_hook, subagent_teardown_unix.
- **G4**: jw1-5, jw1-6, jw1-7, jw1-10, jw1-11, jw1-12, jw1-14, jw1-17, jw1-18, jw2-11, jw2-14, jw2-17, exec-4, exec-5, exec-7, goal-22. Tests (42): cov_s1_job_log_helpers, delegate_tree_retirement, job_delegate_covtest, job_delegate_resolve, job_notify, job_stop_live_watches, job_watch_branches, job_watch_config, job_watch_cov, job_watch_covtest2, job_watch_hub, job_watch_hub_affordances, job_watch_hub_outage, job_watch_hub_roster, job_watch_hub_roster_rebind, job_watch_hub_testhelpers, job_watch_hub_transient, jobs, jobs_activity_incremental_fold, jobs_activity_past, jobs_cov, jobs_covtest2, jobs_panel, jobs_panel_covtest, jobs_panel_covtest2, jobs_panel_owner_authoritative, jobs_panel_page, jobs_pure_covtest, session_activity, session_activity_delegate_wait, session_activity_partial, session_activity_warm_counts, session_tools_covtest, session_tools_covtest2, session_tools_jobs_cov, session_tools_jobs_covtest2, session_tools_jobs_watch, transcript_render, transcript_render_covtest, watch_projection_lock_scope, watch_pure_covtest, watch_status_projection. Other: watch_projection.go.
- **G5**: rest-1, rest-2, rest-3, rest-4, rest-16, jw2-4, jw2-5, jw2-6, jw2-8, jw2-16, jw2-23, rr2-9. Tests (14): s4cov_transcript_read, session_tools_transcript_artifact_read, session_tools_transcript_branches, session_tools_transcript_covtest2, session_tools_transcript_job_read, session_tools_transcript_neutral_options, session_tools_transcript_null_args, transcript, transcript_lookup, transcript_lookup_covtest, transcript_range_user, transcript_render, transcript_render_job, transcript_tools. Other: session_tools_find.go.
- **G6**: exec-8, exec-9, exec-11, exec-13, exec-14, exec-18, exec-19, exec-22, rest-11, rest-12, rest-13, rest-15, rest-18, rest-20, rr2-13, rr1-11, sr1-21. Tests (41): codemode_transparent_results, cov_intg_hooks, integration_smoke, internal/tool/repair/explain_oneof_review, session_codemode_nested, session_tool_repair, session_tool_repair_integration, session_tool_repair_issue621, session_tool_repair_nested_oneof, session_tool_repair_oneof_multimatch, session_tools, session_tools_ask_covtest, session_tools_codemode, session_tools_codemode_nodefs, session_tools_file_media, session_tools_file_state, session_tools_goal, session_tools_hub_delegate_schema, session_tools_hub_numbers, session_tools_hub_question, session_tools_hub_read_contract, session_tools_hub_reads, session_tools_hub_schema, session_tools_jobs, session_tools_jobs_labels, session_tools_jobs_lifecycle_fuzz, session_tools_jobs_list, session_tools_jobs_timer, session_tools_jobs_watch, session_tools_notes, session_tools_output_images, session_tools_read_file_vision_schema, session_tools_shell, session_tools_shell_program_fuzz, session_tools_task, session_tools_transcript_persistence, subagents, task_store, testkit, tool_mode, wait_shaped. Other: internal/codemode/pool.go.
- **G7**: caa1-2, caa1-5, caa1-6, caa1-7, caa1-8, caa1-9, caa1-10, caa1-11, caa1-14, caa1-15, caa1-16, caa1-17, caa1-18. Tests (20): session_ask, session_ask_durable_admission, session_ask_fence_empty_set, session_ask_fence_journal, session_ask_interrupt_boundary, session_ask_turn_admission, session_attention, session_attention_branches, session_attention_cov, session_attention_fold_cursor, session_attention_livelock, session_attention_paused, session_attention_rearm_entries, session_client_mutation_fence_carry, session_client_mutation_fence_receipt, session_client_mutation_handlers, session_client_mutation_input, session_client_mutation_queue, session_client_mutation_queue_branches, session_environment_rollback_regression. Other: appwire/types_turn.go.
- **G8**: caa2-4, caa2-5, caa2-7, caa2-8, caa2-11, caa2-12, caa2-13, caa2-14, caa2-15, caa2-16, caa2-18, caa2-19, caa2-21, caa2-25. Tests (27): session_client_mutation, session_client_mutation_require_idle, session_communicate, session_communicate_atomic, session_communicate_await_answer, session_communicate_issue627, session_communicate_issue831, session_communicate_quiet_yield, session_control_is_session_scoped, session_drain_as_steer_turn_boundary, session_escalation, session_escalation_e2e, session_escalation_exec, session_escalation_invariants, session_escalation_record, session_interrupt_scope, session_queue_cancel, session_queue_cov, session_queue_interrupt_claim, session_queue_persist, session_queue_promote, session_quota_wait, session_steering_carrier, session_steering_held, session_steering_source, session_steering_wake_mid_turn, session_stop_and_queued_work.
- **G9**: goal-5, goal-6, goal-7, goal-8, goal-10, goal-11, goal-12, goal-13, goal-14, goal-15, goal-16, goal-18, goal-23, goal-24. Tests (26): session_fail_closed, session_goal, session_goal_ask, session_goal_dependents, session_goal_fix, session_goal_gate, session_goal_handoff, session_goal_par, session_goal_persist, session_goal_progress, session_goal_progress_classifier, session_jobtree_drain, session_jobtree_drain_stall, session_jobtree_drain_stopped_delegate, session_lifecycle, session_recovered_turn_start, session_resume_hooks, session_resume_integrity, session_retirement_admission, session_retirement_evidence, session_retirement_parked_attention, session_retirement_prepare, session_retirement_preservation, session_retirement_scratch_lease, session_start_reinjection, session_stop_and_queued_work.
- **G10**: mem1-2, mem1-7, mem1-8, mem1-10, mem1-14, mem1-15, mem1-16, mem1-17, mem1-18, mem1-19, mem1-21, sr1-22, sr2-15. Tests (18): communicate_preview_cleanup, cov_s2_trivia, session_compaction_retained, session_compaction_withheld_marker, session_dod_definition, session_dod_endturn, session_engine_coverage_fuzz, session_fold_publication, session_frontier_producers, session_memory, session_model, session_model_call_phase8, session_model_call_unhealthy, session_model_request_phases, session_model_switch_images, session_model_switch_queue, session_namer_covtest, session_self_compact.
- **G11**: mem2-1, mem2-6, mem2-7, mem2-8, mem2-9, mem2-10, mem2-11, mem2-12, mem2-13, mem2-15, mem2-16, mem2-18, mem2-19, mem2-20, mem2-21, mem2-25. Tests (40): profile_testhelpers, session_namer_temperature, session_notes, session_notes_adopt_spend, session_notes_adversarial, session_notes_atomic, session_notes_committed, session_notes_controls, session_notes_framing, session_notes_k1, session_notes_l1_retry, session_notes_legacy, session_notes_persisted_read, session_notes_provenance, session_notes_refine, session_notes_roborev4, session_notes_self_echo, session_notes_tombstone, session_openai_continuation_phase0a, session_openai_continuation_phase10, session_openai_continuation_phase4d, session_openai_continuation_phase5b, session_openai_continuation_phase9, session_openai_malformed_tool_call, session_prefix_replay_http, session_singlecall, session_skill_activation, session_skill_compaction_publication, session_skill_compaction_restore, session_skill_delivery, session_skill_reconcile, session_skill_reload, session_skills, session_slash_command, session_tools_hub_provider_schema, session_vision_chat_document, session_vision_effort, session_vision_model, session_vision_native, session_vision_try_once. Other: llm/responses_continuation.go, session_model_call.go, session_notes_mutations.go.
- **G12**: sr1-3, sr1-4, sr1-5, sr1-6, sr1-11, sr1-15, sr1-16, sr1-17, sr1-18, sr1-23, sr2-8, sr2-9, sr2-10, sr2-11, sr2-12, sr2-13, sr2-16, sr2-17, sr2-18, sr2-19, sr2-20, rr2-8, rr2-10, rr2-11, rr2-12, rr2-17, rr1-6, rr1-14, rr1-17, rr1-18, rr1-19, cov-10, cov-11, cov-12, cov-13. Tests (95): apilog_read_covtest, apilog_session_attribution, aside_covtest, attachment_persist, context_strategy, cov_intg_mcp, cov_s2_fork, cov_s2_strategy, cov_s3_filetools, cov_s3_misc, cov_s5_agent_small, cov_task_updated, cov_w2watch_clear, cov_w2watch_configure, cov_w2watch_detached, cov_w3init_fork, deferred_schema_batch, deferred_schema_inbox, deferred_schema_partial_quote, deferred_schema_queue, deferred_schema_residency, deferred_schema_version, deferred_tools, events_queue_covtest, final_fix_warning, fork_at, hook_field_corrections, image_persist, nil_guards_covtest, notification, post_tool_batch_hook, provider_idle_config, provider_instance_1b_integration, provider_instance_integration, responses_continuation_eligibility, round_timings, salvage, salvage_covtest, sandbox_delegate_live, session_apps_skill_leak, session_budget, session_config, session_conversation_interrupted, session_conversation_lifecycle, session_conversation_provenance, session_conversation_restore, session_conversation_storage, session_document_rejection, session_dod_definition, session_early_compact, session_effort_clamp, session_effort_default, session_empty_response, session_environment_restore, session_environment_rollback_regression, session_execution_resume, session_fallback, session_fallback_effort, session_fold_publication, session_guide_disclosures, session_hook_turn, session_init_registry, session_last_message, session_lossless_events, session_origin, session_orphaned_tool_repair, session_parity, session_pending_user_input, session_perf, session_replay_provenance, session_resolve_profile, session_root_bare_text_fallback, session_round_events, session_running_turn_release, session_set_model, session_set_model_alternatives, session_set_model_covtest, session_set_model_live_roster, session_state, session_steer_always_lands, session_subagent_bare_text_fallback, session_surface_behavior, session_task_effort, session_tools_jobs_covtest2, session_turn_boundary, session_turn_ended, session_voice_presentation, session_workmillis, snapshot, task4_token_budget, testkit, tool_output_fold, tree_counter, tree_counter_covtest, use_skill_doc. Other: attachment_persist.go, internal/agenttest/agenttest.go.

**H1. Shared kit.** 2 PRs, -665. sr1-12, sr1-13, sr1-14, sr2-14, sr2-23, rr1-20, rr1-21, rr1-22, goal-25, mem1-23. Move the helpers above and delete the clones. Land the move before the G folds that adopt the helper; convert the leftovers after them. Removes no tests.
- Tests (54): apilog_session_attribution, builtin_skills, codemode_agents, communicate_test_helpers, deferred_tools, delegate_disposal_hint, delegate_inline, delegate_resource_create, file_attachments, final_fix_warning, integration_smoke, job_watch, notification, oneshot_ceremony, provider_image_cap_recovery, sandbox_delegate_live, session_assistant_persistence, session_attention, session_budget, session_codemode_nested, session_config, session_conversation_provenance, session_deferred_door, session_document_rejection, session_dod_definition, session_drain_as_steer_turn_boundary, session_empty_response, session_env_swap, session_envctx, session_envctx_compaction_write_error, session_environment_rollback_regression, session_fallback, session_fold_publication, session_goal_handoff, session_invalid_image, session_jobtree_drain_stall, session_lossless_events, session_model, session_openai_continuation_phase4d, session_parity, session_persistence_init_fuzz, session_prompt_warning_lock, session_recorded_hook, session_resume_hooks, session_resume_turn_program_fuzz, session_rollover_guard, session_skill_activation, session_slash_command, session_tools_worktree_create, session_transcript_warning_ordering, session_turn_boundary, session_workmillis, session_worktree_sweep, testkit. Other: session_init.go.

**I1. Copy oracles.** One PR per family, -788. wt-10, exec-10, rest-19, caa1-12, caa1-13, caa2-22, goal-17, mem2-23, sr1-7, sr1-20, sr2-5, dra-16, dt1-20, dt2-17, jw1-13, cov-15, rr1-23, rr2-5. Do it inside the matching G step when that step opens the file.
- Use an existing sentinel, wire code, steering kind or `WarningCode` first. Add a sentinel only where callers must tell refusals apart, as `errWorktreeLocalEnvRequired` already does. Keep checks on refs, paths, sizes and API tokens.
- Proof: swap which refusal fires; the typed check must fail.
- Tests (120): apilog_session_attribution, builtin_agents, codemode_papercuts, codemode_transparent_results, cov_s2_restore, cov_w2conc_processoneinput, cov_w3init_restore, cov_w3init_session, deferred_tools, delegate_delivery_branches, delegate_disposal_hint, delegate_fork_context, delegate_inline, delegate_intent_channel, delegate_lane_branch_disposal, delegate_name_arg, delegate_nudge_attribution, delegate_resource_bootstrap, delegate_resource_create, delegate_resource_retention_stop, delegate_resource_runtime, delegate_resource_supervision, delegate_resource_watch, delegate_runtime_branches, delegate_runtime_covtest4, delegate_schema_diet, delegate_send_caller_rejected, delegate_shared_workspace, delegate_shell_repair_covtest, delegate_starter_disclosure, delegate_task_list, delegate_tree_attention_branches, delegate_tree_reclaim, delegate_tree_restore_branches, delegate_tree_start_branches, delegate_tree_watch_branches, delegate_tree_watch_covtest2, events_queue_covtest, failure_steering, fork_at, hook_warnings, job_notify, job_watch_branches, job_watch_config, job_watch_timer_args, nil_guards_covtest, oneshot_ceremony, profile, read_transcript_description, sandbox_delegate_covtest2, sandbox_delegate_create, sandbox_delegate_floor, session_ask, session_attention_paused, session_capabilities, session_close_warning, session_command_preparation, session_communicate, session_communicate_atomic, session_communicate_endturn_oneshot, session_communicate_issue831, session_config, session_drain_as_steer_turn_boundary, session_env_swap, session_environment_rollback_regression, session_execution, session_fallback, session_fold_publication, session_guide_disclosures, session_instruction_truncation, session_interrupt_scope, session_jobtree_drain_undisposed, session_lifecycle, session_lifecycle_slots_fuzz, session_lifecycle_tail_coverage_fuzz, session_loopdetect_failure, session_namer, session_notes, session_notes_adversarial, session_notes_controls, session_notes_outer_journal, session_notes_refine, session_notification_standdown, session_openai_malformed_tool_call, session_orphaned_tool_repair, session_poisoned_wake_gate, session_queue_cancel, session_queue_promote, session_read_repeat, session_retirement_prepare, session_running_turn_release, session_set_model, session_set_model_alternatives, session_skill_delivery, session_start_reinjection, session_tool_artifacts, session_tool_repair_issue621, session_tools_doctor, session_tools_goal, session_tools_hub_delegate_schema, session_tools_jobs_watch, session_tools_shell, session_tools_task, session_tools_task_load_regression, session_tools_task_placeholder, session_tools_transcript_branches, session_tools_worktree, session_tools_worktree_adopt, session_tools_worktree_branches, session_vision_native, session_worktree_close, session_worktree_relock, settlement_salvage, steering_tool_gate, subagent_model_selection, subagents_covtest, system_prompt, system_prompt_shell_guidance, task_reminders, worktree_scripted_failures. Other: events/payloads.go, jobs.go, sandbox_delegate.go, session_compaction.go, session_init.go, session_lifecycle.go, session_tools_worktree_unlock.go.

### Phase 5: layout and speed

**J1. Moves, renames, splits.** One PR per family, -450. wt-3, wt-18, exec-12, rest-21, caa1-21, goal-9, mem1-1, mem2-5, sr1-19, sr2-22, dra-4, dra-20, dt1-21, dt2-13, jw2-20, cov-14, rr2-21. After the folds. Update testing.md where it names `session_tools_worktree_create_test.go` as the harness home.
- Tests (79): cov_intg_hooks, cov_intg_mcp, cov_s1_job_log_helpers, cov_w2tail_namer, cov_w3init_restore, delegate_attention_head_of_line, delegate_attention_parent_chain, delegate_attention_single_authority, delegate_attention_state, delegate_legacy_state_covtest, delegate_resource_create, delegate_resource_runtime, delegate_resource_supervision, delegate_resource_watch, delegate_runtime_covtest4, delegate_shell_repair_covtest, delegate_tree_attention_branches, delegate_tree_controller, delegate_tree_cov, delegate_tree_finish_branches, delegate_tree_reclaim, delegate_tree_retirement, jobs_panel_unix, provider_instance_1b_integration, recoverable_tool_output_e2e, s4cov_transcript_read, session_ask, session_ask_fence_admission, session_ask_fence_boot, session_ask_fence_legacy, session_attention, session_awaiting, session_client_mutation_cov, session_client_mutation_queue, session_dod_definition, session_dod_endturn, session_envctx, session_envctx_compaction_write_error, session_envctx_restore_compaction, session_envctx_restore_empty, session_environment_restore, session_environment_rollback_regression, session_memory, session_model, session_namer_temperature, session_notes_committed, session_notes_k1, session_notes_l1_retry, session_notes_refine, session_notes_roborev4, session_openai_continuation_phase9, session_poisoned_wake_gate, session_read_repeat, session_recursion, session_retirement_evidence, session_thinking_replay, session_tool_round, session_tooldeps, session_tools_hub_exhausted_stop, session_tools_notes, session_tools_task, session_tools_task_load_regression, session_tools_task_normalize, session_tools_task_placeholder, session_tools_worktree_create, session_tools_worktree_prune, session_tools_worktree_switch, session_worktree_close, session_worktree_orphan, session_worktree_resume, subagent_owned_job_drain, task4_token_budget, task_store, transcript, transcript_only_attention, transcript_only_model_history, transcript_only_render, transcript_render, transcript_tools. Other: docs/developing-evener/testing.md.

**J2. History comments.** No PR of its own, -260. exec-25, caa1-22, caa2-24, goal-26, sr1-24, jw2-21, cov-17, rr1-25.

**K1. `t.Parallel`.** One file per commit, +966 at most, and less after pruning. dra-1, dt1-23, dt2-10, caa1-19, caa2-10, goal-21, sr1-10, sr2-7, mem2-24, jw1-9, wt-20.
- Go in order of measured serial cost: `delegate_resource_supervision` (24.0 s, 78 tests), `delegate_tree_reclaim` (6.9 s, 29), `delegate_resource_worktree` (6.7 s, 14), `transcript_tools` (6.6 s, 61, after jw2-4 removes its `t.Setenv` calls), `delegate_resource_runtime` (6.1 s, 42), `delegate_isolation_close` (5.6 s, 8), `session_quota_wait` (5.4 s, 32), `session_worktree_swap_scratch_unix` (5.4 s, 16).
- Stop when a file no longer moves the prefix. For the rest, add the line or a `Not parallel:` reason when the file is open anyway.
- Proof: repeated race runs in CI per batch. One green run proves nothing here.
- Keep serial: anything reaching `shortenCloseCascadeBudget`, `hermeticInfraEnv`, `setRetirementReleaseFault`, `scanJobJournal` or another package variable. `ParentCloseDoesNotWaitForFailedInlineResult` has a one-second bound; fix that first.

### Needs Jesse

| Question | Effect |
|---|---|
| **Delete the unreachable API-log reader (E1, jw2-1).** I recommend yes. Keep `apiLogSource` and the placeholder for old transcripts, move `apiLogBodyContinuation` and `defaultExpansionBytes`, and update two scenario cards. Extend `TestReadTranscriptPublicSurfaceOmitsLegacyReaderAndPrivateOptions` to `attempt_id` and `body`. Mutation: drop each name from `readTranscriptPublicRejectedParams`. | -2,600, of which about 800 is production |
| **Delete the controller call-site inventory (dt1-3).** It fails on any new call site and gets routine count edits. Ruling Q11 keeps audit tests in general but does not name this one. I recommend deleting it. | -550 |
| **Memory-eval harness (rr1-4).** 3,366 lines serve one opt-in live test. Proposal: tag it `eval`, after ordinary tests cover child sandbox denial, cancellation joins and child boundaries. | -30 now |
| **Live continuation proof (mem2-17).** Keep and document its gate, or delete it. I recommend keeping it. | 0, or -462 |
| **Lifecycle differential harness (dt1-12).** Make it a real fuzz target, or call it a scripted corpus. | small |
| **Should a closed session refuse queue, promote, cancel and drain?** Test wrappers do; the shipped handlers do not. | behavior, not tests |
| **Should `SetModel` accept another provider's ref when no resolver is set?** Decide before sr2-3 pins it. | behavior, not tests |

E1 files: Tests (2): transcript, transcript_lookup. Other: apilog_read.go, session_tools_transcript.go.

F4 members and files: dt1-3, rr1-4, mem2-17. Tests (10): delegate_tree_controller, delegate_tree_controller_platform_darwin, delegate_tree_controller_platform_linux, delegate_tree_controller_platform_other, memory_eval, memory_eval_live, memory_eval_support, session_openai_continuation_phase12_live, session_tools_worktree_create, timingbudget_classes. Other: docs/developing-evener/agentic-testing.md, docs/developing-evener/testing.md, testing-budget.json.

## Leave alone

- The deep behavior suites: crash seams, restore against live state, close ordering, lane locks, retained reads, hub Manager contracts, output images and HTML fork tests.
- Persisted-state and legacy-format rows, including the notes, transcript and delegate-journal ones (ruling Q1).
- Property fuzzers whose input reaches the property: `FuzzWorktreeSessionProgram`, `FuzzDelegateControllerTransitions`, the restore-ordering program and the watch-event fuzzer.
- Real-git tests whose subject is git: lock formats, main-root resolution, `for-each-ref` prefixes, `--force` on a dirty lane. Also the scripted model's own honesty tests.
- The goleak check, `TestSignalStopProgressLockedFull` (it guards a blocked send) and the entry-kind audit.
- Domain-named one-line builders, and small files that hold one real topic. File count alone is no reason to merge.
- Any package split. `package-boundaries-agent.md` shows that extraction moves at most 4% of the test files. If tool-call preparation moves to `agent/internal/tool`, do the rest-12 fold first.

## Counting notes

Double counting removed, per step:

| Step | Lines | Why |
|---|--:|---|
| C1 | 800 | the two helper files are 692 lines; cov-1, rr2-2, exec-2, dt2-3 and jw2-2 claim the same helpers and tests |
| D1 | 40 | cov-5 and jw2-10 both count the nil-seam seed100 cases |
| D5 | 190 | jw2-13 contains exec-20; rest-9 counts one reader again |
| F2 | 20 | rr1-9 and cov-16 both remove the !short tags; rr1-2 and rr1-24 both remove the PLUGIN_LOADED test |
| F3 | 90 | rr1-5 and cov-2 both delete eval_lifecycle_program_fuzz_test.go (93 lines) |
| G2 | 260 | cov-6 and rr2-15 are the same file (110); dt1-6/7/8 and dt2-2/5/9 count some guard tests twice |
| G3 | 130 | dra-10, dt1-15 and dt2-15 list the same reopen sites; dt2-11 and dt2-14 share drain lines |
| G4 | 60 | exec-4, exec-5 and exec-7 share session_tools_jobs files |
| G5 | 150 | jw2-1 removes API-log rows that rest-1, rest-3 and rest-4 also count; jw2-4 and jw2-5 share the project-name cluster |
| G6 | 100 | exec-8 counts call sites that exec-7, exec-9 and exec-11 delete |
| G7 | 50 | caa1-11 counts setup inside tests that caa1-7 and caa1-8 fold |
| G8 | 80 | caa2-13 counts literals that caa2-7 and caa2-8 remove |
| G11 | 20 | mem2-20 counts loads inside tests that mem2-18 and mem2-19 fold |
| G12 | 40 | sr2-11 and sr2-12 both touch session_perf_test.go; rr2-17 and sr2-12 share it too |
| H1 | 410 | sr1-12, sr2-14 and rr1-21 count one set of 168 loops (150); sr1-14, sr2-23, mem1-23 and rr1-22 repeat savings claimed by folds (260) |
| I1 | 40 | 29 of the wt-10 checks leave with wt-1 |
| J2 | 240 | about half the comment lines sit in tests other steps delete |

These cross-cutting findings describe the same lines, so do not add them again: x-oracles-1 (C1); x-fuzz-and-programs-3 to -8 (D1 to D5, agent part); x-layout-naming-1, -5, -6, -8, -9 (G and J); x-go-test-kits-2, -6, -8, -10 (H1 and the folds); x-determinism-17 (K1); x-never-run-12 (dra-17). x-determinism-2, -5 and -10 are additional work, apart from the drain, memory and retirement waits already in dt2-11, mem1-13 and B2.

Limits: slice reports sampled some files, listed in each `raw/<slug>.md`. Six top-level tests and three subtest parents failed in the timing run, mostly on deadlines under load; `areas/measured-failures.md` lists some of them undiagnosed. One, `TestRoundTimings_Emitted`, is open as issue 9130.

## Every finding and its step

| Id | Step | Severity | Net | Title |
|---|---|---|--:|---|
| wt-1 | G1 | high | -410 | The errors file is a second, text-only copy of the create/switch/remove behavior tests |
| wt-2 | D3 | high | -1450 | Two worktree fuzz targets are example suites that ignore or barely use their input |
| wt-3 | J1 | medium | -60 | orphan_test.go is 3,404 lines and mixes four topics |
| wt-4 | G1 | medium | -120 | Nine orphan-arm eligibility tests are near-clones |
| wt-5 | G1 | medium | -125 | The lane-spared assertion and send-acknowledge blocks are copied through the orphan file |
| wt-6 | G1 | medium | -130 | Delegate revive and wake tests rebuild a fixture the file already has |
| wt-7 | G1 | medium | -90 | The covtest file holds four unrelated subsystems, including tests of a test-only method |
| wt-8 | G1 | medium | -170 | Fifteen tests cover the single watchesTargeting predicate |
| wt-9 | G1 | low | -160 | Trivial and duplicate helper units in the branches files |
| wt-10 | I1 | medium | -90 | Prose is the oracle for about 109 refusals plus list and warning text |
| wt-11 | G1 | medium | -50 | Seven separate git fault-injection mechanisms, four of them shell shims |
| wt-12 | G1 | medium | -40 | Real git is used where Evener's own decision is the subject |
| wt-13 | G1 | medium | -5 | Stale harness comments steer new tests onto real git |
| wt-14 | B1 | medium | -55 | The close release-budget test waits three seconds serially and can skip itself under load |
| wt-15 | G1 | medium | -110 | Unlock-at-close marker tests are one table written out several times |
| wt-16 | G1 | medium | -200 | Prune sweep 2 and list pagination tests are clones, some cutting many real worktrees |
| wt-17 | G1 | medium | -180 | Two scripted session harnesses and nine copies of the dispatch driver |
| wt-18 | J1 | medium | +0 | The package TestMain and shared worktree harness live inside topical test files |
| wt-19 | F3 | low | -110 | Tests that only test test fixtures |
| wt-20 | K1 | medium | -20 | Worktree tests run serially without a visible process-wide reason |
| wt-21 | G1 | low | -40 | Close-fence scaffolding is rewritten in five tests |
| wt-22 | B2 | low | -30 | Permission-failure tests check the uid instead of probing enforcement |
| wt-23 | A4 | medium | +10 | Adopt's detached-HEAD and invalid-name refusals have no test |
| exec-1 | D1 | medium | -435 | Six seed100 files run code per fuzz input and assert almost nothing |
| exec-2 | C1 | medium | -175 | Tests exercise helpers that exist only in test files |
| exec-3 | C1 | medium | -5 | appendSteeringTurnDurably has no production caller |
| exec-4 | G4 | medium | -140 | Coverage tests restate another test's claims |
| exec-5 | G4 | medium | -60 | jobs_covtest2 is a coverage-named mix of unrelated subjects |
| exec-6 | A2 | low | -65 | Progressive-truncation test cannot detect a wrong drop order |
| exec-7 | G4 | medium | -110 | Five watch tests now prove the same schema rejection under misleading names |
| exec-8 | G6 | medium | -450 | Tool-call, decode and background-shell setup is repeated at every site |
| exec-9 | G6 | medium | -110 | Large-output shell behavior is split over five runs, and one skips itself on regression |
| exec-10 | I1 | medium | +0 | Human-readable copy is used as the oracle |
| exec-11 | G6 | medium | -175 | Task tests repeat phases of larger tables |
| exec-12 | J1 | low | -20 | Task helpers live in topical files |
| exec-13 | G6 | medium | -120 | Scripted code workers are hand-built beside an existing stub |
| exec-14 | G6 | medium | -60 | Shared hook fixture is defined in a cov file due for pruning |
| exec-15 | A2 | low | +10 | Two write-before-read ordering tests rely on a 40 ms window |
| exec-16 | B2 | low | -8 | Short tripwires and elapsed-time checks on real processes |
| exec-17 | B1 | low | +0 | A readdir cap test creates 9,999 real files |
| exec-18 | G6 | low | -60 | Several tests are hundreds of lines and pack many scenarios |
| exec-19 | G6 | low | -60 | shell_test.go mixes topics, repeats cwd cases and carries dead Windows branches |
| exec-20 | D5 | low | -180 | Each fuzz target defines its own byte reader |
| exec-21 | D4 | medium | -100 | Two fuzz targets mostly replay fixed unit tests |
| exec-22 | G6 | low | -75 | PDF page slicing and repeat tracking are proven twice |
| exec-23 | A2 | low | -20 | Temp-directory guard watches for a name nothing creates |
| exec-24 | B2 | low | +15 | Read-only directory test has no privilege check |
| exec-25 | J2 | low | -15 | Stale and doubled test comments |
| rest-1 | G5 | medium | -520 | 31 tests in session_tools_transcript_branches_test.go only read back a literal, constant or type |
| rest-2 | G5 | medium | -300 | Transcript bound and expansion helpers are tested in two files |
| rest-3 | G5 | medium | -320 | Artifact and job read validation is repeated against stronger tables, with the store setup pasted nine times |
| rest-4 | G5 | medium | -400 | session_tools_transcript_branches_test.go needs tables and topical files |
| rest-5 | A2 | medium | +20 | Several tests cannot fail for the reason they claim |
| rest-6 | D4 | medium | -180 | Fuzz targets that ignore their input are unit tests hidden from make test |
| rest-7 | A4 | medium | +45 | Web-fetch fault branches are executed but never asserted |
| rest-8 | D4 | low | -20 | FuzzReadTranscriptRetainedContracts repeats work another target already does |
| rest-9 | D4 | low | -70 | Fuzz helpers are copied between three program files |
| rest-10 | F1 | medium | -280 | session_tools_ask_covtest_test.go duplicates the tool package's NormalizeAskUserArgs tests |
| rest-11 | G6 | low | -75 | prepareToolCall setup is repeated 78 times |
| rest-12 | G6 | medium | -250 | Schema-repair explanation tests are spread over small files, one named for an issue |
| rest-13 | G6 | medium | -65 | Manager read forwarding is tested twice |
| rest-14 | B1 | medium | -70 | The ask-revision number matrix is crossed over five files and about 83 hook processes |
| rest-15 | G6 | low | -60 | Tests build sessions by hand although newSession and newTestSession exist |
| rest-16 | G5 | medium | -95 | The job transcript fixture is rebuilt inline in a dozen or more tests |
| rest-17 | B1 | medium | -50 | Doctor tool tests build full sessions and run serially without needing to |
| rest-18 | G6 | low | -100 | Six read_file vision schema tests are one table |
| rest-19 | I1 | low | -15 | Human-readable text is used as the oracle against the testing guide |
| rest-20 | G6 | low | -220 | Repeated bodies in goal, repair_integration, delegate schema and structured tests |
| rest-21 | J1 | low | -10 | Misplaced delegate tests, leftover debugging output and a misleading failure message |
| caa1-1 | A3 | medium | -90 | Five tests cannot fail for the reason they state |
| caa1-2 | G7 | medium | -245 | Three fence tests characterize a design that has since landed |
| caa1-3 | A4 | medium | -190 | Fold 17 cloned snapshot-validator tests that match error text into one table |
| caa1-4 | A4 | medium | +45 | Snapshot validator has three rejection branches with no test |
| caa1-5 | G7 | medium | -430 | session_client_mutation_queue_branches_test.go tests private helpers one by one |
| caa1-6 | G7 | medium | -190 | session_attention_cov_test.go repeats session_attention_branches_test.go |
| caa1-7 | G7 | medium | -250 | Steering-carrier failure matrix is tested twice, once for the tag and once for restore |
| caa1-8 | G7 | medium | -120 | Three 'LiveState... MatchesRestore' tests never restore |
| caa1-9 | G7 | medium | -140 | Queue tests superseded by the handler and input-shape tables |
| caa1-10 | G7 | medium | -95 | A restored-boundary test documents that it does not test its name |
| caa1-11 | G7 | medium | -170 | Ask setup and restore are inlined beside the helpers that do them |
| caa1-12 | I1 | medium | -95 | Ask validation, compact refusal and pause tests match copy |
| caa1-13 | I1 | low | +12 | Shorthand equivalence test compares counts and one string |
| caa1-14 | G7 | low | -125 | Small redundant ask and rearm tests |
| caa1-15 | G7 | medium | -220 | Root-attention coverage and prelaunch-stop scenario clones |
| caa1-16 | G7 | medium | -70 | Stop and re-engage boilerplate repeats through the attention-rail tests |
| caa1-17 | G7 | medium | -120 | Transcript seeding and fault filesystems are hand-rolled per test |
| caa1-18 | G7 | low | -30 | Duplicate wire-error and interrupt-fence helpers |
| caa1-19 | K1 | medium | +110 | 113 of 496 tests are serial, most without a stated reason |
| caa1-20 | B2 | medium | +0 | Fixed sleeps and 2-5 second hang ceilings |
| caa1-21 | J1 | medium | +0 | Three oversized multi-topic files, fence fragments and coverage-label names |
| caa1-22 | J2 | low | -80 | Review rounds, issue numbers and spike history in comments |
| caa2-1 | C1 | medium | -130 | Tests pin validation that lives only in test-only Session methods |
| caa2-2 | A3 | medium | -40 | The exactly-once escalation check stops at the first event |
| caa2-3 | A3 | medium | -40 | Five communicate tests cannot fail for the reason they state |
| caa2-4 | G8 | medium | -230 | Single-turn communicate tests are copies of one table |
| caa2-5 | G8 | medium | -190 | Communicate argument repair is split across two issue-numbered files with copied tables |
| caa2-6 | C1 | low | -45 | usesDefaultCommunicateOutputEnvelope(def) has only test callers |
| caa2-7 | G8 | medium | -230 | steering_held repeats neighbors as 'mutation' tests and re-inlines setup |
| caa2-8 | G8 | medium | -240 | client_mutation inlines the running-turn setup and pairs crash cases |
| caa2-9 | C1 | low | -30 | Runtime interface assertions check what the compiler proves |
| caa2-10 | K1 | medium | +60 | quota_wait runs 32 tests serially with no stated reason |
| caa2-11 | G8 | medium | -110 | quota_wait repeats its drive-to-wait setup in about 15 tests |
| caa2-12 | G8 | medium | -85 | drain_as_steer holds a redundant test, a duplicate helper and five topics |
| caa2-13 | G8 | medium | -230 | The steer mutation literal is written 124 times in the agent package |
| caa2-14 | G8 | medium | -150 | await_answer has subset tests and a repeated preamble |
| caa2-15 | G8 | medium | -170 | quiet_yield re-inlines its harness, clones subtests and asserts private phase fields |
| caa2-16 | G8 | medium | -190 | Escalation tests repeat one raise/resolve dance and three sandbox builders |
| caa2-17 | A4 | medium | +5 | Three escalation files run only on Linux while Evener ships on macOS |
| caa2-18 | G8 | medium | -170 | Queue and steering unit tests: a coverage-named file, echo tests and single-entry clones |
| caa2-19 | G8 | low | -90 | queue_persist copies its restart cases, and one test name contradicts its body |
| caa2-20 | A3 | medium | -85 | The headless URL removal test has no concurrent addition |
| caa2-21 | G8 | low | -110 | require_idle keeps the same fixtures and refusals in two tests |
| caa2-22 | I1 | medium | -90 | End-turn warning and refusal tests match copy and skip the existing call helper |
| caa2-23 | D2 | medium | -30 | Two fuzz targets do little fuzzing |
| caa2-24 | J2 | low | -170 | Comments and names carry review rounds, issue ids and CI run history |
| caa2-25 | G8 | low | -28 | steering_carrier tests one released-claim obligation twice |
| goal-1 | D2 | medium | -310 | Coverage-label fuzz file is the only user of 11 production fault points |
| goal-2 | D1 | medium | -20 | Real drain contracts run only under the fuzz build tag |
| goal-3 | A2 | medium | -10 | assertParked sleeps 50 ms and passes if the drain returns late |
| goal-4 | B1 | high | -20 | Two-level real-git preservation fixture is built three times |
| goal-5 | G9 | medium | -120 | Retirement release ceremony is written out nine times |
| goal-6 | G9 | medium | -260 | Retirement evidence tests copy four large setup blocks |
| goal-7 | G9 | medium | -75 | Claim-first refusals should be one table |
| goal-8 | G9 | medium | -135 | Retirement evidence tests that check seams or helpers, and one loose blocker check |
| goal-9 | J1 | medium | -30 | Split session_retirement_evidence_test.go and parallelize its serial tests |
| goal-10 | G9 | medium | -170 | Retirement prepare and admission near-clones |
| goal-11 | G9 | medium | -250 | Goal classifier monoliths and near-clone subtests |
| goal-12 | G9 | medium | -115 | Three no-progress breaker tests differ only in the failing tool |
| goal-13 | G9 | medium | -260 | Goal gate, error blocking, persistence and compaction tested in several files |
| goal-14 | G9 | medium | -180 | Goal session constructors, hold tests and round-named files |
| goal-15 | G9 | medium | -150 | Drain tests keep one-row tables and rewrite existing seeders |
| goal-16 | G9 | medium | -105 | Stopped-delegate drain near-clones and repeated window ladders |
| goal-17 | I1 | medium | -60 | Human-readable copy used as a test oracle |
| goal-18 | G9 | medium | -290 | session_lifecycle_test.go is a grab bag with overlapping tests |
| goal-19 | A2 | medium | -5 | Queue mutex wait is checked with runtime.Gosched |
| goal-20 | B1 | low | -20 | Close-warning tests wait on real budgets |
| goal-21 | K1 | medium | +35 | Serial tests with no visible shared state |
| goal-22 | G4 | low | -100 | Activity test scaffolding repeats |
| goal-23 | G9 | low | -150 | Recovered-turn, stop/queue and fail-closed setup folds |
| goal-24 | G9 | low | -130 | Restore and reinjection setup copied |
| goal-25 | H1 | low | -55 | Twelve request and history text helpers do three jobs |
| goal-26 | J2 | low | -40 | Comments carry issue numbers, review rounds and stale line references |
| mem1-1 | J1 | medium | +0 | Three files exceed the size guide and mix unrelated topics |
| mem1-2 | G10 | medium | -122 | Seven tests cover three limit contracts |
| mem1-3 | A1 | high | -125 | Read-before-write tests are vacuous or match prose |
| mem1-4 | A1 | medium | -24 | TestProcessInput_ToolChoiceIsNeverForced passes if no request is sent |
| mem1-5 | A1 | medium | -15 | Image-orphan switch tests recompute the count instead of reading the marker |
| mem1-6 | B1 | low | +25 | Two fold-window tests wait out a two-second timer on correct code |
| mem1-7 | G10 | medium | -85 | The withheld-fold fixture is pasted five times |
| mem1-8 | G10 | medium | -26 | Two retained-note tests run the same scenario |
| mem1-9 | A1 | medium | +10 | Two memory escape checks point at files that do not exist |
| mem1-10 | G10 | low | +0 | One memory table row runs twice |
| mem1-11 | B1 | low | -8 | Memory subtests rebuild git repositories serially |
| mem1-12 | B1 | medium | +2 | Frontier wire subtests run one after another |
| mem1-13 | B2 | medium | -10 | Three-second tripwires in memory tests |
| mem1-14 | G10 | medium | -85 | The model switch queue file is serial without a reason and repeats its fixture |
| mem1-15 | G10 | medium | -220 | Eight meta-flush tests are one table |
| mem1-16 | G10 | medium | -110 | The in-flight boundary fold family repeats its ground truth |
| mem1-17 | G10 | medium | -430 | Clone groups in the dod definition file fold into tables |
| mem1-18 | G10 | medium | -155 | Subset tests in the dod and model files |
| mem1-19 | G10 | medium | -150 | session_namer_covtest_test.go is a coverage-wave file |
| mem1-20 | D2 | medium | -250 | Two fuzz files are selector-driven unit tests |
| mem1-21 | G10 | medium | -70 | The phase8 file has a sprint name and repeats its fallback-chain setup |
| mem1-22 | F3 | low | -135 | The allocation file tests its own measuring code twice |
| mem1-23 | H1 | medium | -150 | Existing session and event helpers are bypassed |
| mem2-1 | G11 | medium | -170 | Human-note recovery is proved repeatedly across nine files |
| mem2-2 | A1 | medium | -50 | The same-ID concurrency test cannot fail on its ordering claim |
| mem2-3 | A1 | medium | +0 | The final-history snapshot test copies production logic into its body |
| mem2-4 | B2 | low | -22 | A notes test busy-polls goroutine dumps for private frame names |
| mem2-5 | J1 | medium | +0 | File and test names carry review rounds and project phases |
| mem2-6 | G11 | medium | -65 | URL canonicalization is spread over many small loops |
| mem2-7 | G11 | medium | -60 | Notes framing tests overlap the framing table |
| mem2-8 | G11 | medium | -170 | Provenance tests rebuild the same restore fixture four times |
| mem2-9 | G11 | medium | -140 | Notes helpers are copied rather than shared |
| mem2-10 | G11 | medium | -270 | The opaque-skill fixture and two-step adapter are copied across the skill suites |
| mem2-11 | G11 | medium | -110 | Changed-source delivery and reload failure tests are paired clones |
| mem2-12 | G11 | medium | -115 | Reload tests bypass their own receipt helper |
| mem2-13 | G11 | medium | -75 | Skill restore set-up is repeated beside existing restore helpers |
| mem2-14 | C1 | medium | -65 | One test exercises only a test adapter |
| mem2-15 | G11 | medium | -190 | Continuation tests inject a support table equal to the shipped default |
| mem2-16 | G11 | medium | -110 | Six tests hand-write the same scripted Responses server |
| mem2-17 | F4 | medium | +0 | The live continuation proof has an undocumented gate |
| mem2-18 | G11 | medium | -250 | The native-vision matrix is written as separate functions |
| mem2-19 | G11 | medium | -150 | Smaller vision suites repeat native coverage and servers |
| mem2-20 | G11 | medium | -100 | Offline registry loading is copied at 13 sites |
| mem2-21 | G11 | medium | -190 | Older skill and slash tests are covered by the typed journeys |
| mem2-22 | B2 | low | -110 | Namer tests poll and clone |
| mem2-23 | I1 | medium | -20 | Copy oracles and subtests that return early |
| mem2-24 | K1 | low | +27 | About two dozen tests run serially without process state |
| mem2-25 | G11 | low | -40 | Persisted-read subtests repeat one body eight times |
| sr1-1 | A4 | medium | +110 | Nine session-start and restore failure points are tested only behind the evenerfuzz build tag |
| sr1-2 | D2 | high | -1000 | Five coverage-wave fuzz files replay existing tests, ignore their input or discard results |
| sr1-3 | G12 | medium | -88 | One exact duplicate and one subset test |
| sr1-4 | G12 | medium | -340 | Fallback and effort tests clone one harness |
| sr1-5 | G12 | medium | -190 | Empty-response and bare-text tests repeat one harness nine times |
| sr1-6 | G12 | medium | -280 | session_config_test.go is a 2,056-line grab-bag of 49 tests |
| sr1-7 | I1 | medium | -20 | Checks match prose, and some negative ones cannot fail after a rewording |
| sr1-8 | B1 | medium | -80 | Manager policy matrices build far more sessions than they need |
| sr1-9 | B1 | medium | -85 | Two close tests always wait out a fixed window on success |
| sr1-10 | K1 | medium | +60 | About 55 tests run serially without a stated reason |
| sr1-11 | G12 | medium | -170 | Each file has its own way to restore a session |
| sr1-12 | H1 | medium | -150 | At least eleven event collectors do the same job |
| sr1-13 | H1 | medium | -120 | About eighteen fault-injecting filesystem wrappers |
| sr1-14 | H1 | low | -50 | Existing kit is bypassed for timeouts and session construction |
| sr1-15 | G12 | medium | -170 | Document-rejection tests copy a 20-line harness eight times |
| sr1-16 | G12 | medium | -90 | Failed-start crash setup is copied five times |
| sr1-17 | G12 | medium | -170 | Guide-disclosure tests repeat one 'fires once' script |
| sr1-18 | G12 | medium | -120 | Conversation provenance is spread over nine files |
| sr1-19 | J1 | low | +0 | Environment-context tests are scattered, and one large file mixes two topics |
| sr1-20 | I1 | medium | -90 | Capability tests pin whole rendered prompts |
| sr1-21 | G6 | low | -150 | Nested-codemode tests hand-encode worker frames |
| sr1-22 | G10 | low | -60 | Fold-publication tests repeat their summary literal and race setup |
| sr1-23 | G12 | low | -180 | Smaller clones in apps, early-compact, hook, command, budget and registry tests |
| sr1-24 | J2 | low | -30 | Comments record history and issue numbers instead of invariants |
| sr2-1 | D2 | medium | -280 | Two registered fuzz targets ignore their input; one replays 93 ordinary tests |
| sr2-2 | A1 | low | +6 | SetModel errors are discarded, so a refused switch can pass |
| sr2-3 | A1 | medium | +4 | The no-resolver cross-provider SetModel test never crosses providers |
| sr2-4 | A1 | medium | -15 | Several oracles cannot fail |
| sr2-5 | I1 | medium | +10 | Assertions on production sentences, some of which pass forever once the copy changes |
| sr2-6 | B2 | low | -5 | Fixed sleeps and a full-length negative window |
| sr2-7 | K1 | medium | +48 | About 48 tests run serially with no visible reason |
| sr2-8 | G12 | medium | -140 | ExpandHistory replay tests are one table written 17 times |
| sr2-9 | G12 | low | -70 | A 429-line model migration test sits in the replay file |
| sr2-10 | G12 | medium | -250 | SetModel tests are spread over ten files with repeated cases and fixtures |
| sr2-11 | G12 | medium | -150 | web_search tool absence is tested seven times in this slice |
| sr2-12 | G12 | medium | -150 | session_perf_test.go is seven topics under a misleading name |
| sr2-13 | G12 | medium | -260 | The bare-text fallback files paste their harness instead of sharing it |
| sr2-14 | H1 | medium | -100 | At least a dozen ways to collect session events |
| sr2-15 | G10 | medium | -120 | The blocked-fold fixture is pasted five times |
| sr2-16 | G12 | medium | -150 | Work-time and restore-seed tests overlap |
| sr2-17 | G12 | medium | -190 | Provider parity tests repeat response literals and overlapping scenarios |
| sr2-18 | G12 | medium | -190 | Stand-down and wake tests hand-seed what an existing harness does |
| sr2-19 | G12 | medium | -230 | Small clone groups to fold into tables or one helper |
| sr2-20 | G12 | low | -90 | Voice presentation tests repeat the evidence decoder and setup loops |
| sr2-21 | F3 | low | -180 | Tests of fakes, and a cleanup hook that never runs |
| sr2-22 | J1 | low | -60 | Tests filed under the wrong topic, with history in comments |
| sr2-23 | H1 | low | -80 | Hand-rolled timeouts beside existing helpers |
| sr2-24 | A1 | low | -15 | Two otherwise healthy fuzz files overstate or re-implement what they check |
| dra-1 | K1 | high | +286 | About 295 serial tests reach no process-wide state and should be t.Parallel |
| dra-2 | A2 | medium | -25 | Auto-nudge suppression subtests for steer and cancellation cannot fail for the reason they name |
| dra-3 | F3 | medium | -880 | Twelve tests in two files (839 lines) test the test harness's own timeout diagnostics |
| dra-4 | J1 | medium | +40 | delegate_resource_supervision_test.go is 6,229 lines, mixes eight or more topics and owns fixtures used by 23 files |
| dra-5 | G3 | medium | -540 | delegate_delivery_branches_test.go is a coverage-wave file under a behavioral name |
| dra-6 | G3 | medium | -130 | Warmed-child setup repeated in more than 20 tests |
| dra-7 | G3 | medium | -140 | Blocked-provider start, steer, job_stop and restart prologues copied although harnesses exist |
| dra-8 | G3 | medium | -180 | Cleanup tests copy the terminal-packet lookup, a fake owned shell and a 127-line scenario |
| dra-9 | G3 | medium | -70 | Watch restart-and-bootstrap block copied four times |
| dra-10 | G3 | medium | -160 | Controller reopen written by hand beside two near-identical helpers |
| dra-11 | G3 | medium | -215 | Same-script tests that should be tables or single tests |
| dra-12 | G3 | low | -50 | Two quiet-watchdog tests are contained in stronger neighbours |
| dra-13 | G3 | medium | -250 | Close-drain topic scattered over 11 files with a hook fixture copied five times |
| dra-14 | A2 | medium | +5 | Tests whose names promise more than they assert |
| dra-15 | B2 | medium | +15 | Fixed sleeps stand in for 'the wait has started' |
| dra-16 | I1 | medium | -25 | Human-readable error and footer text used as the oracle |
| dra-17 | F3 | medium | -245 | Nine deterministic tests sit behind the eval build tag and are never executed |
| dra-18 | G3 | low | -30 | Unrelated scenarios bundled in one test, and a duplicated terminal-metadata fixture |
| dra-19 | B1 | low | +0 | One test always waits a full second on the passing path |
| dra-20 | J1 | low | -30 | Plan-stage 'task6' names and one-topic tests spread over tiny or wrong-package files |
| dt1-1 | A2 | medium | -50 | Six admitLeaseLocked tests cannot fail |
| dt1-2 | A2 | medium | -15 | Other tests pass without the behavior they name |
| dt1-3 | F4 | medium | -550 | The controller call-site inventory is a change detector |
| dt1-4 | G2 | medium | -24 | Seven tests run twice through wrapper tests |
| dt1-5 | G2 | medium | -400 | Shell repair tests repeat hand-written journals and near-identical cases |
| dt1-6 | G2 | medium | -1000 | One test function per branch where a table belongs, with an untested releasing branch |
| dt1-7 | G2 | medium | -200 | Coverage files repeat tests that already exist |
| dt1-8 | G2 | medium | -180 | Many tests only cover nil receivers and empty arguments |
| dt1-9 | C1 | medium | -45 | Six production functions are called only by tests |
| dt1-10 | G2 | low | -110 | Two tool-ceiling tests have identical inputs and three guards are tautologies |
| dt1-11 | G3 | medium | -130 | MCP freshness setup is copied across eight files |
| dt1-12 | D4 | medium | -60 | The lifecycle differential harness is fuzz-shaped but never fuzzed |
| dt1-13 | G3 | medium | -160 | Idle-release session fixture is copied four times and one test is covered by another |
| dt1-14 | G2 | medium | -150 | Settlement and finish tests overlap |
| dt1-15 | G3 | low | -65 | Three helpers reopen a controller, plus inline copies |
| dt1-16 | G3 | medium | -80 | The 'first result deferred behind a send' setup exists three times |
| dt1-17 | G2 | low | -85 | The delegate name is checked one step at a time |
| dt1-18 | G2 | low | -10 | Tests compare against copies of replaced production code |
| dt1-19 | D4 | low | -35 | A fuzz target that reads one bit, and a test of a fuzz helper |
| dt1-20 | I1 | medium | +30 | Assertions on error text and user-facing wording |
| dt1-21 | J1 | medium | -60 | Coverage-labeled files, scattered topics and shared helpers in topical files |
| dt1-22 | B1 | medium | -50 | Close-race harness is copied and some tests wait in real time |
| dt1-23 | K1 | medium | +130 | About a third of the tests are serial, mostly with no stated reason |
| dt1-24 | G3 | medium | -90 | Restore, worktree MCP and skill-append setup is repeated |
| dt1-25 | G2 | low | -55 | Lane handoff refusals repeat one shape |
| dt2-1 | C1 | medium | -85 | Start-input admission tests exercise a failure batch that production never builds |
| dt2-2 | G2 | medium | -370 | Subagent policy helpers are tested up to four times |
| dt2-3 | C1 | medium | -160 | Tests cover functions that exist only in test code |
| dt2-4 | C1 | medium | -45 | SubagentStart hook tests launch second runs through a copy of a deleted production method |
| dt2-5 | G2 | medium | -420 | Controller predicates are tested one row per function instead of in tables |
| dt2-6 | G2 | medium | -170 | Steer and work coverage files repeat behavior tests with weaker checks |
| dt2-7 | G2 | medium | -130 | Retained output option validation is tested twice, and the better oracle is in the duplicate |
| dt2-8 | G2 | medium | -130 | Run classification keeps a second oracle for a finished refactor |
| dt2-9 | G2 | low | -160 | Tests that cannot fail or only restate a constant |
| dt2-10 | K1 | medium | +155 | 179 of 583 tests lack t.Parallel, nearly all with no stated reason |
| dt2-11 | G3 | medium | -190 | Fixed 30-second guards and private wait helpers where a shared wait exists |
| dt2-12 | B2 | medium | -15 | Two tests use a fixed sleep to let real time pass |
| dt2-13 | J1 | medium | -120 | The owned-job drain test file is over the 2,500-line cap |
| dt2-14 | G3 | medium | -120 | Drain and intent tests rebuild session setup and child lookup by hand |
| dt2-15 | G3 | medium | -140 | Reopening the delegate store has three helpers and nine inline copies |
| dt2-16 | G2 | low | -65 | Three stop and steer scenarios are subsets of others |
| dt2-17 | I1 | medium | -35 | Tests match error message text |
| dt2-18 | G2 | low | -110 | Useful tests sit in coverage-named files away from their topic |
| dt2-19 | G2 | low | -50 | Fork tests repeat parent-metadata edits and malformed-record cases |
| dt2-20 | G3 | low | -40 | Child scratch setup and lease checks repeat across the teardown tests |
| jw1-1 | B1 | high | -10 | Two activity tests build about 2,000 sessions each and dominate the serial phase |
| jw1-2 | D4 | medium | -300 | Deterministic behavior tests sit behind the evenerfuzz tag, so make test never runs them |
| jw1-3 | D1 | medium | -20 | FuzzCovJobShellSeed100 re-runs 18 ordinary tests, and the error-recovery fuzzer replays a fixed coverage script on every input |
| jw1-4 | A2 | high | -180 | Coverage tests that cannot fail, with stale production line numbers in comments |
| jw1-5 | G4 | medium | -230 | Hub-watch tests have no shared fixture |
| jw1-6 | G4 | medium | -120 | Roster tests repeat registration, delivery and settle steps |
| jw1-7 | G4 | medium | -220 | Activity page walks are hand-written nine times |
| jw1-8 | B1 | medium | -10 | Four tests wait on real time |
| jw1-9 | K1 | medium | +75 | About 80 serial tests state no reason for being serial |
| jw1-10 | G4 | medium | -140 | Ten watch-clear tests differ only in topology, actor and verdict |
| jw1-11 | G4 | medium | -600 | Coverage-wave watch and delegate files need the Q2 pruning |
| jw1-12 | G4 | medium | -180 | Watch argument validation is tested at two levels |
| jw1-13 | I1 | medium | -60 | Tests match error and notification wording |
| jw1-14 | G4 | medium | -200 | The incremental fold test file is oversized, repeats its setup and carries review labels |
| jw1-15 | A2 | low | +0 | The paging-epoch test never checks the epoch |
| jw1-16 | A2 | medium | -75 | Transcript lookup coverage tests accept any error |
| jw1-17 | G4 | medium | -110 | The job-log helper has a coverage label, and job-started events are built by hand |
| jw1-18 | G4 | low | -100 | Smaller duplicates in hub completion and notification tests |
| jw2-1 | E1 | high | -2600 | Unreachable API-log transcript reader is kept alive by tests |
| jw2-2 | C1 | medium | -300 | Tests assert on functions that exist only in test files |
| jw2-3 | C2 | medium | -100 | createShell is a drifted test-only copy of the production shell start path |
| jw2-4 | G5 | medium | -800 | 61 project-name tests hand-build the same buckets, sessions and git repos |
| jw2-5 | G5 | medium | -150 | Exact repeats inside the project-name cluster |
| jw2-6 | G5 | medium | -450 | Lookup tests are cloned per entry point and symlink layout |
| jw2-7 | A2 | medium | -10 | Lookup assertions that cannot fail, and names that state the opposite |
| jw2-8 | G5 | medium | -180 | transcript_lookup_covtest_test.go mostly repeats the lookup file |
| jw2-9 | F1 | medium | -560 | Transcript writer tests repeat the agent/transcript package's own tests |
| jw2-10 | D1 | medium | -700 | seed100 scripts discard most results and run on every input of a real fuzz target |
| jw2-11 | G4 | medium | -700 | Eight coverage-labelled jobs, watch and render files repeat the topic files |
| jw2-12 | D4 | medium | -300 | Asserted deterministic scenarios run only in the fuzz lane |
| jw2-13 | D5 | low | -200 | Twenty hand-written byte-cursor readers in package agent |
| jw2-14 | G4 | low | -110 | Watch projection tests compare a function with its own body |
| jw2-15 | C1 | medium | -200 | Production functions and one parameter used only by tests |
| jw2-16 | G5 | low | -80 | Render tests match wording where structured parsers already exist |
| jw2-17 | G4 | medium | -300 | Jobs panel tests rebuild journals by hand and repeat cases |
| jw2-18 | B2 | low | -85 | Near-identical finalize concurrency tests and a wall-clock close bound |
| jw2-19 | B1 | low | -60 | Retirement timer tests repeat setup and wait out fixed absence windows |
| jw2-20 | J1 | low | +0 | Three files over the size guide, and many very small ones |
| jw2-21 | J2 | low | -30 | Review rounds and past behavior recorded in test comments |
| jw2-22 | D4 | low | -112 | Sequence fuzz over a function of three booleans |
| jw2-23 | G5 | low | -80 | Expansion tests repeat one-turn transcript setup and envelope decoding |
| cov-1 | C1 | medium | -380 | Tests exercise helper functions that exist only in _test.go files |
| cov-2 | D5 | medium | -800 | Eight fuzz targets ignore or barely use their input, hiding fixed unit tests from make test |
| cov-3 | D5 | low | -150 | Fuzz programs repeat checks that untagged unit tests already assert |
| cov-4 | D5 | medium | -140 | Production variables exist only so one fuzz program can swap them |
| cov-5 | D1 | medium | -200 | Singular-append fallback in jobManager runs only when a test nils appendEvents |
| cov-6 | G2 | medium | -220 | sandbox_delegate_covtest_test.go repeats the sandbox floor tests |
| cov-7 | A1 | medium | +30 | Six tests have no oracle that would catch the behavior they name |
| cov-8 | D5 | medium | -370 | Finite-domain decision fuzzers duplicate complete untagged tables |
| cov-9 | D5 | medium | -150 | Decision fuzzers with one-way oracles are the only direct tests of their functions |
| cov-10 | G12 | medium | -120 | Fork and aside error tests repeat stronger ones and are spread over five files |
| cov-11 | G12 | medium | -350 | Guard micro-tests use one function per call and should be tables |
| cov-12 | G12 | low | -90 | Small duplicate or empty-value tests with named survivors |
| cov-13 | G12 | low | -120 | Repeated fixtures inside topical groups |
| cov-14 | J1 | medium | -100 | Every file carries a wave or lane label, and shared helpers live in topical files |
| cov-15 | I1 | medium | -20 | 46 assertions compare error wording |
| cov-16 | F2 | low | -12 | The //go:build !short constraint never excludes a file |
| cov-17 | J2 | low | -45 | Comments cite source line numbers, plan tasks and unused imports |
| cov-18 | A2 | low | +8 | FuzzArResultSizeNote computes its expected answer with the code under test |
| rr1-1 | F2 | high | -735 | plugin_real_test.go never runs in CI and depends on a developer's home directory |
| rr1-2 | A1 | high | -120 | TestInitPlugins tests never call initPlugins |
| rr1-3 | A1 | medium | +5 | The inline-budget eviction test never reaches the budget |
| rr1-4 | F4 | medium | -30 | Memory-eval harness tests run in the default suite to support one opt-in live test |
| rr1-5 | F3 | medium | -440 | evalCollector is test-only code with its own test file and fuzz target |
| rr1-6 | G12 | medium | -700 | deferred_tools_test.go has giant tests, pasted setup and six satellite files |
| rr1-7 | F1 | medium | -245 | plugin_agents_test.go duplicates agent/plugin's own tests |
| rr1-8 | F2 | medium | -290 | Two full-plugin fixtures and overlapping load and hook tests |
| rr1-9 | F2 | medium | -70 | Deterministic tests are gated or named as live, and the !short tag does nothing |
| rr1-10 | B1 | medium | +20 | A serial 21.88 s test holds up the agent package |
| rr1-11 | G6 | medium | -300 | Transparent-results tests paste artifact, error and hook setup |
| rr1-12 | B2 | low | +0 | Hook tests shell out to python3 |
| rr1-13 | F3 | medium | -550 | Tests that guard other tests' source or test-only helpers |
| rr1-14 | G12 | medium | -130 | Goal-interleave notification tests clone one script, and one repeats another |
| rr1-15 | G3 | medium | -270 | Spawn-and-capture setup is repeated for single assertions |
| rr1-16 | G3 | medium | -220 | One-shot delegate resume tests repeat a long fixture |
| rr1-17 | G12 | medium | -90 | Image persistence tests repeat attachment promotion branches |
| rr1-18 | G12 | low | -100 | Token-budget warning tests have pasted setup and a round-label file name |
| rr1-19 | G12 | low | -140 | API-log attribution tests paste logger setup and assertions |
| rr1-20 | H1 | medium | -90 | At least six copies of the tool-result-by-call-id finder |
| rr1-21 | H1 | medium | -130 | Session event collectors have more than a dozen copies |
| rr1-22 | H1 | low | -150 | Tests paste setup the kit already provides |
| rr1-23 | I1 | medium | -140 | Prose and copy oracles |
| rr1-24 | F2 | low | -55 | Constant and JSON-tag readbacks in events_test.go |
| rr1-25 | J2 | low | -90 | Issue numbers and fix history in test comments |
| rr2-1 | F1 | high | -1000 | 40 TaskStore tests in the agent root package re-test agent/task |
| rr2-2 | C1 | medium | -600 | Test files hold about 50 production-shaped methods, and some tests cover only those methods |
| rr2-3 | E2 | medium | -615 | A 400-line schema projection engine supports a schema shape no tool ships |
| rr2-4 | B2 | medium | +10 | Fold tests set model context windows from a hand-measured prompt size |
| rr2-5 | I1 | medium | -120 | Prompt, steering and error wording is used as the oracle |
| rr2-6 | F1 | medium | -650 | profile_test.go and profile_overrides_test.go re-test agent/provider |
| rr2-7 | F1 | low | -85 | task_list effort-enum schema is checked by three tests |
| rr2-8 | G12 | medium | -280 | Two provider-instance integration files cover the same switch and routing behavior |
| rr2-9 | G5 | medium | -140 | Transcript reader tests repeat the same malformed inputs per reader |
| rr2-10 | G12 | low | -170 | Continuation eligibility tests are one table written as 20 functions |
| rr2-11 | G12 | medium | -200 | Token-budget tests repeat a two-provider setup, and the file is named after a plan task |
| rr2-12 | G12 | medium | -250 | Fold tests repeat corpus, config and tool-call literals |
| rr2-13 | G6 | medium | -220 | Task tool tests repeat setup, and two of them cannot fail for their stated reason |
| rr2-14 | F1 | medium | -220 | skills_test.go tests the skill package from agent root |
| rr2-15 | G2 | medium | -110 | Delegate sandbox policy tests exist twice |
| rr2-16 | G3 | low | -80 | Sandbox delegate setup is written out in each file |
| rr2-17 | G12 | low | -60 | Five local fake adapters repeat the shared kit |
| rr2-18 | B2 | low | +0 | The paced re-drive test relies on a fixed 100 ms sleep |
| rr2-19 | F1 | low | -90 | Tests for Windows do not cover any supported platform |
| rr2-20 | F1 | low | -130 | Other tests sit in the wrong package, or repeat a neighbor |
| rr2-21 | J1 | low | +0 | File and test names carry plan, phase and coverage labels |

# Fuzz targets, behavior programs and corpora (cross-cutting)

## Assessment

The real fuzz targets are good. The differential LLM stream targets, patch and path targets, store fault targets and the rapid state machines take real input and check strong properties. The problem is what is filed beside them. Of 546 native targets, 46 discard their input and about 100 have a domain no larger than a few scenario numbers. Six packages keep 495 ordinary tests behind a fuzz entry point, so `make test` and the race lanes never run them. About 1,066 tests that `make test` already runs are called again from fuzz wrappers. Fifteen tests run nowhere in CI, and three of the five mutation proofs for fuzz oracles no longer apply.

### How this was read

- **In full:** the fuzz parts of `make/fuzzing.mk`, `run-fuzz.sh`, `rapid-replay.sh`, `fuzz-oracle-audit.sh`, `docs/developing-evener/fuzzing.md`, `gate-surface-lib.sh`, the appwire registered-coverage files, `lifecycle_covfuzz_test.go`, `fuzz_lf_sequence_test.go`, the diagnostic fuzz files, the small behavior-program registries and the launchconfig registry.
- **In part** (target function, dispatcher, some helpers): the worktree fault program, the seed100 files, about 20 `*_program` files, the persistence fuzzers, the fluency file, the hubcore scenario list, `evener-fuzzcov`.
- **By script only:** most of the other roughly 440 targets. Their bodies were not opened.
- **Not read in full:** `fuzz-triage.sh`, `fuzz-continuous.sh`, `fuzz-drive.sh`, `fuzz-bisect.sh`, `fuzz-mutation-score.sh`.
- No tests, builds or benchmarks were run. CI figures come from existing logs. Net line figures are estimates.

## Inventory

| Item | Count |
|---|---|
| Native `Fuzz*` functions | 546 (296 untagged, 250 behind `evenerfuzz`) |
| Lines in `evenerfuzz`-tagged files | 54,531 |
| `scripts/fuzz/fuzz-targets.txt` rows | 557: 541 native, 10 rapid, 6 test |
| Targets that discard their input | 46, plus 2 that name it and never use it |
| Targets with a byte, bool or scenario-number domain | about 100, including those 46 |
| Scenario functions reachable mainly through a Fuzz target | 495 in 6 packages |
| Calls from fuzz files to ordinary Test functions | 1,135 references, 1,066 distinct tests, 26 real files |
| Tests that run nowhere in CI | 15 |
| Committed corpus | 1,471 files, 89 target directories, about 1.96 MB of content |

By name: `*_program_fuzz_test.go` 54 files, 21,582 lines; `*coverage*fuzz*` 28 files, 5,455; `*exact_fuzz_test.go` 9 files, 2,816; `agent/*seed100*` 17 files, 2,810; `*package_union*` 10 files, 671.

### CI cost

Three `fuzz` jobs on main on 2026-12-24 took 5m28s, 4m44s and 6m16s, so this job is not the long pole. In the log that was read, `make fuzz` took about five minutes and the test bodies reported about 78 seconds in total. The rest is mostly compile, link and process start. The largest bodies were agent (15.5s) and evener-fluency (15.2s, a target that asserts nothing). The removals below pay back mainly in lines, search budget and clarity.

## Findings

### 1. 495 ordinary tests are hidden behind six Fuzz functions (high, never-runs)

| Registry | Scenarios |
|---|---|
| `cmd/evener-hub/internal/hubcore/scenarios_fuzz_test.go:8` | 265 functions, 263 registered |
| `internal/launchconfig/behavior_program_fuzz_test.go:8` | 108 |
| `cmd/evener-hub/internal/appsource/appsource_program_fuzz_test.go:8` | 46 |
| `cmd/evener-hub/internal/fspaths/behavior_program_fuzz_test.go:8`, `app_paths_program_fuzz_test.go:5` | 34 + 6 |
| `cmd/evener-hub/internal/hubedge/behavior_program_fuzz_test.go:8` | 31 |
| `cmd/evener-hub/internal/hostlock/behavior_program_fuzz_test.go:8` | 5 (`hub-lock-proof.yml:38` also runs them) |

The input picks a list index. `make test` and the race lanes run only `^(Test|Example)`, so they skip these. The files are untagged, which makes the omission easy to miss. Fifteen hubcore scenarios have their own Test wrappers; 13 of those are also registered and run twice.

The clearest harm is `fuzzScenarioUpdateMetaConcurrentWithRebuildIsRaceFree` (`hubcore/past_test.go:1917-1966`). Its comment says "This test has no assertions of its own" and that under `go test -race` "the race detector is the failure mode". Its only runner is `make fuzz`, which has no `-race`. It cannot detect a race in CI. Nine hubcore, two appsource and one hostlock scenario use goroutines.

**Fix.** Rename each scenario to `TestX`. Delete the registries, wrappers and rows 217, 219, 338, 459, 460, 462, and the "Fuzz seeds are a registration list" paragraph at `docs/developing-evener/conventions/go-workspace.md:256-263`. Commit c3bcc3e5ae did the same for two command packages. One PR per package. Check name collisions. Expect the new tests to add time to `make test` and possibly to surface races. **Mutation:** remove the lock around the metadata update; the renamed test must fail under `-race`. About -650.

### 2. Fifteen tests run nowhere in CI (high, never-runs)

`FuzzTestSkip` (`internal/devtool/gatesurface/gatesurface.go:22`) drops tests by name on the claim that they "remain under make fuzz". `make fuzz` runs non-Fuzz tests only in invariant, fuzz, appwire, evener-fuzzcov and evener-fuzz-harvest (`make/fuzzing.mk:106-110`). Nine untagged tests fall through:

- `agent/lifecycle_seqfuzz_test.go:1079`, `:1142`; `agent/registry_schemafuzz_test.go:152`; `internal/appserver/router_seqfuzz_test.go:106`
- `llm/providers/anthropic/stream_structured_fuzz_test.go:349`; `llm/providers/google/stream_structured_fuzz_test.go:246` (the manual `run-fuzz.sh` campaign does run these two)
- `llm/providers/difftest/differential_fuzz_test.go:285`; `streamvsnonstream_differential_fuzz_test.go:326`
- `rendezvous/rendezvous_fuzz_test.go:44`

Six more are Test functions in `evenerfuzz` files in modules where the tagged run selects only `^Fuzz`: `agent/delegate_tree_controller_fuzz_test.go:214`, `agent/sandbox/fuzz_resolve_test.go:17`, `agent/transcript_render_fuzz_test.go:261`, `:717`, `agent/transcript_render_lookup_exact_fuzz_test.go:34` (its body is also reached from the target), `cmd/evener/serve_residual_fuzz_test.go:270`.

`fuzzing.md` says the adapter tests "stay in the default suite because they are fast and their coverage is otherwise lost". They do not.

**Fix.** Narrow the skip to the rapid family and `FuzzBuildEnforces`; the other alternatives either hide a deterministic test or match nothing (`TurnPagingEquivalenceSanity`, `LineWindowExtractorsSanity`, `LaunchConfigThreeStateRoundTrip`). Regenerate `scripts/lib/gate-surface-lib.sh`. Move the task-aggregate test to an untagged file. Move the oracle self-tests beside untagged helpers where they compile; delete the fixture test at `fuzz_resolve_test.go:17`. **Mutation:** drop a field from the rendezvous list writer; `TestWriteListRoundTrip` must fail in `make test`. About -20.

### 3. Fuzz wrappers run 1,066 ordinary tests a second time (high, duplicate-tests)

| File | Test functions called |
|---|---|
| `llm/all_tests_replay_fuzz_test.go` | 271 |
| `auth/openai/seed_replay_fuzz_test.go` | 146 |
| `cmd/evener/seed_coverage_fuzz_test.go` | 103 |
| `internal/plugins/package_union_fuzz_test.go` | 96 |
| `agent/session_init_worktree_seed100_fuzz_test.go` | 93 |
| `appwire/registered_coverage_evenerfuzz_test.go` | 77 |
| `agent/session_init_seed100_exact_fuzz_test.go` | 52 |
| `cmdutil/coverage_program_fuzz_test.go` | 36 |
| `cmd/evener-doctor/coverage_fuzz_test.go` | 27, most on each of 4 seeds |
| `agent/diagnostic/package_union_fuzz_test.go` | 25 |
| `cmd/llmcall/coverage_fuzz_test.go` | 24 |
| `cmd/evener/serve_coverage_fuzz_test.go` | 23 |
| `internal/selfupdate/package_union_fuzz_test.go` | 22 |
| `agent/session_engine_coverage_fuzz_test.go` | 21 |
| `internal/plugins/coverage_source_manifest_fuzz_test.go` | 19 |
| `agent/job_shell_seed100_fuzz_test.go` | 18 |
| `llm/stream_generate_coverage_fuzz_test.go` | 15 |
| `internal/binresolve/package_union_fuzz_test.go` | 14 |
| `internal/appprojector/project_fuzz_test.go:176-187` | 12 |
| `agent/session_tools_shell_program_fuzz_test.go` | 11 |
| `cmd/evener-internalcheck/coverage_fuzz_test.go` | 10 |
| `internal/credentials`, `internal/appwiredoc`, `internal/bundled` package unions | 8, 4, 1 |
| `agent/session_tools_jobs_seed100_more_test.go`, `..._range_a_test.go` | 3, 2 |

The coverage floor unions the test and fuzz tracks (`scripts/coverage/coverage-floor.sh:5`), so these calls add nothing to it. They have three costs:

- They hold names of `cov_*` files that the settled ruling says to prune.
- 273 "Not parallel: FuzzRootScenarioReplay" comments keep the llm root tests serial.
- The appwire tests run three times: `make test`, the tagged step at `make/fuzzing.mk:109`, and the sweep seed. The sweep also discards results from `coverFailureBranches`, and it is the only code that replaces eight production function variables: `unmarshalMessageFrame`, `marshalRecordedFrame`, `marshalLaunchConfig`, `unmarshalLaunchConfig`, `marshalModelFallbacks`, `marshalWSMessage`, `readWebSocket`, `decodeFrame`. `pingWebSocket` has a real test user in `ws_transport_test.go`.

**Fix.** Delete the pure replay files and rows. In mixed files remove only the replay list and keep unique checks; the appprojector and shell targets stay. Inline the eight seams. The called tests are the survivors, by the same names, in `make test`. Then restore `t.Parallel` in llm where nothing else blocks it. **Proof:** `scripts/ops/test-inventory.sh` shows no Test lost. About -1,600.

### 4. Forty-six targets discard their input; about 100 have no domain worth searching (high, over-testing)

Each native row gets a 60-second default search (`scripts/fuzz/run-fuzz.sh:37`) and a turn in the continuous rotation. For these, every search after the seeds repeats the same work.

Input-ignoring sites not already removed by finding 3:

- **agent:** `job_watch_seams_fuzz_test.go:13`, `remaining_exact_coverage_fuzz_test.go:14`, `sandbox/contract_harness_fuzz_test.go:12`, `:31`, `session_go_tail_coverage_fuzz_test.go:88`, `session_queue_stream_tail_fuzz_test.go:19`, `session_tool_round_tail_coverage_fuzz_test.go:70`, `session_tools_aux_exact_fuzz_test.go:35`, `session_tools_worktree_seed100_exact_fuzz_test.go:18`, `transcript_read_tools_exact_fuzz_test.go:20`, `session_state_goal_exact_fuzz_test.go:24`, `internal/jobstore/package_union_fuzz_test.go:18`, `internal/sessionlog/package_union_fuzz_test.go:12`, `internal/tool/package_union_fuzz_test.go:20`
- **hub:** `auth_instances_fuzz_test.go:29`, `launch_models_plugins_fuzz_test.go:36`
- **cmd/evener:** `main_coverage:16`, `openai_auth_coverage:19`, `plugincmd_coverage:91`, `run_coverage:24`, `runserve_exact:113`, `serve_residual:556`, `upgrade_seed_coverage:14` (all `_fuzz_test.go`)
- **internal/plugins:** `coverage_atomic_git_fuzz_unix_test.go:22`, `coverage_doctor_gc:33`, `coverage_install:16`, `coverage_marketplaces:15`, `coverage_misc:16`
- **llm:** `client_config_edges:226`, `generate_edges:14`, `stream_retry:10`

Selector-only examples: `cmd/evener-hub/rpc_threads_fuzz_test.go:180`, `thread_data_fuzz_test.go:65`, the six targets in `agent/session_lifecycle_tail_coverage_fuzz_test.go`. A small domain is sometimes right: `FuzzAgentClonesShareNoMutableState` picks a variant for a real aliasing property.

**Fix.** File by file: move cases that assert behavior into named table tests in the topical file, delete cases that assert nothing, and drop the row. Slice reports hold the per-file detail; `agent-session-rest-2` lists nine session-start failure points tested only here, which must move first. **Mutation:** one per moved case. About -3,000, low confidence, because most bodies were not read line by line.

### 5. The seed100 job files and the fluency target execute code without checking it (high, weak-oracle)

| File | Discarded results | Assertions |
|---|---|---|
| `agent/jobs_nested_seed100_more_test.go` | 54 | 18 |
| `agent/jobs_seed100_fuzz_test.go` | 45 | 15 |
| `agent/session_tools_jobs_seed100_range_d_test.go` | 43 | 1 |
| `agent/jobs_seed100_more_test.go` | 35 | 30 |
| `agent/session_tools_jobs_seed100_range_c_test.go` | 23 | 0 |
| `agent/session_tools_jobs_seed100_range_b_test.go` | 15 | 1 |

`range_d:18-70` is a run of `_, _ = watchArgsFromToolArgs(args)`. `tools/tool-fluency/cmd/evener-fluency/coverage_program_fuzz_test.go:62` ignores its input, has 107 lines that discard results, and took nearly all of the 15.2 seconds that package used in `make fuzz`. Its package is excluded from fuzz coverage at `scripts/coverage/fuzzcov-ignore.txt:20`.

**Fix.** Delete the fluency file and row 509 (go-rest reports name the survivors). For seed100, port the asserting blocks, including the drain contracts in `agent/session_jobtree_drain_seed100_more_test.go:14`, to untagged job tests, then delete the files. **Mutation:** break `waitDrainWake` on a store fault; the ported test must fail. About -1,500.

### 6. Several "program" targets are scripted unit tests with a byte in the name (medium, organization)

- `agent/session_tools_worktree_fault_fuzz_test.go:27-81` (1,865 lines) picks `program[0] % 17`; `:1611` uses `program[1]` only in a lane name.
- `agent/execenv/local_operations_program_fuzz_test.go` says the program "only supplies fixture content and a final grep-mode selector; fixed operations below cover the public contract every replay".
- `agent/execenv/process_runtime_program_fuzz_test.go:647` turns the bytes into a base64 token.
- `agent/watch_restore_clear_history_program_fuzz_test.go` makes 8 reader draws in 789 lines and `watch_config_validation_program_fuzz_test.go` makes 2 in 748.

These hold real assertions about failure paths that `make test` never runs. By contrast `agent/session_queue_lifecycle_program_fuzz_test.go` interprets every byte as an operation and should stay.

**Fix.** Convert the first group to named, untagged table tests. Keep a fuzz target only where bytes choose an operation sequence. Start with the worktree file, using the cases listed in the worktree slice report. **Mutation:** skip the unlock rollback after a failed create; the named test must fail. About -900 after porting.

### 7. Constant work runs on every input of real targets (medium, slow)

`agent/job_manager_error_recovery_fuzz_test.go:35` calls `runAgentJobsSeed100(t, p.output)`, which drives the seed100 helpers on each input. `watch_config_validation_program_fuzz_test.go:23` runs `wcvpAssertClosedStoreFailures` each time, `internal/jobstore/jobstore_program_fuzz_test.go:32` runs `jcpWatchErrorPaths`, and `session_queue_lifecycle_program_fuzz_test.go:61-63` runs two fixed exercises before reading a byte. A script flagged 39 targets with input-independent calls; some are only fixtures.

**Fix.** Move each fixed exercise to one Test. Leave the callback with setup, the decoded program and the oracle. **Mutation:** make a closed store accept an append; the new Test must fail. About -100.

### 8. OS-against-memory filesystem fuzzers cannot see store bugs (medium, weak-oracle)

Five targets run the same store code over `afero.OsFs` and `MemMapFs` and compare: `agent/task/store_persistence_fuzz_test.go:46`, `agent/transcript/persistence_fuzz_test.go:47`, `agent/schema/snapshot_persistence_fuzz_test.go:47`, `agent/internal/jobstore/store_persistence_fuzz_test.go:46`, `agent/internal/sessionlog/persistence_fuzz_test.go:43`. A bug in the store affects both sides equally. `cmd/evener-hub/internal/hubcore/persist_fs_fuzz_test.go:50` goes further: its write and remove steps call afero directly (`:80`, `:129`), so much of it tests afero. The six files total 1,348 lines.

**Fix.** Commit bce3228ef2 already replaced this pattern in launchconfig and rendezvous with one filesystem and a model of the last saved value. Where a round-trip or fault target already covers the store (`FuzzTaskStore`, `FuzzTranscriptWriterRoundTrip`, `FuzzSessionLogLoad`, `FuzzStoreFaultTolerance`), add any missing invariant there and delete the differential. Delete hubcore's after confirming the store tests cover the listing it checks. Keep one real-disk rename-over-existing test per package. **Mutation:** make `TaskStore.save` drop the last task; the survivor must fail and the current differential would not. About -900.

### 9. Three of the five oracle mutation proofs have rotted (medium, weak-oracle)

`git apply --check` at the audited commit rejects `anthropic-maxtokens-budget.patch`, `frontmatter-determinism-naive.patch` and `jobstore-terminal-overwrite.patch`. The other two apply. `scripts/fuzz/fuzz-oracle-audit.sh:155` reports `ROT` and exits non-zero, but the tool is manual and nothing surfaced it. The manifest covers 4 targets out of 541 native rows plus the rapid family, so today two targets have a working proof.

The code moved but the guards remain, for example the terminal check at `agent/internal/jobstore/fold.go:396` and the budget check in `llm/providers/anthropic/request.go`.

**Fix.** Re-derive the three patches. Add the seeded mutations from the removal PRs in this audit where the survivor is a fuzz target. Keep the tool, as ruled. About +40.

### 10. `make fuzz` repeats work (medium, slow)

- `make/fuzzing.mk:106` compiles every tagged agent test package and runs none. The later seed replay builds the same packages, and `make lint-evenerfuzz` vets them. It took about 78 seconds in the log, but most of that compile would move to the replay step.
- `:110` runs evener-fuzzcov and evener-fuzz-harvest untagged, exactly as `make test` does.
- The golden step runs `^Test.*Golden$` in appwire untagged, which `make test` runs; `:109` also runs them tagged.

**Fix.** Delete the three steps. A tagged compile failure still fails the replay. Update the target's help text and any gate-surface expectations. About -10.

### 11. Rapid replay starts `go test` 50 times (medium, slow)

`scripts/fuzz/rapid-replay.sh:14-21` loops 10 targets over 5 seeds and calls `go test` for each. The step took 64 to 75 seconds in the log, while bodies took roughly 0.2 to 1.3 seconds.

**Fix.** Group rows by package and pass one `-run` pattern, or build once with `go test -c` and run the binary per seed from the package directory. Keep the five seeds and a failure message that names target and seed. About +5.

### 12. The gap gate accepts a scenario list as fuzz coverage (medium, coverage-gap)

`staticFuzzedPackages` (`cmd/evener-fuzzcov/main.go:122`) credits a package for any registered row. `cmd/evener-hub/internal/appsource` passes only because of `FuzzAppSourceProgram`, which selects a scenario. That package decodes JSON from remote hubs at about 30 sites, including `remote_hub_refs.go:103`, `:237`, `:520-599`, `remote_hub_images.go:251-301`, `remote_hub_subscription.go:1238-1255`, `remote_hub_tool_refs.go:68-170`. No target feeds it arbitrary JSON.

**Fix.** With the appsource conversion, add one target over the reference-rewriting decoders: no panic, unrelated fields preserved, and rewriting is idempotent if the contract says so (check first). `fuzz-gap-check` will demand a row anyway. The other packages in this state (`internal/appwiredoc`, `internal/bundled`, `internal/fuzzroutes`) need an ignore entry with a reason rather than a fake target. **Mutation:** drop one unknown field while rewriting. About +90.

### 13. Two native targets search one lifecycle harness (medium, duplicate-tests)

`agent/lifecycle_covfuzz_test.go:20` (`FuzzLifecycleSeq`, bytes) and `agent/fuzz_lf_sequence_test.go:25-85` (`FuzzLifecycleSequence`, JSON) both call `lifecycleOracleRun`, as does the rapid `TestLifecycleSeqFuzz` (`agent/lifecycle_seqfuzz_test.go:94`). The byte target's comment says it "adds no new oracle". All eight committed corpus files belong to the byte target.

**Fix.** Keep the byte target and the rapid test. Move the JSON target's named seeds, which are readable scenarios, into a table test that calls `lifecycleOracleRun`. Drop row 449. **Mutation:** break one oracle that a named seed targets. About -60.

### 14. Four targets cover one diagnostic classifier (low, duplicate-tests)

Rows 166 to 169: `FuzzClassify` (`agent/diagnostic/diagnostic_test.go:55`) checks for a non-empty result, `FuzzDiagnosticClassification` calls pure functions twice, `FuzzDiagnosticClassificationProgram` selects a row from a 25-row keyword table, and `FuzzPackageUnion` (`package_union_fuzz_test.go:9`) replays 25 tests.

**Fix.** Turn the keyword table into a Test. Add the non-empty check to `FuzzDiagnosticClassification` and delete the other three. **Mutation:** change one keyword's class; the table must fail in `make test`. About -110.

### 15. Whole programs run twice to prove determinism (low, over-testing)

About 20 program targets run the full script twice and compare traces after explicit assertions already checked each value. Examples: `agent/cov_stweb_fuzz_test.go:37`, `:259`, `agent/internal/hooks/runner_program_fuzz_test.go:54`, `agent/job_runtime_recovery_program_fuzz_test.go:53`, `agent/session_queue_lifecycle_program_fuzz_test.go:41`, `agent/session_tools_shell_program_fuzz_test.go:74`. The second run doubles the cost of each input.

**Fix.** Drop the second run where every traced value has an assertion. Where the trace is the only check, turn it into assertions first. Keep the comparison where map order or concurrency could leak into output. About -120.

### 16. Byte readers and persistence helpers are copied (low, duplicate-helpers)

A scan found 36 small cursor types over `[]byte`, 24 or more in agent. `fuzz/schemagen.NewByteSource` exists but 9 test files use it, and its integer draw consumes bytes differently. `requireSamePersistedBytes` is copied four times. `x-go-test-kits` covers readers and filesystem wrappers in detail and notes that some readers wrap around.

**Fix.** Do this last. Findings 4, 6 and 8 remove many hosts and all the parity helpers. If at least ten zero-at-end readers remain, share one. Do not convert a target whose committed corpus would change meaning. About -150.

### 17. 54 corpus files belong to targets that do not exist (low, dead-code)

`agent/testdata/fuzz/FuzzSafz_PrepareSubagentRun` 17, `FuzzLineWindowExtractors` 8, `FuzzDgfzSendDelegateMessage` 5; `server/testdata/fuzz/FuzzAppTurnsFromNotifications` 8; `hubapi/testdata/fuzz/FuzzParseRef` 8; `appwire/testdata/fuzz/FuzzTurnPagingEquivalence` 8. **Fix.** Delete them. Go never reads them. No Go source lines change.

### 18. Fuzz docs and registry comments are out of date (low, docs)

- `docs/developing-evener/fuzzing.md:16` and `:145` say the target list is the `TARGETS` array in `run-fuzz.sh`. It is `scripts/fuzz/fuzz-targets.txt`.
- `scripts/fuzz/fuzz-targets.txt:16` says the runner uses `mapfile`; it uses a read loop.
- `fuzzing.md:322-329` describes the adapter tests wrongly (finding 2).

**Fix.** Correct these with finding 2, and add one sentence to `fuzzing.md`: a target whose input only picks a case belongs in a Test. About +2.

### 19. Sixty converted scenarios report only a number (low, organization)

`TestRegistryProgramScenarios` (`cmd/evener-fuzzregistry/program_fuzz_test.go:36-43`) and `TestHarvestProgramScenarios` name subtests with `strconv.Itoa(i)`, 24 and 36 cases. **Fix.** Rename the scenario functions to Tests, delete the two lists and `test:` rows 382 and 383. `make test` still runs them all. About -90.

## Recommended sequence

1. Narrow the skip list and restore the 15 tests (2, 18).
2. Convert the six scenario registries, one package per PR (1, then 12 with appsource).
3. Delete the replay wrappers (3). Do this before the `cov_*` prune, because the wrappers name those tests.
4. Port and delete the input-ignoring and unchecked files (4, 5), then the scripted programs and constant work (6, 7).
5. Trim `make fuzz` and rapid replay (10, 11).
6. Replace the filesystem differentials (8) and repair the mutation proofs (9).
7. Merge the lifecycle and diagnostic targets (13, 14), then 15, 16, 17 and 19.

Every removal PR deletes its rows from `fuzz-targets.txt` and any matching rows in `fuzzcov-ignore.txt`, `coverage-floors.txt` and `testing-budget.json`. It also carries a test-inventory diff, coverage before and after, and the named mutation. Fuzz-track coverage will fall; the ruling says the floor is not a protected gate.

No product defect was found.

# go-rest-1: tools, auth providers, cmdutil, envvars, root CI tests

Slice: 167 files, 37,572 lines. Counts come from grep over the slice list: about 1,062 `func Test`, 50 `func Fuzz`, 219 `t.Setenv`, 33 `t.Parallel`, 9 `time.Sleep`. No test was run for this report. Line estimates are net change.

## Inventory

| Area | Lines / files | Production lines | State |
|---|---|---|---|
| cmd/evener-dev | 7,673 / 28 | 5,987 | Good shard e2e suite; one test signals a real process group; formatter tests are copy-pasted |
| auth/openai | 5,625 / 28 | 2,382 | Real behavior coverage scattered over 11 cov_ files; many overlapping tests |
| cmd/evener-doctor | 4,747 / 13 | 1,389 | Healthy; repeated fixture scaffolding |
| auth/githubcopilot | 3,011 / 8 | 1,101 | Healthy: scripted server, synctest, cross-process locks |
| cmdutil | 2,437 / 21 | 1,008 | Sound, with one exact duplicate and foldable tables |
| cmd/evener-migrate | 2,058 / 8 | 769 | main_test is strong; the coverage files hold vacuous tests |
| cmd/evener-fuzz-harvest | 1,975 / 10 | 1,763 | Behavior hidden behind numbered scenario tables |
| cmd/llmcall | 1,056 / 5 | 439 | Two generations of the same tests |
| cmd/evener-transcript-v2-upgrade | 1,056 / 4 | 427 | 690 of 1,056 lines mostly restate main_test |
| cmd/evener-fuzzcov, fuzzregistry, cilanes, tomlcheck, go-deps, internalcheck | 3,741 / 19 | - | cilanes is a model table suite; the rest carry coverage-era files |
| Root CI and script tests | 2,537 / 8 | - | Run real scripts and real workflow steps; YAML parsing is written three times |
| envvars, userdirs, buildinfo | 1,143 / 11 | - | Healthy |

### Read depth

- Read in full or nearly: auth/openai (including both fuzz replay files), transcript-v2-upgrade, fuzzcov, llmcall except metadata_fuzz, internalcheck coverage files, ci_cache_save_order, ci_failure_artifacts, ci_dependency_review, buildscripts, disposablehub_recipe, e2eprovidersschema, coverage_covstmt, evener-dev agentshards_coverage/gaps/edges and the dispatcher tests, doctor coverage files.
- Sampled: evener-dev e2e, evener-migrate main_test, doctor main_test, reconstruct and study_runbooks, githubcopilot service and process tests, tomlcheck, fuzz-harvest, fuzzregistry, cilanes plan_test, cmdutil.
- Function list or counts only: evener-dev covstmt, timing*, web*, mergeq, listbuildflags, testredundancy; doctor audit, sessions, turnids, recovery_runbook; githubcopilot storage, tokens, device; envvars; userdirs; buildinfo; go-deps; ci_cache_delete_script.

## Findings

### go-rest-1-1 (high, flaky-risk): a unit test sends SIGTERM to process group 9999

`cmd/evener-dev/agentshards_coverage_test.go:107` calls `in.interrupt(SIGTERM)` and then `in.add(9999)`. `cmd/evener-dev/agentshards.go:374` sends that pgid to `procgroup.Terminate`, which runs `syscall.Kill(-pid, SIGTERM)` and guards only `pid <= 0`. If the user owns a process group numbered 9999 on the host, each run terminates it. testing.md says hazards are banned by construction.

Fix: delete it, plus the two `-1` variants (`agentshards_gaps_test.go:195`, `agentshards_edges_test.go:106`), which the guard makes no-ops. First check that the real-child tests in `agentshards_signals_unix_test.go` cover a group added after the signal. If they do not, add one case there that starts its own child group and adds it after the interrupt. Mutation: drop the Terminate call in `add`. About -35.

### go-rest-1-2 (high, over-testing): fuzz targets that only re-run named unit tests

The fuzz input is a selector byte, or is ignored:

- `auth/openai/seed_replay_fuzz_test.go:11`: 146 name/function rows. Renaming or deleting an openai test requires editing it.
- `cmdutil/coverage_program_fuzz_test.go:116`: 36 rows, selector ignored.
- `cmd/evener-doctor/coverage_fuzz_test.go:5`: 23 tests re-run on each of 4 seeds.
- `cmd/llmcall/coverage_fuzz_test.go:5` and `cmd/evener-internalcheck/coverage_fuzz_test.go:5` (the latter runs the whole-library leak scan on each of 5 seeds).

The floor is the union of the test and fuzz tracks (`scripts/coverage/coverage-floor.sh:5`), so replaying Test functions adds nothing to it. The doctor, llmcall and internalcheck files have no build tag, so a plain `go test ./...` runs those tests again.

Fix: delete the targets and their registry rows (`scripts/fuzz/fuzz-targets.txt` 224, 454, 472, 498, 508). The survivors are the named tests. The fuzz-only column of the report will drop; the union should not. Do this first, because it unblocks every openai rename below. About -350.

### go-rest-1-3 (medium, weak-oracle): fault coverage that discards its results or asserts only under the fuzz tag

`auth/openai/fault_seams_fuzz_test.go:27` has 17 selector cases. Cases 0-4, 6-10 and 16 discard the result under test (`_, _ =`); case 5 checks only the constructor. Cases 11-15 assert real behavior, such as a record corrupted under the refresh lock returning ErrAuthCorrupt, but only in the evenerfuzz build. `cmdutil/coverage_program_fuzz_test.go:18` has the same shape: corrupt and absent credentials.toml are asserted only there, and the second-profile and second-trace errors are discarded.

Fix: move the asserted cases to ordinary tests. Give the discarded cases an error assertion in one table over the existing seams (randomRead, marshalDeviceRequest, callbackListen, authMarshal, authMkdirAll). Keep a small fuzz target for the providers.toml bytes. Do not simply delete the cases: they are what reaches those arms. About -90.

### go-rest-1-4 (medium, duplicate-tests): transcript-v2-upgrade coverage files restate main_test

- `main_gaps_test.go:279` TestReplaceTranscriptRenameBackupError ends in `_ = prepared` and asserts nothing.
- `main_gaps_test.go:39` TestUpgradeRootReplaceTranscriptError tests the success path, as its comment says.
- `main_gaps_test.go:295` is named for an Lstat error and tests an existing backup.
- Success tests at :333, :397, :411, :428, :458 are subsets of `main_test.go:17`, :34 and :86.
- `main_gaps_test.go:350` repeats `main_test.go:136`.
- Missing-root is tested at `main_gaps_test.go:63`, `main_coverage_test.go:60` and :149.

Fix: keep main_test.go. Fold the header and entry rejections (gaps 84-225, coverage 85-141) into one table of body and expected sentinel. Keep the restat, non-regular-file and backup cases. Migration behavior stays covered. Mutations: skip the backup, accept an unknown kind, accept an incomplete final record. About -370.

### go-rest-1-5 (medium, never-runs): evener-migrate tests that never reach what they name

- `main_coverage_test.go:86` TestMigrateRenameFailure always calls t.Skip. The arm is reachable without root: a destination inside the source directory passes Lstat and MkdirAll, then Rename fails.
- `main_coverage_test.go:65` TestMigrateMkdirAllFailure uses a destination below a regular file. `main.go:245` runs Lstat on the destination first and returns there on ENOTDIR, so this repeats :44 and MkdirAll at `main.go:280` is untested. A dangling symlink as the destination's parent reaches it.
- `main_coverage_test.go:117` enters the duplicate-source skip with no source present and asserts only exit 0, so removing the skip leaves it green. Assert the skipped count.
- `main_coverage_test.go:12` and :243 both test an unknown flag.
- `rewrite_gaps_test.go:48` duplicates `rewrite_test.go:174`.

Fix: repair the three misses and delete the two duplicates. All migration behavior stays. About -60.

### go-rest-1-6 (medium, over-testing): 43 hand-built tests for one excerpt formatter

`cmd/evener-dev/agentshards_coverage_test.go:212-1340` holds 43 TestReplaySurveyFailures functions. Each writes a log, calls replayLines and checks substrings. The comment at :1031 says one "intentionally is not a discriminator".

Fix: one table of name, log, block limit and exact expected lines. Keep every log as a row. Exact output is stronger than the substring checks. Fold the envPositiveInt (5), fileHasContent (4), copyFileTo (3) and exitCode (3) tests the same way. TestCachedSurveyPathEmptyGOCACHE at :1355 tests an uncreatable cache directory and needs that name. About -450.

### go-rest-1-7 (medium, duplicate-tests): agent-shards refusals and the dispatcher are tested several times

- `agentshards_gaps_test.go:17` and :77 swap os.Stderr to repeat rows of TestAgentShardsEnvValidation (`agentshards_e2e_test.go:861`). :101 covers the survey-parallel variable, which is missing there; add a row.
- `agentshards_gaps_test.go:156` changes directory and swaps both streams to repeat `agentshards_e2e_test.go:801`. It also covers the default "agent" path through runAgentShards; keep that as an exec row.
- Missing and unknown subcommands are tested at `main_covtest_test.go:8` in process, and against the built binary at `main_test.go:41`, :54 and `agentshards_e2e_test.go:847`. `main_coverage_test.go:9` checks only that usage is non-empty.

Fix: keep the in-process table and one binary test; delete the rest. About -170.

### go-rest-1-8 (medium, slow): the shard runner suite is serial and compares wall time

There are 29 `runShards(` call sites across six files and no t.Parallel in any of them. e2eConfig sets TMPDIR, GOWORK and fixture flags with t.Setenv, which forbids parallel tests. `agentshards_e2e_test.go:373` requires a fast shard to finish below 0.4s, which a loaded host can break. `agentshards_edges_test.go:159` accepts exit code 143 or 0, so it passes when the signal is ignored.

Fix: pass the child environment through shardsConfig so the cases can run in parallel. Compare the fast shard with the slow one, not with a constant. Send the fake signal once a shard is known to be running and require 143. Measure with the timing tools before and after. About +20.

### go-rest-1-9 (medium, duplicate-tests): auth/openai login, device, storage and config tests should be tables

- waitForLoginCompletion: eight functions in `cov_au_login_completion_test.go:17-116` and three subtests at `cov_tt_auth_test.go:238`. "manual cancel then callback success" repeats :63. The parent-context-error case is unique; keep it.
- Device decoding: `device_test.go:82-158`, `cov_au_device_test.go:47-123`, `cov_tt_auth_test.go:80-180` cross two functions with the same failure set.
- Login failures: `cov_au_service_test.go:101-137`, `cov_tt_auth_test.go:203`, :220.
- Storage: `storage_test.go:236` and :245 repeat path checks at :30 and :254; the corrupt-load cases at :127, :143, :185 share one body.
- Authorize URL: `config_test.go:90` and :116 check query parameters that :49 can hold.

Fix: one table per function in the topical file, keeping every distinct input. About -350.

### go-rest-1-10 (medium, duplicate-tests): auth/openai service tests subsumed by stronger ones

| Remove | Survivor |
|---|---|
| `service_test.go:478` RefreshFailureRequiresRelogin | `refresh_rejection_test.go:19`: same stub and assertion, plus status and record bytes |
| `service_test.go:516` TransientRefreshFailure | `refresh_rejection_test.go:57`: same 503 stub, plus no note |
| `service_test.go:268` StatusReflectsStoredOAuthState | `service_test.go:247`, after moving the Email check there |
| `service_test.go:405` ReturnsStoredTokenWhenFresh | `service_test.go:364` StoredAuthWinsOverEnv |

`service_test.go:588` and :694 also build the same blocked-refresh scaffold by hand; refresh_race_test.go already has startBlockedRefresh and seedStaleOAuthRecord. Mutations: make isPermanentRefreshError return false, then true; make Status prefer the environment. About -170.

### go-rest-1-11 (medium, coverage-gap): the refresh refusal decision is never tested against a real response

`auth/openai/service.go:791` decides whether a user must sign in again by searching the error text for invalid_grant and three other tokens. `auth/openai/tokens.go:135` builds that text from the status, the error code and the free-text description. The deterministic tests stub refreshToken with a typed copy of the message (`service_test.go:489`, `refresh_rejection_test.go:33`). If compactTokenError changes its format, those tests stay green while refusals become transient errors.

Fix: one httptest table through the real token client: 400 invalid_grant requires login; 503 with no body does not. Decide what a 5xx whose description mentions one of the tokens should do. Today it would count as permanent; I found no evidence that the issuer sends one. About +45.

### go-rest-1-12 (medium, flaky-risk): auth/openai tests that depend on sleeps and fixed ports

- `device_test.go:462`: a goroutine sleeps 50ms before saving, and the test fails above one second elapsed.
- `cov_tt_auth_test.go:381`: sleeps 30ms and 40ms, discards both SaveAuth errors, and still passes if the watcher never sees the environment record it is named for.
- `cov_au_server_test.go:48`: binds the real default and fallback callback ports and skips when either is busy.

Fix: save the records from the mock token handler, which runs once polling has begun, and count watcher loads before writing the second record. device_test.go:538 already writes during the prompt. Inject the listen function for the fallback order. About -20.

### go-rest-1-13 (medium, weak-oracle): tests match hardcoded error copy

testing.md bans this. Sites opened: `auth/openai/cov_au_storage_test.go:88` (7 phrases), `auth/openai/cov_au_config_test.go:40` (3), `cmdutil/cmdutil_test.go:134`, `cmdutil/cov_rhub_cmdutil_test.go:35`, :42, :81, :233, `cmdutil/api_logging_test.go:120`, `cmdutil/api_logging_gaps_test.go:19`, `cmdutil/load_client_test.go:161`, `cmd/llmcall/coverage_test.go:77`, `cmd/evener-fuzzcov/run_covtest_test.go:20` (a whole stderr line), `cmd/evener-internalcheck/coverage_test.go:68`, :75, `buildscripts_test.go:71` and later refusals.

Fix: match an existing sentinel where there is one. For validation tables, start from a valid record, change one field and require an error; the valid base proves which field caused it. Checks that a path or variable name is reported can stay. Net 0.

### go-rest-1-14 (medium, duplicate-helpers): evener-fuzzcov repeats one repository fixture

`cmd/evener-fuzzcov/main_coverage_test.go:114`, :150, :196, :229, :259 and :285 each write go.mod, a package, a registry and an ignore file by hand. captureStdoutStderr (:88) swaps the process streams although runGapOnlyE takes writers, so two buffers replace it. TestReadIgnoreEmptyImport (:501) tests an empty reason, the same as :488. `run_covtest_test.go:8` repeats :30 with an exact copy match.

Fix: one gapRepo(t, files) helper and one table of registry, ignore, exit code and package named. About -230.

### go-rest-1-15 (medium, duplicate-tests): cmd/llmcall has two generations of the same tests

`coverage_test.go:23` and :94 repeat, with bare `err == nil` checks, cases that `cov_rp_llmcall_test.go` tests by sentinel or output: help :406, unknown flag :413, bad timeout :365, no model :376, bad metadata :217, schema read :230, JSON parse :243, options :299. `main_test.go:249` is a weaker form of :272.

Fix: keep from coverage_test only stdin prompt, empty stdin, client setup failure, cancelled generation (text and object), object tool calls, the system conflict and the profile files, as named tests. The survivor at :272 also checks that the provider is not called. About -130.

### go-rest-1-16 (medium, duplicate-tests): cmdutil duplicates and foldable cases

- `cov_rhub_cmdutil_test.go:119` TestEnsureUserConfigDirs and `userdirs_test.go:9` have the same setup and check the same three directories. Delete the first.
- `cmdutil_test.go:106-169`: seven model-reference tests, plus `cov_rhub_cmdutil_test.go:33` and :40, become two tables. ParseAllowedDecisions (:179-199) becomes one.
- `api_logging_gaps_test.go:27` TestAttachSessionAPILoggerWithWarnings makes a successful call and never reads the warnings buffer. Make a write fail and require output, or delete it.
- `cov_rhub_cmdutil_test.go:193` is mostly covered by `api_logging_test.go:44`.

About -110.

### go-rest-1-17 (medium, duplicate-helpers): evener-doctor repeated scaffolding

- Five "no selector exits 1" tests differ only by subcommand: `main_test.go:213`, :598, :1140, :1259, :1378. One table.
- `study_runbooks_test.go`: the trip and healthy pairs for error-loop, stale-notification, run-timeout-waste and truncation-waste (:192, :217, :334, :356, :369, :392, :438, :460) share one body. Each trip test already includes a healthy session and requires exactly one finding, so the separate healthy tests add little. Table of runbook, writer, severity, category.
- `reconstruct_test.go:481`, :522, :566, :992 repeat open database, corrupt, reconstruct, require error, require no output. One helper.

About -220.

### go-rest-1-18 (medium, duplicate-helpers): three parsers for the same workflow file

`release_workflow_test.go:155` readWorkflow (outside this slice) already parses jobs, steps, permissions and env, and ci_dependency_review and the iOS tests use it. `ci_cache_save_order_test.go:71` and :633 parse again to add the matrix and top-level permissions. `ci_failure_artifacts_test.go:14` defines a third step type. cache-prune's script is also assembled twice, at :378 and :586.

Fix: add the matrix, top-level permissions and any missing step fields to githubActionsWorkflow and move the shared types to one helpers file. Fold the key-filter check at :586 into the listing test at :378: add the "-extra" key to the listing and keep the main-push guard assertion. About -90.

### go-rest-1-19 (low, duplicate-helpers): preflight tests repeat refusal scaffolding

`buildscripts_test.go:226-415` has ten subtests that build a fixture, run the script, require an error and match words in its output. The web and API variants also have separate run helpers and shared-install fixtures (:21, :34, :126, :137). Fold the refusal cases into a table of setup function and exit result, and share one runner that takes the script and variable. Keep the symlink-preservation checks. About -110.

### go-rest-1-20 (medium, organization): 41 files carry coverage labels

AGENTS.md says no test file carries a coverage label. These 41 files hold 7,596 lines. Six cite source line numbers in comments, which go stale as the source moves (agentshards_edges, migrate_coverage, rewrite_gaps, raw_gaps, api_logging_gaps, shardplan_gaps). Fold each into its topical file after the deletions above, and rename the rest by subject. Net about -100 in headers and stale comments.

- `cmd/evener-dev/agentshards_coverage_test.go`
- `cmd/evener-fuzzcov/main_coverage_test.go`
- `cmd/evener-fuzz-harvest/coverage_test.go`
- `cmd/evener-transcript-v2-upgrade/main_gaps_test.go`
- `auth/openai/cov_tt_auth_test.go`
- `cmd/llmcall/cov_rp_llmcall_test.go`
- `cmd/evener-fuzzregistry/coverage_test.go`
- `auth/openai/cov_au_service_test.go`
- `cmd/evener-migrate/main_coverage_test.go`
- `cmdutil/cov_rhub_cmdutil_test.go`
- `cmd/evener-dev/agentshards_gaps_test.go`
- `cmd/llmcall/coverage_test.go`
- `cmd/evener-transcript-v2-upgrade/main_coverage_test.go`
- `cmdutil/coverage_program_fuzz_test.go`
- `cmd/evener-migrate/migrate_coverage_test.go`
- `auth/openai/cov_au_device_test.go`
- `auth/openai/cov_au_login_completion_test.go`
- `auth/openai/cov_au_storage_test.go`
- `cmd/evener-doctor/coverage_test.go`
- `cmd/evener-internalcheck/coverage_test.go`
- `auth/openai/cov_au_config_test.go`
- `cmd/evener-migrate/rewrite_gaps_test.go`
- `auth/openai/cov_au_fs_errors_test.go`
- `cmdutil/cov_rp_listmodels_test.go`
- `cmd/evener-fuzz-harvest/raw_gaps_test.go`
- `cmd/evener-dev/bin/dispatch_covtest_test.go`
- `envvars/cov_ev_var_test.go`
- `envvars/cov_ev_registry_test.go`
- `auth/openai/cov_au_tokens_test.go`
- `auth/openai/cov_au_server_test.go`
- `cmdutil/api_logging_gaps_test.go`
- `cmd/evener-doctor/coverage_fuzz_test.go`
- `cmd/llmcall/coverage_fuzz_test.go`
- `cmdutil/legacymigration_gaps_test.go`
- `cmd/evener-dev/main_covtest_test.go`
- `auth/openai/cov_au_claims_test.go`
- `cmd/evener-dev/shardplan_gaps_test.go`
- `cmd/evener-internalcheck/coverage_fuzz_test.go`
- `auth/openai/cov_au_manual_test.go`
- `cmd/evener-fuzzcov/run_covtest_test.go`
- `cmd/evener-dev/main_coverage_test.go`

### go-rest-1-21 (low, flaky-risk): permission tests without an enforcement probe

`cmd/evener-transcript-v2-upgrade/main_gaps_test.go:243` and `cmd/evener-migrate/rewrite_gaps_test.go:34` chmod and expect a failure. They fail as root or on a filesystem that ignores modes. `auth/openai/cov_au_fs_errors_test.go:91` checks only the effective uid. The shared probe, testperm, is under cmd/evener-hub/internal, so these packages cannot import it.

Fix: move testperm somewhere every module may import and adopt it here. The package-boundary slices should own the move. Repo-wide, 33 test files compare Geteuid with 0. Net 0.

### go-rest-1-22 (medium, organization): scenario tables hide test names

`cmd/evener-fuzz-harvest/program_fuzz_test.go:18` lists 36 scenario functions and `cmd/evener-fuzzregistry/program_fuzz_test.go:14` lists 24. They run as subtests named 0, 1, 2 and so on. A failure reads TestHarvestProgramScenarios/17, `-run` cannot select by behavior, and a scenario left off the list never runs. Both tables are also replayed by the fuzz estate as support rows (`fuzz-targets.txt:382-383`).

Fix: rename each scenarioX to TestX, delete the two tables and their two registry rows. TestHarvestProgramExploresRecordBytes and TestRegistryProgramExploresSourceInput test the fuzz targets themselves; keep them only if they are the sole checks that distinct records give distinct corpora. About -75.

### go-rest-1-23 (low, weak-oracle): tooling tests with thin oracles

- FuzzSanitize (`cmd/evener-fuzz-harvest/main_fuzz_test.go:5`) discards the sanitizer's result. Assert that accepted output passes detectSecret, as harvestProgramCorpus does.
- FuzzIsolateOpenAIAuth (`auth/openai/oaitest/oaitest_fuzz_test.go`) fuzzes a test helper. Delete it; oaitest_test.go remains.
- TestGapInputsOracleRejectsNoOpParsers (`cmd/evener-fuzzcov/main_fuzz_test.go:62`) tests the test's own oracle.
- `cmd/evener-tomlcheck/main_test.go:218-357`: six file-content tests share one body and fit a table. The loop at :245 cannot run, because the test has already failed if there is any violation. TestCheckTOMLFileBlankResetAndNonKey (:347) checks only the error, not the violations.
- TestMainAndWriterFailures, TestDoctorRemainingOutputs and similar bundles check exit codes only (`cmd/evener-doctor/coverage_test.go:27`, :64).

About -140.

## Looked at and left alone

- auth/githubcopilot has two subprocess-lock harnesses and auth/openai a third. They cross a package boundary and differ in protocol; a shared helper would not clearly delete more than it adds.
- ci_dependency_review and disposablehub_recipe execute the shipped script and the documented recipe. They are good models.
- evener-cilanes plan tests use one fixture and requireRuns, and need nothing.

## Recommended sequence

1. go-rest-1-1 alone, today: it can kill a real process group.
2. go-rest-1-2, so test names stop being pinned by replay lists.
3. go-rest-1-3, -5, -11, -12: repair tests that do not test what they claim.
4. One PR per package for duplicates: transcript-v2-upgrade (-4), evener-dev (-6, -7), auth/openai (-9, -10), fuzzcov (-14), llmcall (-15), cmdutil (-16), doctor (-17), root CI (-18, -19).
5. go-rest-1-22 and -20 last, as renames in the same per-package PRs where possible.
6. go-rest-1-8 after a timing baseline exists.

Each deletion PR names the survivor, shows the seeded mutation failing, compares `-cover`, and diffs scripts/ops/test-inventory.sh. Estimated total: about -3,200 lines, with some overlap between findings.

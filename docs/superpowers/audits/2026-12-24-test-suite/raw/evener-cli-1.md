# Slice evener-cli-1: cmd/evener CLI tests (non-serve), ACP delegation wire tests, launchcheck, rvreg, cliprompt

96 files, 33,838 lines, 550 top-level `Test` functions. Paths are relative to `cmd/evener/` unless they start elsewhere. Line numbers are function starts at commit e07fce9ff7. Nothing was run; every count comes from grep, wc or reading.

## Health

The behavior coverage is good: typed error checks are common, serve and MCP tests drive real processes and real stores, and live tests are gated properly. The drag is in setup. Tests carry 30 to 70 lines of fixture for 5 lines of assertion, kits exist and are bypassed, and one 3,593-line file holds both the MCP kit and four commands' tests. Nine fuzz targets drive fixed scenarios and mostly add coverage, not fuzzing. No product defect was found.

## Inventory

| Area | Files | State |
|---|---|---|
| MCP CLI | `mcp_*_test.go` | Good behavior, heavy cloning (findings 1-6) |
| run / resume / drain | `run_*`, `resume_*`, `fresh_session_ownership`, `codemode_flags` | Good behavior, cloned fixtures and serve/run twins (8-11) |
| ACP delegation wire | `serve_acp_delegation_*` | Strong oracles, kit bypassed (12-15) |
| launchcheck | `internal/launchcheck/*` | Test-only wrappers contradict production (16, 17) |
| evenerfuzz scenario files | seven tagged files, two untagged targets | Coverage-only (7) |
| OpenAI auth, main | `main_test`, `openai_*`, `cov_rp_evener_helpers_test` | Healthy, scattered (18) |
| memory harness | `memharness_test`, `memharness_verify_test` | Opt-in tool in the default test package (19) |
| plugin, providers, install, models | respective files | Healthy, repetitive setup (20-22) |
| runtime_tuning, main_sigterm_unix, scratch_reclaim, github_copilot, launch_settings, loopback_guard | respective files | Healthy, leave alone |

Read in full or nearly so: the MCP files, run_test, main_test 260-1050, codemode_flags, resume_cross_bucket, evenerfuzz files (runserve_exact start and target only), delegation lifecycle (gaps inside 740-955 and the tail), launchcheck coverage/budget/roster/testmain files, rvreg fuzz, run_drain files, install, main_sigterm.

Sampled: delegation helpers and activity_read, launchcheck_test, plugincmd, providers, memharness_verify, resume_guard, github_copilot, models_live, memory_launch, runtime_tuning, run_ask_responder, sandbox, models, launch flag files, rvreg_test and the small registry/plugin files.

Outline only: memharness_test, codex_live_roster, launchcheck_disabled, endpoint_test, openai_instance_default, ask_fence_boot, resume_scratch, run_api_log, cliprompt tests, resume_stale_tmpdir, mcp_secret_interrupt_linux, mcp_terminal_linux/other, run_list_sessions_model, api_log_config, launch_check_dispatch, mcp_dir, serve_acp_delegates_spawn_failure, plugin_launch_error, models_disabled, provider_idle_config.

## Findings

### 1. `evener mcp logout` target resolution is about 20 copies of one body (high, duplicate-tests, about -850)
Each test seeds token plus challenge, writes one config layer, runs `runMCP logout`, then asserts either `deleted=true` with an empty store or an error with the token preserved. Sites: `mcp_test.go` 3103, 3154, 3227, 3269, 3333, 3392, 3443; `mcp_logout_discovery_test.go` 18, 92, 159, 215, 266, 327, 379, 437, 491, 581, 663, 727, 773, 815, 908; `mcp_logout_signin_fields_test.go` 13, 75, 125. 3269 and 3333 differ in the project body; discovery 92, 266 and 327 in the plugin manifest.

True duplicates: discovery 215 `TestMCPLogoutMalformedProjectConfigFails` and the 815 subtest "global target still refuses" use the same `{invalid` project file, the same global entry and the same assertions. The 581 subtest "plugin server requiring malformed decode refuses" is covered by the 908 subtest "malformed selected plugin owning target still refuses", which also checks the challenge.

Refusals assert only `err != nil`, so any unrelated failure passes.

Plan: `mcp_logout_test.go` with one scenario table (global, project, plugin manifest, plugin `.mcp.json`, explicit config, env, args, want deleted or refused). Refusal rows assert `*mcpauth.AuthError` with `ErrKindConfiguration` (`resolveConfigAuthError`, `mcp_common.go:287`). Revocation tests (discovery 18, mcp_test 3443, 2503) and command-marker tests (663, 727, signin 125) keep their own assertions.
Mutation proof: make logout fall back to the global entry when the project file fails to parse; make an inline plugin decode failure fall through to `.mcp.json`. The named rows must go red.

### 2. CLI trust and env matrix repeats mcpresolve (medium, duplicate-tests, about -130)
`mcp_cli_behavior_test.go:172` (204 lines) replays trust and expansion cases held by `internal/mcpresolve/resolve_test.go:425`; `mcp_test.go:3392` repeats `resolve_test.go:548` and `:600`. Two behaviors live only at the CLI: launch.toml `[env]` reaching expansion, and refusal of `$(command)` from project and plugin layers. A grep of `internal/mcpresolve/*_test.go` for `$(` has no hits.
Plan: move the `$(command)` refusal rows down first, keep one CLI wiring test, delete the rest.
Mutation proof: drop LaunchEnv from the CLI's resolve call; allow command expansion for project config.

### 3. MCP status tests overlap (medium, duplicate-tests, about -130)
`mcp_status_dir_test.go:240` checks a relative PATH entry as `missing` with `exec.ErrDot`, then an absolute one as `available`; `:158` checks both plus empty entries. `mcp_test.go:3557` and `mcp_status_store_test.go:13` "mixed OAuth and static servers" assert the same rows and differ only in why the store cannot open. The "rejects --redirect-url" subtest under `mcp_test.go:942` starts a subprocess for a rejection that `mcp_test.go:39` checks in process.
Plan: delete 240 (158 asserts the same rows and the ErrDot warning per server); one store-failure table with two causes; drop that subtest.

### 4. MCP kit: cloned OAuth servers and login flows (medium, missing-kit, about -300)
The slow `/token` refresh server (about 45 lines) is copied at `mcp_test.go:1306` and `mcp_status_interrupt_test.go:21`. Metadata servers are hand-written at `mcp_test.go:1105`, `1219` and `mcp_cli_behavior_test.go:50` although `startMCPOAuthTestServer` (`mcp_test.go:448`) exists. The login sequence (pipe, sync buffers, goroutine, wait for fields, authorize, wait, list tokens) is repeated at `mcp_test.go:1412`, `1583` (493 lines, 7 subtests), `2185`, `2503`.
Plan: a token-hold option on the existing server and one `startMCPLogin` helper.

### 5. `mcp_test.go` is 3,593 lines and is also the kit (medium, organization, 0)
testing.md's guide is about 2,500 lines per file, one topic each, helpers in `<area>_helpers_test.go`. This file holds the helpers (122-749, 2920-2945, 3506) used by ten or more `mcp_*` files, plus status, login and logout tests. State-root coverage is split between `mcp_test.go:2947` (155 lines, a one-row table whose `chdir` field is never set) and `mcp_oauth_store_root_test.go:18`.
Plan: after 1-4, move the kit to `mcp_helpers_test.go` and split by command. Unroll the one-row table.

### 6. Fixed waits and copy oracles in MCP and signal tests (low, flaky-risk, -10)
`mcp_status_interrupt_test.go:110` proves "still draining" with `time.After(300 * time.Millisecond)`. `codemode_flags_test.go:979` sleeps 50 ms per call. The test at `mcp_status_store_test.go:74` matches "challenge generation could not be read".
Plan: use a signal where one exists; assert the row's `error` code instead of the sentence. In the interrupt test the window also orders SIGINT handling before the token is released, so removing it needs a replacement signal. The rotated-token check at the end already catches a missing drain.

### 7. Nine fuzz targets replay fixed scenarios (high, coverage-tracking, cross-cutting, about -1,200)
Ignore their input: `main_coverage_fuzz_test.go:16`, `run_coverage_fuzz_test.go:24`, `openai_auth_coverage_fuzz_test.go:19`, `plugincmd_coverage_fuzz_test.go:91`, `runserve_exact_fuzz_test.go:113`. `seed_coverage_fuzz_test.go:10` re-calls ordinary Test functions. Pick a scenario by modulo: `sandbox_fuzz_test.go:16` (11), `internal/launchcheck/coverage_test.go:218` (11), `internal/rvreg/fuzz_test.go` `FuzzRegistrationLifecycle` (4). Mutating the input finds nothing new. The first seven sit behind `//go:build evenerfuzz`, so plain `go test` never runs their assertions.

Nine production variables are swapped only by these files: `openAILoginServiceFactory`, `openAIDeviceLoginServiceFactory`, `openAIStoredAuthServiceFactory`, `resolveOpenAIStateDirAction`, `isHeadlessLoginAction`, `openAIRuntimeGOOS`, `openAIExecCommand`, `parsePluginMarketplaceSource`, `runSandboxLine`.

Plan, under the settled coverage-wave prune ruling (DECISIONS.md:26): convert the real behavior to normal tests first (`mainWithDeps` exit-code table at main_coverage_fuzz 79, dispatch at 150, any openai_auth failure path that main_test lacks), delete the targets, inline the seams, and remove rows 476, 478, 496 and 566-571 of `scripts/fuzz/fuzz-targets.txt` with matching ignore, floor and budget rows. Keep `FuzzRunFlagParse`, `FuzzRegistrationSessionID` and the cliprompt fuzzers. Rows 572-574 belong to evener-cli-2.
Mutation proof: swap two exit codes in `mainWithDeps`; the converted table must fail under plain `go test`.

### 8. Package seams are saved and restored by hand (medium, missing-kit, cross-cutting, about -200)
The slice has 156 `old|orig|prev… :=` lines: run_test 37, openai_auth_coverage_fuzz 12, resume_cross_bucket 7, main_test 7, runtime_tuning 7, codemode_flags 6, memory_launch 6, install 6. No generic swap helper exists in the repo; `swapPluginManager` (`plugincmd_test.go:842`) covers one variable. 35 lines in the package assign `runNewSession` or `runRestoreSession`.
Plan: `swapForTest[T any](t *testing.T, target *T, value T)` in one helpers file, plus `stubRunLaunch(t)` for the ensure/resolve/attach trio. Delete finding 7's files first.

### 9. `run_test.go` clones session fixtures (medium, duplicate-helpers, about -180)
SaveSessionMeta, NewWriter and Close are repeated at `run_test.go` 222, 315, 419, 484 and `fresh_session_ownership_test.go:30`, though `seedResumableSession` exists and is used at `resume_cross_bucket_test.go:68` and `resume_guard_test.go:273`. `run_test.go:1395` `TestRunWithContextStrategy_DoesNotError` repeats `:554` `TestRunWithArgs` and never checks that the strategy reached the session. Sentinels are matched by text at 120, 147, 222 and `run_ask_responder_test.go` 39, 68.
Plan: adopt the helper, turn 1395 into an assertion on the captured session config, use `errors.Is`.
Mutation proof: drop the strategy assignment; today's test passes.

### 10. codemode flag tests repeat the worker session (medium, missing-kit, about -300)
Six copies of worker/client/NewSession setup (skips at `codemode_flags_test.go` 236, 418, 985, 1110), about nine raw `run_code` tool-call literals despite `scriptedToolCalls` (`scripted_provider_test.go:210`), and three copies of the last-tool-result collector.
Plan: `runCodeCell(t, env, code)`; put real-worker tests in their own file.

### 11. Serve and run resume twins (medium, duplicate-tests, about -230)
`resume_cross_bucket_test.go` pairs 174/200, 281/307, 333/358, 604/627 and the relative-dir pair near the end share setup and expectation and differ in entrypoint; the file already uses `t.Run("serve")`/`t.Run("run")` elsewhere. `:226` repeats `:200`. `resume_guard_test.go` pairs 51/100 and 320/347 do the same.
Plan: entrypoint-parameterised subtests. Both entrypoints stay covered, since they are separate code paths. Fold 226's one-shot lifetime assertion into 200.

### 12. Delegation boot sequence is expanded by hand (high, missing-kit, cross-cutting, about -450)
`bootDelegationRoot` already does boot, startHeldTurn, requireEvenerStdio, launchMCPHelperAfterBinding and initializeMCPHelper. Direct `launchMCPHelperAfterBinding(t` calls: lifecycle 9, helpers 3, activity_read 3. Direct `initializeMCPHelper` calls: lifecycle 9, helpers 3, activity_read 3, and in slice 2 reconcile_restart 5, stop_shutdown 5, tools 9. `openDelegationActivityRoot` is a second copy. Every test also concatenates harness TOML plus `[mcp.fixture] children = …`. Anonymous `structuredContent` structs appear 10 times.
Plan: `bootDelegationRootWithChildren(t, child{id, dir, mode}...)` and generic `decodeToolResult[T]`. Drop `delegationReadAnswerRaw` (`serve_acp_delegation_lifecycle_test.go:39`, a pass-through) and merge `sendDelegation` with `startDelegation`. The secrets test must read `f.recordedServers`, so the helper has to return the descriptor.

### 13. Delegation tests live in the helpers file (low, organization, 0)
`serve_acp_delegation_helpers_test.go` holds `TestServeACPDelegationStartAndReadReport` (about 772) and tests near 1084, 1179, 1221 and 1275. `serve_acp_delegation_activity_read_test.go` also holds unit tests of `acpUpdates` and `acpDelegateObserver` and the secrets leak test.
Plan: move them to lifecycle and topic files.

### 14. The loopback lifecycle runs four rows of one case (medium, over-testing, about -10)
`serve_acp_delegation_lifecycle_test.go:1635` iterates opencode, pi, claude and codex. Its comment says "The id is ordinary data here; the tool allowlist is what admits it". All rows use the same manual fake peer, and each boots serve twice with a restart. Production ID branches that would matter need managed fields (`internal/acpprofile/profile.go:321,326` require `agentPath` and `binDir`) or full mode (`serve_acp_full.go:74`).
Plan: keep one row, "pi", which still pins a manual row shadowing a managed recipe.
Mutation proof: break cursor or run recovery after restart; the row must fail.

### 15. Delegation cursor, follow-up and wait checks repeat or run on wall clock (low, slow, about -90)
Malformed and cross-run `invalid_cursor` is asserted in the tail of `StartAndReadReport` and in `serve_acp_delegation_lifecycle_test.go:354`. The follow-up limit is asserted at 1432 and 1635. `:429` waits out the real 5,000 ms clamp and requires 4 to 8 seconds elapsed (`delegateReadWaitMSMax`, `serve_acp_surfaces.go:1513`).
Plan: keep 354 and 1432, delete the repeats, test the clamp as a pure function, and keep a wire check that a negative wait returns at once. `agent/acpdelegate` has no `invalid_cursor` test, so 354 must stay.
Mutation proof: accept a cursor from another run; 354 fails.

### 16. launchcheck tests pin behavior production does not have (high, weak-oracle, about -150)
`internal/launchcheck/coverage_test.go:314-337` defines test-only `validateLaunchCheckProfile`, `launchCheckModels` and `validateLaunchCheckModel`. The last returns nil when the client fails to load, and the subtest at 156 "client unavailable passes" plus fuzz case 5 assert that. Production `RunLaunchCheck` (`launchcheck.go:56-100`) returns the load error, and `:104` `TestLaunchCheckLoaderErrors` asserts exactly that.
Plan: delete the wrappers and the subtest, call the `WithClient` functions directly, and fold the rest of the coverage-named file into `launchcheck_test.go`. Merge `launchcheck_test.go:180` and `:380` (same protocol-mismatch branch), keeping the empty-stdout assertion. Add `runLaunchCheckJSON` and reduce the four registry/client builders.
Mutation proof: make `RunLaunchCheck` swallow the load error; `TestLaunchCheckLoaderErrors` must fail.

### 17. TestMain scrub is copied and policed by a source-scanning test (medium, duplicate-helpers, cross-cutting, about -110)
`internal/launchcheck/testmain_test.go` says it mirrors the hub; the same `envvars.All()` derivation is in `testmain_test.go` and `cmd/evener-hub/testmain_test.go`. Two copies of `testmain_scrub_test.go` read their sibling's source and fail on a literal `os.Unsetenv("EVENER_PROVIDERS_CONFIG")` line.
Plan: one shared scrub helper for the three packages (check `internal/hubtestenv` as its home), then delete both source scanners. With one implementation there is no copy to drift.

### 18. OpenAI auth tests are spread over four files (low, organization, about -40)
They sit in `main_test.go` 265-870 and 974, `openai_instance_default_test.go`, `cov_rp_evener_helpers_test.go` (43 lines, coverage-wave name, holds `TestFormatOpenAIStatus`) and the tagged fuzz file. `main_test.go:368` checks that `--reasoning-effort` appears in help; `:397` checks every registered flag.
Plan: `openai_auth_test.go`; delete 368 with 397 as survivor; fold 913 and 927.
Mutation proof: hide the flag from usage; 397 fails.

### 19. The memory harness carries a test suite for itself (medium, over-testing, about -350)
`TestMemHarness` (`memharness_test.go:461`) skips without `-memharness-out` and is a documented tool (`docs/developing-evener/performance-profiling.md:103`). Nine always-run tests in `memharness_verify_test.go` (467, 641, 652, 670, 685, 702, 721, 748, 765) test its verifier. testing.md:51 says "Never test test-only helpers".
Decision for Jesse: keep one accepting case and a short reject table (recommended, because a silently broken verifier would invalidate measurements), or move harness and verifier into a tool package where the self-tests are ordinary tests. The documented command changes with a move.

### 20. `run_drain` helpers are scattered and partly tested themselves (medium, organization, about -230)
The `shellExecutorEnvironment` wrapper is built at `run_drain_test.go:167`, `run_drain_undisposed_test.go:63` and `run_drain_error_test.go:62`. Four sites fill `steps` in a loop because `scriptedProvider` has no repeating step. Tests of test helpers: `run_drain_wedged_delegate_test.go:411`, `scripted_provider_test.go:251`, `models_live_test.go:795`, and most of `run_drain_prompt_literal_test.go`, which guards the matcher `requestDeliveredText`. `run_drain_undisposed_test.go` matches "cannot finish" and "Final notice".
Plan: `run_drain_helpers_test.go`, one environment helper, a repeat-last-step option. Keep `TestSystemPromptOccupiesOnlyTheOpeningMessage`; delete the other helper tests. Replace the copy checks with the exit error type or drain state.

### 21. `plugincmd_test.go` setup (medium, duplicate-helpers, about -200)
Four `pluginManager` fakes (147, 536, 801, 857). Marketplace files are written by hand at 275, 394, 429, 469, 555 and 649 though `writeCLIMarketplace` (71) exists. Bad-ref tests 200, 213 and 226 share a body. `:469` checks `--json` output with `Contains "{"`. Names carry "task3" (536-555), and 322 has a Windows skip on a Linux/Darwin product.
Plan: one recording fake, adopt the helper, one ref table, decode the JSON, rename.

### 22. Table-fold provider probe and install rejection tests (low, duplicate-tests, about -200)
About ten `providers_test.go` tests (271-488) repeat env, providers.toml, server and `runProviders probe`. Three `install_test.go` rejections (68 unsafe target, 93 tilde, 122 relative) have identical bodies and match the words "absolute" and "~". `memory_launch_test.go` 43 and 95 and `run_resume_hint_test.go` copy one `mainWithDeps` capture block.
Plan: a probe verdict table, one reject table asserting that nothing was written, one `launchViaCLI` helper.

### 23. History labels and misplaced tests (low, docs, about -40)
37 comment lines match task3, RV-0n, kata, roborev, PRI-, issue numbers or "RED phase", which the code conventions send to commit messages. `internal/rvreg` uses "RV-01/02/03" and "DefensiveBranches", and `internal/rvreg/fuzz_test.go` `TestRegistrationFailureAndNoopBranches` overlaps rvreg_test's Remove cases. `models_live_test.go:576` is an offline request-shape test among live tests.
Plan: clean each file when another finding touches it. No standalone PR.

## Recommended sequence

1. Launchcheck wrappers (16) and the fuzz scenario targets (7). They correct misleading signals and remove seams later work would otherwise migrate.
2. MCP: logout table (1), status and trust folds (2, 3), kit (4), then the split (5, 6).
3. Delegation kit (12) together with slice evener-cli-2, then 13, 14, 15.
4. `swapForTest` (8), then run, codemode, resume and drain (9, 10, 11, 20).
5. TestMain scrub (17) with the hub slice.
6. OpenAI, plugin and provider folds (18, 21, 22), with 23 along the way.
7. Memory harness (19) after Jesse picks an option.

Each removal needs its seeded mutation shown red against the named survivor in the PR. Net line figures are estimates and sum to about -5,400.

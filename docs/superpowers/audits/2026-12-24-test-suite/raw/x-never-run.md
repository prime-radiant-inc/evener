# x-never-run: tests that no gate runs, and tests that run twice for nothing

Commit e07fce9ff7. Nothing was run. Counts come from grep and small scripts over tracked files.

## Coverage of this audit

- Read in full: `.github/workflows/ci.yml`, `hub-lock-proof.yml`, `ios-swift.yml`, `ios-board-nightly.yml`, `docs.yml`, `make/testing.mk`, `make/fuzzing.mk`, `make/coverage.mk`, `scripts/lib/gate-surface-lib.sh`, `scripts/fuzz/rapid-replay.sh`, and the test-selection parts of `scripts/gate/run-module-tests.sh`.
- Read in part: every skip site found by grep for `testing.Short()`, build tags, opt-in environment variables and Swift `enabled(if:)`; the bodies of the tests named in the findings.
- Not opened: most bodies of the live provider tests and the 317 UI tests; `binaries.yml` and `ios-testflight.yml` beyond triggers and commands. Actual CI logs were not read, so skip counts on real runners are inferred from the gate code.
- Several items were also found by the slice audits. They are marked "see also" and are here because the cause or the fix spans slices.

## Map: what runs where

Required aggregates in `ci.yml` are `web`, `static`, `race-root`, `race-modules`, `tests`, `fuzz`.

| Test class | Make target | CI job | What is left out |
|---|---|---|---|
| Go root module, `Test*`/`Example*` | `ROOT_FULL=1 WEB=0 make test TEST_SCOPE=root` (no `-short`) | tests / root | fuzz-named tests; 16 hub integration tests; `cmd/evener-fuzzcov`, `cmd/evener-fuzz-harvest` |
| Go other modules | same, `TEST_SCOPE=nonroot`, **always `-short`** | tests / nonroot | everything behind `testing.Short()`; no bubblewrap on this runner |
| Hub integration set (16) | `make test-hub-integration` | hub-integration | |
| All Go modules, race | `make test-race`, **always `-short`** | race-root, race-modules | |
| Native `Fuzz*` seeds, `evenerfuzz` tag | `make fuzz` | fuzz | |
| `rapid:` rows in the fuzz registry | `make fuzz` (`rapid-replay.sh`) | fuzz | |
| `test:` rows in the fuzz registry | only `make fuzz-nightly` | none | `rapid-replay.sh:15` selects `rapid` only |
| `Test*` in `appwire`, `fuzz`, `invariant`, tagged | `make fuzz` | fuzz | |
| `Test*` in other `evenerfuzz` files | none | none | finding 2 |
| `eval` tag (9 files) | `make lint-eval` compiles | lint-tagged | never executed |
| `darwin` files | none | hostlock package only, path-filtered | finding 4 |
| Web Vitest, `scripts/*.test.mjs`, AppWire package Vitest | `make test-web` | web-unit | no `it.skip`, `.todo` or `.only` in any tracked TS or JS |
| Playwright e2e | `make test-web-browser` | web-browser | |
| Native Vitest, `ensure-model.test.mjs`, discovery test | `make test-native` | native | |
| AppWire package qualification | `make test-api-package` | api-package | |
| Docs site tests, four tutorial tours | `make docs-check`; tours in workflow | docs.yml `build` | two opt-in tutorial tests |
| Prompt-eval pytest | `make lint-prompt-eval` | lint-repository | |
| EvenerKit Swift tests | `ios/scripts/test-kit.sh` | ios-swift `kit-and-archive` | 4 benchmark suites, 9 of 11 live tests |
| EvenerViewTests, EvenerShareTests | `test-ci-simulator.sh` | ios-swift `simulator-tests` | |
| iPhone UI tests | `ios/scripts/ui-test.sh` | 1 test per PR; `BoardTests` nightly | 317 of 344 |
| Opt-in Go tests (52 files, 24,241 lines) | none | tutorial tours only | finding 7 |
| `test/scenarios/*.md` | agent-run by design; `scenario_docs_test.go` checks their form | tests / root | |
| `deploy-hub-endpoint-test.sh`, `seatbelt-smoke.sh`, evener-voice Swift and Python, `docs/examples/integrations/inspect.test.mjs`, two research Python tests | none | none | finding 11 |

## Findings

### 1. The real Linux sandbox tests in the agent module run in no CI lane (high, never-runs)

- Where: `agent/sandbox/bwrap_integration_test.go:20-28`, `agent/sandbox/escape_test.go:19`, `agent/sandbox/reroot_integration_test.go:78,133,214,270,304`, `agent/sandbox/contract_backend_test.go:17`, `agent/sandbox/backend_test.go:602`, `agent/execenv/sandbox_wrap_test.go:39,129,151,175`, `agent/internal/hooks/sandbox_test.go:43,75`; `scripts/gate/run-module-tests.sh:225`; `.github/workflows/ci.yml` step "Sandbox probe leaves no adopted child".
- Evidence: 29 tests start real bubblewrap: 25 in `sandbox` (12 integration, 6 escape, 5 re-root, 1 contract, 1 backend), 3 in `execenv`, 1 in `hooks`. All skip under `-short`. `ROOT_FULL` strips `-short` only when the module is `.`, so tests / nonroot and every race lane pass it. The nonroot runner also has no bubblewrap; the workflow comment says so. Only `TestBwrapProbeLeavesNoAdoptedChild` was given its own step. The escape tests cover `/proc` aliasing, indirect exec through ld.so, network off, hook persistence and cache poisoning.
- Plan: in the tests / root job, which already installs bubblewrap, replace that step with a run of `./sandbox ./execenv ./internal/hooks` without `-short` and with one "bwrap required" variable. Generalize the existing `EVENER_TEST_BWRAP_PROBE_REQUIRED` so the three helpers fail rather than skip when it is set. Then a skipped or renamed test cannot leave the step green, and the `jq` check goes away. Expect some failures on the first run, since nothing has been executing these.
- Mutation: drop the `/proc` mask from the wrapper arguments; `TestEscapeProcAliasing` must fail in CI.
- Net: about +15. Runtime: the budgets for `sandbox` and `execenv` are 4.0 and 12.2 CPU seconds in short mode; the added cost was not measured.

### 2. Fifteen deterministic tests are filtered out of every lane (high, never-runs)

- Where: `internal/devtool/gatesurface/gatesurface.go:22`; `make/fuzzing.mk` (`fuzz`, `fuzz-seeds`, `test-fuzz`); `scripts/fuzz/rapid-replay.sh:15`; the tests below.
- Evidence: the default gate skips names matching `FuzzTestSkip`. The comment says they "remain under make fuzz". For these nine they do not, because `make fuzz` runs `^Fuzz` in `agent`, `llm` and the root module, and `rapid-replay.sh` takes only `rapid:` rows:

| Test | Plan |
|---|---|
| `agent/lifecycle_seqfuzz_test.go:1079`, `:1142` | run by default |
| `agent/registry_schemafuzz_test.go:152` | run by default |
| `internal/appserver/router_seqfuzz_test.go:106` | run by default |
| `llm/providers/difftest/differential_fuzz_test.go:285` | run by default |
| `llm/providers/difftest/streamvsnonstream_differential_fuzz_test.go:326` | run by default |
| `llm/providers/anthropic/stream_structured_fuzz_test.go:349`, `google/stream_structured_fuzz_test.go:246` | registered as `test:` rows; replay those rows in `make fuzz` |
| `rendezvous/rendezvous_fuzz_test.go:44` | add `Provider` and `Model` to `TestEntryRoundTripIncludesAppWireEndpoint` (`rendezvous_test.go:52`), which does not compare them today, then delete. `TestList_ReturnsAllEntries` (133) already checks pid and address |

  Six more are `Test*` functions in `evenerfuzz` files outside `appwire`, `fuzz` and `invariant`. No command runs tagged `Test*` there; the `agent` step uses `-run '^$'`:

| Test | Plan |
|---|---|
| `cmd/evener/serve_residual_fuzz_test.go:270` | move to an untagged file. It is the only asserted check of `liveThreadEnvelopeSource.TaskAggregate` (`serve_status.go:188`); the other call (line 153) discards the result |
| `agent/transcript_render_lookup_exact_fuzz_test.go:34` | delete; the fuzz target at line 87 calls the same function |
| `agent/delegate_tree_controller_fuzz_test.go:214`, `agent/transcript_render_fuzz_test.go:261`, `:717`, `agent/sandbox/fuzz_resolve_test.go:17` | these test fuzz oracles and fixtures. Delete, or run them tagged in place of the empty agent step |

- `docs/developing-evener/fuzzing.md:325` says the promoter-adapter tests "stay in the default suite". They do not. This is a wrong filter, and running them does not break the ruling that keeps fuzz searches out of the default suite: each replays one fixed input.
- Three alternatives in the filter match no test: `TurnPagingEquivalenceSanity`, `LineWindowExtractorsSanity`, `LaunchConfigThreeStateRoundTrip`. Remove them, plus `LifecycleAdapter`, `ToolArgsAdapter`, `SeqAdapter`, `DifferentialSanity`, `StreamVsNonStreamSanity`, `WriteListRoundTrip`. Run `make generate`.
- Mutation: return the wrong current task from `TaskAggregate`; the moved test must fail in `make test`.
- Net: about -60.

### 3. About 600 behavior checks run only as an index into a fuzz target (high, organization, cross-cutting)

- Where: `cmd/evener-hub/internal/hubcore/scenarios_fuzz_test.go:8`, `internal/launchconfig/behavior_program_fuzz_test.go:9`, `cmd/evener-hub/internal/appsource`, `cmd/evener-hub/internal/fspaths/behavior_program_fuzz_test.go:9` and `app_paths_program_fuzz_test.go:6`, `cmd/evener-hub/internal/hubedge/behavior_program_fuzz_test.go:9`, `cmd/evener-hub/internal/hostlock/behavior_program_fuzz_test.go:9`; `docs/developing-evener/testing.md` "A Test That Never Runs".
- Evidence: a script that follows calls from `Test*` and `Fuzz*` found 598 functions taking `*testing.T` and reached only from a `Fuzz*` target, 15,971 lines, in eight packages with ten or more: hubcore 251, launchconfig 108, agent 47, appsource 46, fspaths 40, hubedge 31, plugins 22, cmd/evener 17. The count is approximate: it matches names, and the agent, plugins and cmd/evener groups include real fuzz helpers. In hubcore, launchconfig, appsource, fspaths and hubedge (476 functions) the fuzz input only picks a list index.
- Cost: they do run in the required `fuzz` job. They do not run in `make test`, under `-race`, or in the timing check. A failure is reported as a seed number. A check missing from the list never runs; the testing guide documents that trap instead of removing it.
- Plan: rename each function to `Test*`, delete the selector targets, their seeds, registry rows and `fuzzcov-ignore` rows, and delete the guide's section on registered checks. One package per PR. Proof per package: the list of names before equals the list after (`scripts/ops/test-inventory.sh`).
- Mutation: one per package, for example break the archive ordering in hubcore; the renamed test must fail in `make test` with its own name.
- Risk: `make test` gets longer by whatever these cost. Tests that change package variables stay serial.
- See also: go-rest-3-1, hub-internal-rest-4, hub-internal-hubcore-appsource-2, evener-cli-2 finding 6.
- Net: about -700.

### 4. macOS ships with no Go test lane (high, never-runs; needs Jesse)

- Where: `.github/workflows/hub-lock-proof.yml:3-8,38`; `agent/sandbox/seatbelt_live_test.go:33`, `agent/sandbox/seatbelt_darwin_test.go:15,60,95`, `agent/execenv/securepath_darwin_test.go:19`, `agent/execenv/securepath_fdunlinked_darwin_test.go:20,77`, `internal/codeworker/seatbelt_security_darwin_test.go:26`, `internal/daemonprocess/process_darwin_test.go:13`.
- Evidence: every `ci.yml` job is `ubuntu-24.04`. The only Go tests on macOS are one hub package, and only on PRs that touch it. 841 lines of Darwin production code have 38 Darwin-only tests (1,807 lines in 10 files); 36 of them run in no job. Another 25 skip calls fire when the volume is case-sensitive, normalization-sensitive or has no firmlinks, so those paths skip on the Linux runners.
- Drift has already happened: commit 98e3c805da fixed two product bugs seen only on macOS, and `areas/measured-failures.md` records two `agent/command` tests failing on a default macOS temp directory today.
- Plan: widen the lock-proof workflow into one macOS job for `./agent/sandbox ./agent/execenv ./agent/command ./internal/codeworker ./internal/daemonprocess ./cmd/evener-hub/internal/hostlock`, path-filtered to those directories, plus `EVENER_SEATBELT_LIVE=1` for the Seatbelt suite. It uses the runner the repo already has. `testing.md` calls the Seatbelt suite manual, so this changes a documented choice.
- Mutation: remove the network deny from the Seatbelt policy; `TestSeatbeltLiveNetworkDenial` must fail.
- See also: agent-execenv-sandbox-2 finding 15.
- Net: about +25.

### 5. The iPhone UI suite and most live Swift tests run in no job (high, never-runs)

- Where: `.github/workflows/ios-swift.yml:87,118-120`, `.github/workflows/ios-board-nightly.yml:22`, `ios/UITests/TranscriptTests.swift` (128 tests, 4,017 lines), `ios/scripts/test-live.sh:34`.
- Evidence: `grep -c 'func test'` over `ios/UITests` totals 344. A PR runs one and the nightly runs 26 (`BoardTests`). The other 317 run by hand, five of which are live opt-ins. The CI step builds a live hub and then filters to two of eleven live tests.
- Plan: turn the board nightly into a matrix over UI test classes, adding each class once it is green. Drop the `--filter` from the live step.
- See also: ios-swift-1-3, ios-swift-2-1.
- Net: about +25.

### 6. Three agent tests skip under `-short`, and nothing runs the agent module without it (medium, never-runs)

- Where: `agent/internal/frontmatter/dos_regression_test.go:19`, `agent/plugin/json_depth_regression_test.go:16`, `agent/session_concurrency_stress_test.go:34-39`, `agent/transcript_structured_gen_test.go:570`.
- Evidence: no Make target runs `agent` without `-short`, including `ROOT_FULL=1` and the merge gate. The first two check that hostile YAML and JSON in plugin files hit a depth limit; the inputs are about 1 MB and 100 KB. The third needs `-race` and also no `-short`, and `make test-race` always passes both. Its comment says "nightly"; the only scheduled workflow is the iOS board run. The fourth takes 300 samples instead of 3000.
- Plan: delete the `-short` gate from the two parser tests and assert a returned error and zero value, not the error text. Delete the `-short` gate from the stress test and let the race lane own it, as it does eight sibling race tests; if it proves unstable there, move it to finding 7's schedule. Leave the 300 samples and drop the branch.
- Mutation: decode frontmatter without the library's alias limit; the YAML test must fail in `make test`.
- Net: about -20.

### 7. Opt-in tests: 52 files, 24,241 lines, no schedule, and a list that names two of them (medium, never-runs; needs Jesse)

- Where: `docs/developing-evener/testing.md:359-385`; `gitleaks_dist_allowlist_test.go:282`, `cmd/evener-hub/internal/htmlviewer/viewer_test.go:176`, `cmd/evener-hub/app_host_pipeline_container_e2e_test.go:122`, `cmd/evener-hub/device_pairing_e2e_test.go:41,62`, `cmd/evener-hub/update_e2e_test.go:38`, `agent/sandbox/session_tmp_test.go:264`, `agent/internal/mcp/real_test.go:32`, `internal/acpinstall/install_live_test.go:18`, `llm/copilot_live_test.go:159`, `tools/commit-provenance/github_test.go:44`.
- Evidence: 16 opt-in variables gate tests in 52 Go files (line total is whole files, so it includes some default tests). Only `EVENER_TUTORIAL_TOURS` is set by any workflow, script or Make target other than a hand-run smoke script. The guide says "the maintained live selectors are" `TestRealMCP_` and `TestIntegration_`. These have no entry in any guide outside old plans: `EVENER_UPDATE_E2E`, `EVENER_ACP_INSTALL_E2E`, `EVENER_VOICE_RELAY_E2E`, `EVENER_VOICE_REFERENCE_E2E`, `EVENER_GITHUB_COPILOT_E2E`, `EVENER_LIVE_GEMINI_REF`, `EVENER_GITLEAKS_TESTS`.
- Most need no provider key: SSH container pipeline (Docker), HTML viewer, device pairing, gitleaks engine, privilege drop, MCP server, update, ACP install.
- Plan: (a) put two in jobs that already have the tool: `EVENER_GITLEAKS_TESTS=1` in lint-repository, the HTML viewer in web-browser. (b) One scheduled workflow runs the other keyless ones, with a failure when a selected test skips. (c) Replace the guide's paragraph with one table: variable, selector, prerequisite, where it runs. (d) Ask whether provider-backed tests stay manual; if a suite has no one who runs it, delete it.
- See also: hub-app-host-b 17, hub-internal-rest-22, hub-root-rest-3 23, agent-root-rest-1 finding 1 (`plugin_real_test.go`: 21 tests gated on a path under one developer's home).
- Net: about +70.

### 8. `EVENER_E2E_LIVE=1` runs nothing (medium, dead-code)

- Where: `scripts/coverage/e2e-cover.sh:13,20,123-130`; `make/coverage.mk:6,10`; `docs/developing-evener/testing.md:522-537`; `docs/developing-evener/coverage.md:52`.
- Evidence: the script loops over `test/*.sh`. No such file is tracked; abde82334b (#5062) deleted the last two. The loop also sends output to `/dev/null` and ignores failures, so it prints its banner and reports success.
- Plan: delete the branch, the variable and the doc text, then regenerate the target tables.
- Net: about -30.

### 9. `make fuzz` repeats work (low, duplicate-tests)

- Where: `make/fuzzing.mk`, recipe of `fuzz`, first and last steps; `appwire/golden_test.go:110,123,144`.
- Evidence: the last step runs `^Test.*Golden$` in `./appwire` without a tag. The three tests already run with the same build in tests / root, and with the tag two steps earlier in the same recipe. The first step compiles tagged `agent` test binaries and runs none; the seed replay later in the recipe builds the same packages.
- Checked and not a duplicate: the `evener-fuzzcov` and `evener-fuzz-harvest` step. The root gate leaves those packages out.
- Plan: delete both steps. If finding 2 keeps tagged agent tests, give them the first step's slot.
- Mutation: change one decoded field in `appwire`; tests / root must fail on the golden.
- Net: about -14.

### 10. The race lane re-runs the root tooling package, which has no production code (medium, slow; needs Jesse)

- Where: `make/testing.mk` `test-race`; `scripts/gate/run-module-tests.sh:530-560`; the 38 root `*_test.go` files.
- Evidence: the root directory has 268 `Test*` functions and no non-test Go file. They drive shell scripts, Make and `go` as child processes, which the race detector cannot see. `testing-budget.json` gives the package 320 CPU seconds, third after `agent` and `cmd/evener-hub`; race runs it with `-short`, so its cost there is lower and unmeasured.
- Plan: leave this package out of the race run with the same `case` that already drops the fuzz CLIs. The only loss is race checking of the test code.
- See also: `areas/package-boundaries-root.md`, "Question for Jesse". Do this with that move if it is accepted.
- Net: about +5.

### 11. Small suites with no runner (medium, never-runs)

| Suite | Size | Plan |
|---|---|---|
| `scripts/ops/deploy-hub-endpoint-test.sh` | 587 lines | decision in scripts-docs-python finding 1 |
| `mobile-native/modules/evener-voice/tests`, `transport-tests`, `runtime-tests` | 75 tests, 1,675 lines | `docs/product/voice.md` says the app no longer links this module. Delete the module, or run `npm run test:voice-core` in the Swift workflow |
| `docs/examples/integrations/inspect.test.mjs` | 55 lines | tests a published example that differs from the packaged one. Run it from `make test-api-package`, whose install it already imports |
| `mobile-native/modules/evener-voice/tools/wake-word/test_prepare.py` | 45 lines | goes with the module |
| `docs/superpowers/research/2026-10-20-catalog-ownership/*_test.py` | 206 lines | research record; leave |

- Net: about +5 without the module decision.

### 12. Nine eval-tagged tests check the eval's own classifiers (low, over-testing)

- Where: `agent/delegate_update_live_test.go:303,349,362,386,403,427,502,521,546`.
- Evidence: the `eval` tag is only vetted and linted (`make/linting.mk`, `lint-eval`), so these deterministic tests never run. Their subjects are defined in the same file (136-480) and used only by its live test.
- Plan: delete the nine and keep the live test. No production behavior is lost.
- See also: agent-delegate-resource-attention 17.
- Net: about -240.

### 13. Windows branches in tests that can never run (low, dead-code)

- Where: 112 `GOOS == "windows"` matches in 48 test files, for example `install_test.go:526,614,686,721,752,786,839,1010`; `agent/state_dir_anchor_windows_test.go` (3 tests, 63 lines).
- Evidence: `AGENTS.md` lists Linux and macOS as the shipped platforms and Windows as a compile check only.
- Plan: remove the skip blocks when a file is touched for another reason. Keep the small `!linux && !darwin` stubs that the Windows vet needs. No dedicated PR.
- Net: about -350 over time.

## Product defects

None found. Finding 2 leaves task progress in the daemon's thread envelope with no running assertion.

## Recommended sequence

1. Finding 1. It is a small CI change over a security boundary. Fix whatever fails.
2. Findings 2, 6, 8 and 9 in one or two small PRs. They need no decision.
3. Finding 3, one package per PR, starting with launchconfig and hubcore.
4. Ask Jesse about the macOS job (4), the schedule and provider tests (7), the race lane (10) and the voice module (11).
5. Finding 5 as classes go green. Findings 12 and 13 with nearby work.

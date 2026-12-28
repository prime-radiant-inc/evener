# Package boundaries: the repository root's test files

Read at `e07fce9ff7`. No tests, builds or installs were run. Timings are read from three green main CI runs (51601585507, 51596348695, 51595860519). Sizes are lines.

**Adversarial check.** A second reader recounted the measurements and tried to refute each proposal by reading; no move was tried. The CI classifier was checked with a scratch Python port of `workspace.go`, not by running `evener-cilanes`. Each proposal is marked confirmed or partial; what failed is in [Refuted](#refuted).

## Verdict on the hypothesis

Jesse's hypothesis: tests sit in big flat directories because the modules are not factored well enough for tests to live inside them.

**False for the root (confirmed).** None of the 38 files is there because a Go module lacks a boundary. Their subjects are shell scripts, Make targets, GitHub workflows, the installer and documented recipes. Only 3 import product packages (`install_test.go`, `e2eprovidersschema_audit_test.go`, `disposablehub_recipe_test.go`), and those use exported APIs to check a script's or recipe's result.

**The real cause is the working directory.** `go test` runs a package in its own directory, and the root is the only directory where `scripts/gate/run-module-tests.sh`, `make -n lint` and `.github/workflows/ci.yml` resolve with no setup. No directory under `scripts/`, `make/` or `.github/` holds a Go file, so there was never a neighbour to join. Each new script test took the free spot.

| Date (last commit before midnight local time) | Root test files | Lines |
|---|---|---|
| 2026-07-01 | 3 | 809 |
| 2026-08-01 | 16 | 4,453 |
| 2026-09-01 | 9 | 6,593 |
| 2026-10-01 | 37 | 10,953 |
| 2026-11-01 | 42 | 13,077 |
| 2026-12-01 | 39 | 14,402 |
| now | 38 | 13,730 |

**Partly true in one place.** `scripts/gate/run-module-tests.sh` is 933 lines of bash orchestration. Its decisions that were pulled into `scripts/lib/*.sh` have cheap direct tests; what stayed in the script can only be tested by running the whole gate on fixture modules. That makes `gatemodulerunner_test.go` slow. It does not decide where the file lives.

The repo already has the right pattern: `test/scenarios` is a test-only Go package beside the documents it checks, `docs/examples/extensions` and `docs/examples/integrations` are two more, and `scripts/native/test-discovery.test.mjs` sits beside its script.

## Measurements

- 38 files, 13,730 lines, 254 `Test` functions and one fuzz target (a plain grep also counts 13 inside fixture strings), package `evener_test`, no production Go.
- Budget row `primeradiant.com/evener`: 320 CPU s, 225.28 wall s. Measured CPU: 233, 239, 283. Measured wall: 259, 258, 310.
- `TestInstallTarget` alone is 106, 108 and 133 s of that wall, and it is serial. The module-runner tests are the next block, 4 to 22 s each, and run in parallel.
- **The root package is not what makes `tests / root` long.** In the latest run the wave took 340 s. The hub took 127 s (build) + 9 s (live stack) + 202 s (shards) = 338 s. The root package finished earlier but used 233 of the lane's 914 test CPU seconds (25%) on the same four cores.
- Seven root helpers cross the clusters below: `writeTestFile`, `copyRepositoryFile`, `writeAuditScriptFixture`, `writeExecutableFixture`, `repoScriptPath`, `overlayEnv`, `writeExecutable`. Taking the native preflight test out of `install_test.go` adds two more, `installTestEnv` and `combinedOutputRetryingETXTBSY`, and what they call.
- 48 commits since 2026-11-10 touch a root test. 37 also touch a path that steers every lane (`scripts/`, `make/`, `.github/`, module files). Counting docs, testdata and root config, which also run every lane, it is 43.
- One open PR edits a root test: #8911 (`release_workflow_test.go`).

## Target layout

**Partial:** the homes are right, but nine packages is the upper end of "smallest". Each needs its own `TestMain` and budget row, and `scripts/hooks` holds one file.

Nine test-only directories, each beside its subject where Go allows it. Go ignores directories starting with a dot, so workflow tests cannot sit in `.github/`; they join the existing `test/` tree, as do the installer's, whose subject (`install.sh`) must stay at the root.

| Directory | Files | Lines | Subject |
|---|---|---|---|
| `scripts/gate` | 9 | 4,595 | `scripts/gate/*.sh` and the `scripts/lib` files they source |
| `scripts/ops` | 4 | 1,997 | agent-chrome, merge-enqueue, cache sweep, gitleaks rules |
| `scripts/fuzz` | 3 | 410 | fuzz-bisect, fuzz-oracle-audit |
| `scripts/sdk` | 2 + preflights | 430 + ~700 | JS toolchain and install checks |
| `scripts/hooks` | 1 | 395 | pre-commit hook |
| `scripts/e2e` | 3 | 595 | e2e scripts, `e2e-lib.sh`, documented hub recipes |
| `make` | 3 + make ordering | 703 + ~90 | Make targets |
| `test/workflows` | 6 | 1,756 | `.github/workflows`, `.github/actions` |
| `test/install` | 3 | 2,088, less ~260 for the native preflight | `install.sh`, `make install`, first-task guide |

Rejected: one `scripts/` package for everything. It needs fewer helpers but recreates a flat pile of about 25 files. Also rejected: `internal/devtool/gatetest`, which would exist only to hold moved files.

### File-by-file map

| File | Subject | Goes to |
|---|---|---|
| `gatebounded_test.go` | `lib/gate-bounded.sh` | `scripts/gate` |
| `gatebudgets_test.go` | `lib/gate-budgets.sh` | `scripts/gate` |
| `gatemodulerunner_test.go` | `gate/run-module-tests.sh`, two Make recipes | `scripts/gate` |
| `gaterootshards_test.go` | `lib/gate-root-shards.sh` | `scripts/gate` |
| `gatescratchroot_test.go` | `lib/gate-scratch-root.sh` | `scripts/gate` |
| `loadawareworkers_test.go` | `lib/load-aware-workers.sh` | `scripts/gate` |
| `goconsumercheck_test.go` | `gate/go-module-consumer-check.sh` | `scripts/gate` |
| `timingbudget_test.go` | `gate/test-timing-budget.sh` | `scripts/gate` |
| `timingbudget_classes_test.go` | `testing-budget.json` against the tree | `scripts/gate`; the tree audit can go to `internal/devtool/repoaudit` instead (proposal 2) |
| `gatesurface_test.go` | `gate_shard_skip` in the generated shell lib | `internal/devtool/gatesurface`, renamed `shell_shard_skip_test.go` (that package already has a `gatesurface_test.go`) |
| `coverage_covstmt_audit_test.go` | `coverage/coverage-gaps.sh` over `dev covstmt` | `cmd/evener-dev`, beside `covstmt_test.go` |
| `scripts_agent_chrome_unix_test.go` | `ops/agent-chrome.sh` | `scripts/ops` |
| `scripts_merge_enqueue_unix_test.go` | `ops/merge-enqueue.sh` | `scripts/ops` |
| `golangcicachesweep_test.go` | `ops/golangci-cache-sweep.sh` | `scripts/ops` |
| `gitleaks_dist_allowlist_test.go` | `.gitleaks.toml` | `scripts/ops`, beside `gitleaks-scan.sh` |
| `scripts_fuzz_bisect_test.go`, `scripts_fuzz_oracle_audit_test.go`, `scripts_fuzz_shared_test.go` | `fuzz/*.sh` | `scripts/fuzz` |
| `packageimportpaths_audit_test.go` | `sdk/package-import-paths-check.sh` | `scripts/sdk` |
| `jstoolchainpins_audit_test.go` | `sdk/js-toolchain-pins-check.mjs` | `scripts/sdk` |
| `buildscripts_test.go` | four subjects | web and API preflights to `scripts/sdk`; the three `make -n` ordering tests to `make`; the two evener-dev release checks to `test/workflows` |
| `hooks_test.go` | `hooks/pre-commit`, `hooks/install.sh` | `scripts/hooks` |
| `disposablehub_recipe_test.go` | hub recipes in two docs, run through `e2e-lib.sh` | `scripts/e2e` |
| `e2eprovidersschema_audit_test.go` | the two e2e scripts' provider config | `scripts/e2e` |
| `runner_isolation_audit_test.go` | `lib/e2e-lib.sh` | `scripts/e2e` |
| `makelint_test.go`, `testscope_test.go`, `tools_gitleaks_retry_test.go` | Make targets | `make` |
| `ci_cache_delete_script_test.go`, `ci_cache_save_order_test.go`, `ci_dependency_review_test.go`, `ci_failure_artifacts_test.go`, `ios_workflow_test.go`, `release_workflow_test.go` | workflows and actions | `test/workflows` |
| `install_test.go` | installer | `test/install`, except `TestNativePreflightRefusesUnreadyInstalls`, which joins the other preflights in `scripts/sdk` and needs its environment and run helpers rewritten there |
| `install_fuzz_test.go` | `install.sh` | `test/install` |
| `getting_started_test.go` | first-task setup in `docs/getting-started.md` | `test/install` |
| `repofixture_test.go` | shared helpers | `internal/testfs` |

The native and web preflight scripts live in `scripts/native` and `scripts/web`. Testing all three preflights in `scripts/sdk` is a small misfit that saves two one-file packages.

## What breaks on a move

1. **Relative paths.** Almost every file names repo-relative paths, and many scripts run with the test's working directory. A `TestMain` that changes to the repo root keeps those lines as they are; it should set `PWD` too, as `t.Chdir` does. `timingbudget_test.go` already has the root's `TestMain`, so `scripts/gate` folds the two together. The two files going into existing packages do not get this: `cmd/evener-dev` has its own `TestMain` and `gatesurface` tests use `../../../` paths, so those two set the child's directory.
2. **The fuzz target must not use that `TestMain`.** Go's fuzz engine resolves `testdata/fuzz` against the working directory and re-runs `TestMain` in worker processes. `test/install` should resolve the root explicitly instead: the `os.Getwd()` calls in `install_test.go` and `install_fuzz_test.go`, plus `repoaudit.MakefileSources()`, which globs `make/*.mk` from the working directory and needs a root argument. `getting_started_test.go` shares that package and also reads `docs/getting-started.md` relative to the root, so it changes too.
3. **CI lane skipping: `test/install` must stay a whole-tree reader.** `install_test.go` must name `../..` in the same file as its `ls-files` call. `tests / root` and `fuzz` would survive losing it, because four hub tutorial tests also count as whole-tree readers. `race-root / rest` would not: on a change to agent tests alone, the root package is the only thing that reaches it today. After proposal 5, the tooling cell would depend on it as well.
4. **CI lane skipping: tests under `scripts/` and `make/`.** Everything there runs every lane (`everyLanePaths` in `lanes.go`). That errs on the safe side and costs little: at most 3 of the 48 commits above would have run more lanes.
5. **Tests that were serial with each other can now overlap.** Separate packages run side by side. I found no fixed ports or shared `/tmp` paths in the ops, gate, hooks and e2e files, but the load-sensitive ones (`gatebounded`, `gatemodulerunner`) will now compete with `TestInstallTarget`.
6. **Shard lists and gate surface.** Nothing to change for the move. `ROOT_SHARDED` lists only the hub and CLI, and the root `go test` takes its packages from `go list ./...`. No root test is named in `perTestCeiling` or `HubIntegrationRun`.
7. **Budget rows.** Remove `primeradiant.com/evener` from both maps and add a row per new package from the PR's own CI rows. A package without a row only warns, so a missing one does not block. Several of these packages compile Go in a child process, so `testing.md` asks for the larger of a warm and a cold-cache measurement.
8. **Fuzz registry.** `scripts/fuzz/fuzz-targets.txt:490` becomes `native:.:./test/install:FuzzInstallScript`.
9. **Docs and comments.** `docs/developing-evener/README.md:185` gives `go test -run PreCommitHook .`. `testing.md` names the root package at 1077, 1091 and 1422. Comments cite moved files in `run-module-tests.sh:37`, `gate-budgets.sh:17`, `gate-root-shards.sh:2`, `make/testing.mk:190`, `timingcompare.go:10`, `buildScripts.test.ts:47`, `sibling_test.go:188`, `gh_test.go:653` and `test/e2e/providers/providers_test.go:12`.
10. **Secret scan.** `.gitleaks.toml:73` allowlists `gitleaks_dist_allowlist_test.go` by an unanchored pattern, so it still matches in `scripts/ops`. Keep the file name.

Not affected: coverage floors (the root row is module-wide), `go build` and `go vet` (they use `./...`), and the script audits (they read only `.sh` files).

## Proposals, ranked

### package-boundaries-root-1. Move the 38 files beside their subjects (partial)
The layout and map above. The root ends with no Go files. Test names stay the same, proved with `scripts/ops/test-inventory.sh` (compare the sorted union of the new directories with the old root list). Most bodies stay the same too. The exceptions are the `test/install` files, the native preflight test and the two files joining existing packages. Risk: low to medium, mostly items 1 to 3 above.

### package-boundaries-root-2. Make the ceiling-name audit a lint check (partial, optional)
Move `TestTimingBudgetClassMapNamesMatchTheTree` into `internal/devtool/repoaudit` as a check, and its git-config regression test with it. `testing.md` already says a rule about the repository's own text belongs there, and `lint-repository` always runs. The helpers take a `*testing.T`, so this is a small rewrite. It is not a prerequisite for proposal 1 (see Refuted).

### package-boundaries-root-3. One home for the shared fixture writers (confirmed)
Add `WriteFile`, `CopyFile` and a run-at-repo-root `TestMain` helper to `internal/testfs`. They replace `writeTestFile`, `writeAuditScriptFixture`, `writeExecutable`, `writeExecutableFixture`, `copyRepositoryFile` and `repoScriptPath`. The kept version holds `syscall.ForkLock` across the write, which `writeAuditScriptFixture` does not. `overlayEnv` has one direct caller outside the installer tests (`buildscripts_test.go`); give that caller its own few lines. Other packages carry their own `ForkLock` writers; leave those alone here.

### package-boundaries-root-5. Give the tooling tests their own CI runner (partial: feasible, benefit unproven)
After the move, split `tests / root` the way the race lane is split: a `TEST_ROOT_PART` of `all` (local default), `product` or `tooling`, where tooling is `scripts/...`, `make`, `test/workflows` and `test/install`. It needs:
- a package filter in `run-module-tests.sh`, with its decision in `gate-root-shards.sh`;
- a third `tests-parts` matrix cell and its entry in the `cmd/evener-cilanes` catalog;
- its own Go cache kind, which `ci_cache_save_order_test.go` checks is saved;
- `test/install` still recognised as a whole-tree reader (item 3), which is what would run the tooling cell on every PR;
- a test that the shell list and the catalog agree, and that the parts cover every root-module package once.

What to expect: the move alone lets `go test` run these packages side by side, so the longest piece drops from the whole root package (258 to 310 s) toward `TestInstallTarget` (106 to 133 s). It will not shorten the lane, because the hub sets its length. The separate runner frees about a quarter of the lane's test CPU for the hub. I can't say how much sooner the hub would finish; compare `hub:build` and `hub:shards` before and after, and drop the split if they don't move. `install_test.go` never names a sandbox or bwrap, but nobody has run it on a runner without the enforcing sandbox that the root lane sets up.

### package-boundaries-root-6. Stop one benchmark file from running the agent lanes on every PR (confirmed)
`agent/execenv/gitignore_perf_test.go` names `../..` and calls `fs.WalkDir`, so the classifier treats `agent/execenv` as a whole-tree reader. PR #9334 changed two `appwire-client/typescript` files and still ran `race-modules / agent-1`, `agent-2` and `tests / nonroot`. `testing.md` says a TypeScript-only change skips them. No other agent test matches the whole-tree rule or names that tree. The walk is in benchmark code that no lane runs, so ignore walks inside `Benchmark` functions. With that file ignored, the Python port reaches no agent package for #9334's change. Add a `plan_test.go` case and update the rule in `testing.md`. This is the cheapest CI saving here and depends on nothing else.

### package-boundaries-root-7. Clear the needless top-level files

The [MV-10 decision](../ROADMAP.md#mv-10-clear-needless-top-level-files) supersedes the proposed moves below. The owning guides cover shipped behavior and Git retains the drafts.

| Entry | Finding | Action |
|---|---|---|
| `quota-wait-clean-spec.md` (401) | finished spec (stages landed in #6903, #6929, #6949), no references | move to `docs/superpowers/specs/` |
| `display-html.md` (165) | design doc, linked from one spec | move to `docs/superpowers/specs/`, fix that link and its own 40 repo-relative links |
| `.superpowers/sdd/` (2 files, 158) | agent scratch reports committed although `.gitignore` lists `.superpowers/` | delete, if Jesse agrees |
| `specs/` (34 files, 13,529) | a second spec tree beside `docs/superpowers/specs` (538 files) | move there, update 4 Go comments and the path in one plan |

Keep `LICENSE-kilroy` (shipped in the release archive), `UPGRADING.md` (linked from the README and site), `ABOUT.md` and `catalog-info.yaml` (project catalog), `.kata.toml`, `.golangci-appwire.yml`, `testing-budget.json` (14 files name it) and `testdata/` (fixtures shared by Go and TypeScript).

## PR-sized steps

1. Proposal 6 alone.
2. Proposal 3, plus the two moves into existing packages (`gatesurface`, `cmd/evener-dev`), and proposal 2 if wanted.
3. The `scripts/gate` move, with budget rows.
4. `scripts/ops`, `scripts/fuzz`, `scripts/sdk`, `scripts/hooks`, `scripts/e2e` and `make`, splitting `buildscripts_test.go`.
5. `test/workflows` and `test/install`, with the fuzz registry row, the root budget row removed and docs updated. Land after #8911 or rebase it.
6. Proposal 5 as an experiment, with before and after hub timings in the PR.
7. Proposal 7, any time.

Add one line to "Test File Layout" in step 5: a test for a script, target or workflow lives beside it, and the root holds no Go files.

## Refuted

- **"The ceiling-name audit would stop running on the PRs that break it, so proposal 2 must land first."** CI skips whole lanes, not packages. `tests / root` runs on every PR because four hub tutorial tests are whole-tree readers too (`tutorial_config_test.go`, `tutorial_daily_test.go`, `tutorial_extensions_test.go`, `tutorial_receipt_test.go`), and it runs every root-module package, including `scripts/gate`. The audit keeps running wherever it sits in the root module.
- **Proposal 4, let `_test.go` files under `scripts/` and `make/` skip lanes.** The "11 of 48 commits" behind it ignored docs, testdata and root config, which already run every lane, and counted files going to `test/`. The real ceiling is 3 of 48. That does not justify an exception to a simple, safe rule.
- **"Pure moves: test bodies stay the same."** False for `test/install`, the native preflight test and the two files joining existing packages.

## What to leave alone

- **The gate tooling and its tests.** Settled: nothing is deleted, and nothing here argues against that.
- **`run-module-tests.sh` as bash.** Porting it to Go would make its tests cheaper, but that is a design discussion and the move does not need it.
- **`timingbudget_test.go` (1,402 lines, 62 tests).** Under the 2,500-line guide. Move it whole.
- **`llm` and `agent` boundaries.** No root test bears on them.
- **The hub `main` package.** Its "revisit after W2-13" condition is met: B1 to B6 landed (#5419, #5423, #5424, #5428, #5475, #5477). `cmd/evener-hub` has 684 top-level test files (confirmed), so the question is due, but the root files are no evidence either way.

## Question for Jesse

Should the tooling packages stay in the `-race` lane? Their subjects are child processes that the race detector does not see, and `TestInstallTarget` is already skipped there by `-short`. Dropping them would lose race checks on the test code itself. I would drop them, but it reduces what a required lane covers.

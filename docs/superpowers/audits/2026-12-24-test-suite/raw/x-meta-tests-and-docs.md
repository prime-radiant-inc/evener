# Meta-tests and testing docs

Slice: `x-meta-tests-and-docs`. Read-only audit; no test, build or gate was run, so sizes are line counts and every net figure is an estimate.

## Health

The gate tooling is worth keeping, and its core tests catch real failures. The weight comes from three habits: tests of test helpers, a coverage-wave layer beside a good test file, and proving a Go contract a second time through bash. About 5,000 lines can go or fold with named survivors. `testing.md` is the main docs problem: 2,002 lines that AGENTS.md tells every contributor to read before touching a test.

No product defect was found.

## Inventory

| Area | Lines | Assessment |
| --- | ---: | --- |
| `internal/devtool` | 17,509 | `mergeq` is about 9,400 of it, 2,540 of that production |
| `internal/devtool/repoaudit` tests | ~700 | Healthy, for about 3,900 production lines and 37 checks |
| `cmd/evener-dev` | 14,155 | Shard tests are the bulk; many coverage-labelled files |
| `internal/maketargetsdoc` | 3,291 | About 860 production; 1,281 lines in three coverage-wave files |
| Root package tests | 13,730 in 39 files | Script, CI, install and gate policy in one package |
| Go AST or source-text tests in `agent` | ~1,900 | Mostly justified structural guards; one file tests other tests |
| TS tests that read Go source | 5 files | Justified wire-constant pins using a shared helper |
| Six testing docs | 2,815 | `testing.md` is 71% |

No copy-oracle, error-string or `time.Sleep` ratchet exists. Commit c508fa218c retired all three on 2026-11-21, which postdates the decision to keep an error-string allowlist. This report does not propose reviving them.

## Reading coverage

- **In full or nearly:** the six docs, `docs/developing-evener/README.md`, repo-audit tests, the maketargetsdoc coverage, edge and render tests, `timingbudget_test.go`, `timingcompare_test.go`, both covstmt suites, `deadline_audit_test.go`, `deadline_sweep_residue_test.go`, `session_emit_lock_guard_test.go`, `delegate_attention_guard_test.go`, `ci_cache_save_order_test.go`, `ci_failure_artifacts_test.go`, gatesurface tests, the small dispatch/scratch/procgroup coverage files, both `testmain_scrub_test.go` files.
- **Sampled:** `gh_test.go` (fixture machinery and its test), `mergeq_test.go` (fakes and the confirmation cases), `scripts_merge_enqueue_unix_test.go`, `agentshards_coverage_test.go` (first 760 lines plus the name list), `gatemodulerunner_test.go`, `ci_dependency_review_test.go`, the TS Go-source pins, the import-rewriter script and its test, `hubtestenv.go`.
- **Names or declarations only:** `buildscripts_test.go`, `makelint_test.go`, `hooks_test.go`, `loadawareworkers_test.go`, `golangcicachesweep_test.go`, `gatebounded_test.go`, `gatebudgets_test.go`, `release_workflow_test.go`, `ios_workflow_test.go`, `maketargetsdoc/main_test.go`, agentshards gaps and edges.
- **Not opened:** `install_test.go`, `shardplan_test.go`, agentshards e2e and signals, `testredundancy` tests, `package-test-files.test.mjs`, the appwirets and appwireswift emitters, `gitleaks_dist_allowlist_test.go`.

## Findings

### 1. mergeq tests its own fixture directory (high, over-testing, about -1,100)

`gh_test.go:51-650` is about 600 lines of test-only path-trust code: base candidates, ancestor ownership, Linux and Darwin ACL parsing. `TestMergEQFixtureBaseIsTrustedAndExecutable` (`gh_test.go:1443-1940`) spends another 500 lines and 10 subtests on that code alone. Neither has a production subject. `testing.md:51-53` bans testing test-only helpers, and `:285-290` says nothing tests the tests.

The comments give two reasons: a noexec TMPDIR, and another local user swapping an ancestor directory. The shared `orphanpipetest.New` already runs scripts from `t.TempDir()`, so mergeq guards against something the rest of the suite accepts.

Fix: use `t.TempDir()` in the 25 or so real `gh` cases, delete the machinery and its test, and drop `orphanpipetest.NewIn` if mergeq is its last caller. Keep `writeExecutable` and `pidGone`. Survivors: the existing gh client cases. Proof: seed mutations in `gh.go` (drop the process-group kill, ignore the exit status, skip the drain bound) before and after; the same cases must fail. Cost: on a noexec TMPDIR these cases fail with an exec error.

### 2. The timing-budget contract is tested again through bash (high, duplicate-tests, about -800)

`timingbudget_test.go` has 62 tests in 1,402 lines. Most launch `bash scripts/gate/test-timing-budget.sh`, which forwards to `timing-compare`; reading the tables gives about 165 launches. `cmd/evener-dev/timingcompare_test.go` pins the same comparator in process.

Duplicates and survivors:

| Root cases | In-process survivor |
| --- | --- |
| CPU budget failure `:133` | `TimingCompareFailsCPUOverBudget` |
| Unit ratio warning `:1348` | `WarnsOnStaleUnitBudgets` |
| Contention pass, gross wait `:1317-1335` | `TimingCompareWallBackstop` |
| Slowdown and outlier `:1232-1260` | `ForgivesUniformSlowdown` |
| Ceilings `:352,421,442,464,487` | `TimingCompareCeilings` |
| Malformed budgets `:545-1172` | `TimingCompareMalformedBudgets`, plus missing rows |
| Empty or missing budget `:860-969` | `NoBaselineAlwaysExitsZero` |
| Missing CPU row `:1336` | `BrokenMeasurement` |

Move these unique cases in process as rows: `:223,310,327,405,510,531,617,666,1264,1276,1361,1374,1390`, plus one set of bare, check and bless postures.

Keep through the shell: missing measured file `:376`, CI-only strictness `:651`, one case each for flag forwarding, bless output `:270,279`, `GoTestExecSurvivesASpace :288`, `TimingTSVLibParsesFromAnyDirectory :1210`, the parse helper `:152`, and the checked-in budget checks `:1178,1195`.

Also delete the "Traceback" assertions (`:762`): they guard a Python tool that no longer exists. Proof: mutate each comparator rule in `timingcompare.go`, and drop each forwarded flag in the script.

### 3. maketargetsdoc has a second suite from a coverage wave (high, duplicate-tests, about -1,100)

`main_gaps_test.go` (1,046 lines, 72 tests), `main_coverage_test.go` (115, 8) and `main_edges_test.go` (120, 6) sit beside `main_test.go`, `render_test.go` and `makefile/parse_test.go`. The first ends with an unused-import guard, `var _ = fmt.Sprintf`.

- `ParseFamily*` cases test the `makefile` package from the wrong package. Their survivors in `parse_test.go` cover blank-line separation, missing annotation, target-specific variables, dangling blocks, orphan continuations, malformed hash spacing, plain comments, all four fields and file order.
- Render and rewrite cases have stronger exact-output twins in `render_test.go`.
- Three pairs inside the wave are the same: `FamilyFilesNonIsNotExistError`/`FamilyFilesReadDirError`, `FilesWithSuffixNonIsNotExistError`/`FilesWithSuffixReadDirError`, `CheckOrphanRegionsFilesWithSuffixError`/`CheckOrphanRegionsReadDirError`.

Fix: move `NonCommentLineSeparatesBlock`, `DirectiveWithPendingBlock`, `BlockWithoutSummary`, `EmptyInput`, `HasFields` and `RuleShape` into `parse_test.go`, keep one of each read-error pair, then delete the three files. The `main_test.go` twins were matched by name only (`:119-219`, `:256`), so read those bodies before deleting. Proof: mutate each reject branch in `makefile/` and `main.go`.

### 4. testing.md is a 2,002-line reference used as a guide (high, docs, about -500)

It mixes policy, CI cache internals, gate shard layout, live SSH setup, timing-ratchet operation, frontend fixtures, native bundles and single-test anecdotes. AGENTS.md points every test change at it. It was 1,512 lines on 2026-11-01.

Drift found:

- `:547-561` says `merge-approval-gate` is lint, build and the full root test. The generated row at `:1992` also lists the timing budget, hub integration, native and API package tests.
- MCP end-to-end instructions appear twice (`:359-385`, `:1822-1836`).
- `:1262-1467` carries issue numbers, old behavior and dated measurements, against the evergreen rule.
- `:1547-1561` is a note about one PDF fixture.

Proposed layout:

| File | Content | From `testing.md` |
| --- | --- | --- |
| `testing.md`, 200-250 lines | Guide below, plus the generated table | 1-120, 137-304, 1837-1976 condensed; 1977-2002 |
| `web-testing.md` | Setup boundary, store and navigation fixtures, browser E2E | 755-986, 1469-1494 |
| `ci.md` (new) | Lanes, shards, scratch, caches, timeouts, gate phases | 547-754, 1006-1260 |
| `test-timing-budget.md` (new) | Ratchet, bless procedure, ceilings | 1262-1468 |
| `live-tests.md` (new) | SSH, MCP, provider, privilege-drop, seatbelt, disposable hub HOME | 121-136, 401-545, 1768-1836 |
| `agent-test-fixtures.md` (new) | Real worktrees, driving turns, hub seeding, single consumer | 1611-1767 |

Outline for the short guide: which command to run; where a new test goes; what to test and at which boundary; copy is not an oracle; waiting without sleeping; parallel and process-global state; a table of existing kits (`testwait`, `gittest`, `orphanpipetest`, `sandboxtest`, `hubtestenv`, `agenttest`, `connectionTestUtils`); deleting a test; links.

Constraints: `stemToDoc` (`internal/maketargetsdoc/main.go:23`) requires the testing table to stay in `testing.md`. Preserve `#copy-is-not-a-test-oracle` (AGENTS.md, `web-testing.md:29`, `system-prompting.md:182`) and update `building.md:5` and `:41`. Update code comments that cite sections by name.

### 5. mergeq has 23 one-off fake clients (medium, duplicate-helpers, about -800)

`mergeq_test.go` declares the base `fakeClient` (`:28`) and 23 variants or independent clients from `:151` to `:2629`, most with their own clock literal. The fixed test date appears 39 times. `fakeClock` (`:14`) copies its instant, which is why cases rebuild it.

Fix: give `fakeClient` per-call hooks for status and enqueue and a pointer clock, then fold the recheck, confirmation and refresh families into tables. Keep every scenario as a named row. Proof: mutate the allowance, recheck and confirmation-deadline branches in `mergeq.go`. Do this after finding 1.

### 6. Shard failure-replay tests are 40-odd hand-built logs (medium, organization, about -450)

`cmd/evener-dev/agentshards_coverage_test.go` has 63 tests in 1,369 lines. From `:212` nearly all test one log-excerpt function, each with its own log and a loop of `strings.Contains`. The first 200 lines give `envPositiveInt` five tests and `fileHasContent` four.

Fix: `surveyreplay_test.go` with one table of name, input log, block limit and exact output lines. Exact lines are a stronger oracle, because they catch reordering and extra output. Fold env and file helpers into tables with their siblings in the gaps and edges files. Proof: change `surveyContextBefore`, the sibling-ownership rule and the overlap rule.

### 7. Two tests read other tests' source (medium, over-testing, about -205)

`agent/deadline_sweep_residue_test.go` (200 lines) greps `session_model_test.go` for 5s and 10s bounds, and counts `<-fired` receives inside `TestProgressTimerFiresPeriodically`, using a hand-written Go brace scanner. Its header still says the tests "FAIL RED today". It has bent the code it watches: `job_watch_events_test.go:766-770` says three receives are unrolled so the guard can count them.

Survivors: `TestNoBareWallClockDeadlineInAgentTests` for unexplained bounds, and `TestProgressTimerFiresPeriodically`, which already needs three fires. Delete the file and put the receives back in a loop. What is lost: a ban on 5s or 10s bounds that carry a TRIPWIRE comment, in one file. Proof: make `startProgressTimer` fire once; the timer test must fail.

### 8. TestMain environment scrubbing is copied, guarded by source greps, and has drifted (medium, missing-kit, about -90)

`cmd/evener/testmain_test.go:22-40` and `cmd/evener/internal/launchcheck/testmain_test.go:14-32` carry the same list and function as `hubtestenv.go:35`. Both say they mirror the hub. The hub's retired list has `EVENER_HUB_ADDR`; the other two do not. The two cloned `testmain_scrub_test.go` files grep for `envvars.All()` and pass despite that drift.

Effect: an exported `EVENER_HUB_ADDR` survives into those two packages' tests. I did not establish that any test there fails because of it.

Fix: put the retired list and a scrub function in `agent/sandbox/sandboxtest`, which already owns `Redirected` and is imported by the hub and CLI rigs. Three callers use it; delete both grep tests. Test it once by setting each name and asserting it is gone. Proof: remove a name from the shared list.

### 9. A finished one-time import rewriter still has a 471-line suite (medium, dead-code, -931)

`scripts/sdk/rewrite-package-imports.mjs` (460 lines) calls itself "the one-time rewrite, not a gate". Only its own test references it. Last commit 2026-09-18. The standing check is `make lint-package-imports` (`make/linting.mk:298`).

The ruling that no gate tooling is deleted does not cover it, since it is a codemod, but **Jesse should confirm**. Delete both files and `namesBindings` in `module-specifiers.mjs:187`, whose only caller is the rewriter. Keep `module-specifiers.mjs`, which has other callers. Proof: add a path-spelled import and check that the lint fails.

### 10. Coverage numbers have no routine publisher (medium, coverage-tracking, about +60)

`coverage-floors.txt` last changed 2026-09-26. `.github` contains no mention of coverage. The local command exists and covers ten rows (nine Go modules and `web` at 96.1). Nothing tells a reader whether those numbers still hold. There is no mobile-native row and no Swift row.

Fix: one scheduled or manual CI job that runs the existing `coverage-floor.sh`, writes the table to the job summary and uploads it. Report only, in line with the ruling that the floor is not a protected gate. Document in `coverage.md` that native and Swift are unmeasured. Correct the stale command names while there: comments say `evener dev covstmt` and `evener dev coverage-floor`, but the dispatcher is `evener-dev dev covstmt` and the floor is a shell script (`covstmt.go:3,44`, `gatesurface.go:63`, `make/coverage.mk:20`, `coverage-floor.sh:13`, `coverage-gaps.sh:21,26,29`, `test-timing-budget.sh:10,127,180`). `gate-surface-lib.sh:7` is generated from `gatesurface.go`.

### 11. agent-test-serial-prefix.md is a dated measurement (medium, docs, -150)

Its analysis rests on 410 serial and 2,364 parallel tests. `agent/*_test.go` now has 9,512 top-level tests. The October debt audit already found it citing a test that does not exist (`:107`). Move its lasting lessons (screen helpers transitively, prefer package seams to process globals) into the parallel section of `testing.md`, delete the file, and update `README.md:51`.

### 12. The root package is a catch-all for script tests (medium, organization, 0)

39 files and 13,730 lines share `package evener_test`: install, git hooks, CI YAML, gate runners, caches, preflights, merge launcher. `testing.md:1091` says root tests count as whole-tree readers, so a TypeScript-only change still runs them.

Fix: move them by topic into test packages near their subject: `scripts/gate`, `scripts/lib`, `scripts/ops`, `scripts/hooks`, a CI policy package, and `install`. Each needs a repo-root helper, because paths are relative to the root working directory. Update the lane classifier in `cmd/evener-cilanes` and `testing-budget.json` in the same change. Do it last, after findings 2 and 14 shrink the files. Risk: a wrong classification would skip tests, so check the lane output for a script-only and a TS-only diff.

### 13. The merge launcher's shell has outgrown glue (medium, organization, about -400)

`scripts/ops/merge-enqueue.sh` is 263 lines with 806 lines of root tests (`scripts_merge_enqueue_unix_test.go`, 16 tests), largely about signals, process groups and scratch ownership. The Go side tests the same class of behavior in mergeq. `testing.md:300-304` says logic belongs in Go. `HelpPrintsTheContract` (`:177`) and `RefusesAMissingHelper` (`:203`) assert on wording.

Fix: move signal and scratch ownership into `evener-dev dev merge-enqueue`, using the existing `procgroup` and `scratch` packages, and leave build and exec in shell. Keep one shell test each for exit pass-through and signal forwarding. This keeps the tool. Risk: this path merges PRs, so move one behavior at a time.

### 14. Workflow YAML readers repeated across five files (medium, duplicate-helpers, about -80)

Each declares its own structs: `ci_cache_save_order_test.go:53-107` and again at `:523-535` and `:633-646`, `ci_failure_artifacts_test.go:14-45`, `release_workflow_test.go:116-162`, `ios_workflow_test.go:121`, `cmd/evener-cilanes/lanes_test.go:31`. Share one typed reader for workflows and actions across the root files. The assertions themselves are good: several run the workflow's real jq, awk and bash.

`TestAgentRaceLanesShareOneCacheKind` (`:283-298`) and `TestGoCacheRestoreTriesTheFallbackKind` pin a transition cache kind, `race-agent-2`, needed only until the shared kind was first saved on main. Remove the fallback with its assertions once the live cache list shows `race-agent` saved. I did not check that list.

### 15. Gate-surface constants are pinned several times (low, duplicate-tests, about -75)

`TestShellLibMatchesGeneration` compares the generated shell file byte for byte, so the three `TestShell*MatchesGoConstant` tests in `drift_test.go` cannot fail alone. In `gatesurface_test.go`, `TestFuzzTestSkipNotEmpty` and `TestFuzzTestSkipContainsKeyPatterns` are weaker than `TestFuzzTestSkipCompilesAndSkipsOnlyFuzzFamilies`. Delete those five and the helper `shellSingleQuotedVar`. Keep `TestTestRunSelectsRealTestNames`, the budget check and the root `gate_shard_skip` tests, which run the shell function. Proof: hand-edit the generated file.

### 16. Coverage labels in names, and thin dispatch files (low, organization, about -60)

AGENTS.md bans coverage labels in test names. In this slice: `cmd/evener-dev/{agentshards_coverage,agentshards_gaps,agentshards_edges,main_coverage,main_covtest,shardplan_gaps}_test.go`, `bin/dispatch_covtest_test.go`, `internal/maketargetsdoc/main_{gaps,coverage,edges}_test.go`, `covstmt/covstmt_gaps_test.go`, `scratch/scratch_{coverage,gaps}_test.go`, `procgroup/procgroup_gaps_test.go`.

Fold each into its subject's file. `TestDevUsage` only checks that usage is non-empty; `TestRunRejectsMissingAndUnknownSubcommands` covers it. `TestDispatchRejectsMissingSubcommand` and `TestDispatchRejectsUnknownSubcommand` repeat that contract through a built binary and match wording; keep one built-binary exit-code case. Drop comments that cite source line numbers, such as `procgroup_gaps_test.go:5`.

### 17. covstmt still imitates a deleted Python script (low, over-testing, about -150)

The gaps report tests pin Python `repr` escaping (`TestPyReprMatchesPython`, `TestCovstmtGapsInMatchesRunesNotBytes`). Nothing reads that format but people. Use Go quoting, delete the port and its tests, fold the four usage-error tests into a table, and move the two overflow cases from `covstmt_gaps_test.go` into `TestBlocksReaderRejectsOutOfRangePosition`. Keep `TestCoverageGapsScriptReportsFixture`, which covers the script end to end.

### 18. Audit tests that cannot fail or copy production (low, weak-oracle, about -120)

- `timingbudget_classes_test.go:171-214` asserts names are absent from the budget. `TestCrossCompileWindows`, `TestInstallHomeGeneratedHome` and `TestInstallFailsWhenABinaryCopyFails` no longer exist, so those rows guard nothing. The grep-formatting test near `:125` tests the file's own helper.
- `repoaudit/recursivedelete_test.go:14` reimplements the audit loop in test code, so a bug in either production loop goes unseen. Drive the two audits with fixtures, or have both call one shared loop.
- `repoaudit/runbookisolation_test.go:12` tests Windows separators, which AGENTS.md says to skip. Delete it (-21).
- The three `TestEveryRuleHasARecipe*` clones in `makefiletargets_test.go` fold into one table.

### 19. Agent source audits repeat their setup (low, organization, about -170)

The guards themselves are justified. `session_emit_lock_guard_test.go` protects against a silent daemon hang and explains why no behavior test can. `deadline_audit_test.go` is the only check on tight test deadlines. Keep both.

`deadline_audit_test.go:59-300` has 11 near-identical fixture tests; fold them into one table of body and expected finding. `steering_kind_coverage_test.go:22-45` repeats `agentSourceFiles` (`session_emit_lock_guard_test.go:344`) line for line; call the helper.

### 20. Test comments carry history (low, docs, about -300)

A grep finds 52 lines citing issue, kata or PR numbers in the root, `cmd/evener-dev` and `internal/devtool` tests. In `gh_test.go` and `mergeq_test.go`, 1,605 of 5,840 lines are comments. AGENTS.md puts history in commit messages. The comment at `timingbudget_test.go:498-510` is attached to the wrong function, and the header of `test-timing-budget.sh` describes retired budget classes. Trim comments to the invariant while doing findings 1, 2 and 5; do not open a separate sweep.

## Checked and left alone

- TS tests reading Go source (`errors`, `warnings`, `wireLimits`, `delegateDetails`, `steeringNotifications`) catch cross-language drift and mostly share `testing/goConstants.ts`.
- `agent/sandbox/fixture_home_audit_test.go`, `harness_context_derivation_test.go` and `delegate_attention_guard_test.go` each state a reason a behavior test falls short.
- `gatemodulerunner_test.go` runs the real runner on tiny real modules and refuses a zero-test run. This is the model for script tests.

## Recommended sequence

1. Findings 1, 3 and 7: deletions with clear survivors, separate PRs.
2. Finding 2: move unique timing cases in process, then delete the shell duplicates.
3. Findings 4 and 11 together; 10 separately.
4. Findings 5 and 6.
5. Finding 8, and 9 once Jesse confirms.
6. Findings 14 to 19 as small folds; 20 rides along.
7. Finding 13, then 12 last.

Each deletion PR records its seeded mutations: the named survivor must fail with the mutation in place and pass without it.

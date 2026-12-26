# Gaps in the test-suite audit

Jesse, this is a check of `SYNTHESIS.md` and `ROADMAP.md` against the raw reports and the source. No tests, builds or mutations were run.

**Verdict:** the plan is usable, and its arithmetic holds. `ROADMAP.md` and `SYNTHESIS.md` have since been corrected, and section 3 says what changed. Line numbers and totals quoted below are from before the corrections. Points 1 to 4 are corrected. Point 5 is still open, as follow-up item AU-01. The original list:

1. The coverage "before" rule is broken by the plan's own dependencies (section 3.1).
2. The agent task-store item, AP-F1, would drop the only ordinary test of a task with two dependencies, unless a port is added (3.3).
3. GO-B4 and FZ-01 list for removal fuzz targets that other parts of the audit say to keep (3.3).
4. AP-E1, GO-B7 and HB-13 leave out steps their own findings require (3.3).
5. iOS was mostly inventoried, not audited. It holds 14,364 lines of hand-translated TypeScript tests that no report mentions (2.1).

## 1. Areas covered thinly

Taken from each report's own read-coverage notes, plus a check for files its slice never names. Abbreviated names make that check overcount, so the file counts are upper bounds.

| Area | What was not read | Source |
|---|---|---|
| iOS kit and UI tests | Up to 102 of 151 files (12,867 lines) in one slice and 58 of 118 (10,483) in the other. 317 UI test bodies. Determinism: "Swift was not opened". Cross-layer: "inventory only" | `ios-swift-1`, `ios-swift-2`, `x-never-run`, `x-determinism`, `x-cross-layer` |
| Fuzz target bodies | Most of about 440. The report calls its own -3,000 figure "low confidence" | `x-fuzz-and-programs` |
| Hub root, small files | Tutorial, speech, spawn-nice and voice files: function list or grep only (up to 55 files, 7,632 lines) | `hub-root-rest-3` |
| Hub app RPC and threads | session_document, mutation_receipt, roster_caps, speech, skill_dirs and others; about 24 relay/auth files; most of `hub-app-rest` | `hub-app-rpc`, `hub-app-threads-relay-auth-2`, `hub-app-rest` |
| Agent root | memory, file attachments, atif, MCP, web fetch, workspace, provider images, project docs: function inventory only | `agent-root-rest-1`, `-2` |
| Agent delegates and session goal/retirement | About 24 delegate files by pattern scan; up to 33 of 78 goal/retirement/activity files (12,354 lines) | `agent-delegate-resource-attention`, `agent-session-goal-retirement-activity` |
| Agent execenv and internals | Seven benchmark files and about 20 topics; context-manager live evals were sampled | `agent-execenv-sandbox-1`, `agent-internal-1`, `-2` |
| Go support packages | acpdiag, acplaunch, acpbridge, acpinstall, bundled, repoaudit, gatesurface, shardrun, httpguard | `go-rest-2`, `go-rest-3` |
| LLM | tokenauth, stream tool state, registry prune/derive/env/write, small token-count files | `llm-3` |
| Transcript index and hubcore | 25+ transcriptindex/apptranscript files by name only; remotecache, past-index and state files | `server-appwire-internalapp-2`, `hub-internal-hubcore-appsource-2` |
| Web | Up to 105 of 184 widget/dev/e2e files (9,984 lines); hydration, navigation and retirement stores; large ranges of useTranscriptScroll | `web-widgets-dev-e2e-rest`, `web-stores-1`, `-2` |
| Native and TS client | Small files, tool evidence and tool-call text | `native-rest-*`, `appwire-client-ts-3` |

Treat roadmap totals for these areas as incomplete.

## 2. Five spot checks

### 2.1 iOS tests hand-copy the TypeScript tests (medium, missing shared vectors)

- **Evidence:** 33 files, 14,364 lines, under `ios/Packages/EvenerKit/Tests/EvenerCoreTests/` have "Translated from" or "Port of" a `.test.ts` header. Examples: `Thread/ThreadReducerTests.swift:6`, `Thread/ThreadHistoryTests.swift:5`, `Composer/AskQuestionsTests.swift:6`, `Transcript/TranscriptProjectorTests.swift:6`.
- **Problem:** nothing signals when the TypeScript source moves. Five commits touched the TS projector or its test after the Swift port's last change (bdb27f3667, 2026-12-07). Most look like performance work, so I have not shown any behavior drift.
- **Fix:** for pure rule tables, record shared cases and replay them on both sides. `Thread/ThreadFixtureReplayTests.swift` already does this with the TS client's recorded fixtures. No line saving is claimed.

### 2.2 The lost-warning lead, CL-05, also applies to iOS (medium, unreproduced product lead)

- **Evidence:** `applyWarning` in `ios/Packages/EvenerKit/Sources/EvenerCore/Thread/ThreadReducer.swift` (from line 338) mints no item for a versioned model. `ThreadHistoryTests.swift:881` pins that. The Swift comment says versioned models show warnings as overlay notices; I did not trace whether that notice exists. The TS client has the same rule at `appwire-client/typescript/reducer.ts:706`. The hub sends a warning at `cmd/evener-hub/app_rpc.go:1852`.
- **Fix:** add iOS to CL-05's scope and trace the overlay path first. If the warning is lost, the Swift test pins the bug and must change with the fix.
- **Status: corrected.** CL-05 covers iOS.

### 2.3 Tutorial tests in the hub package (medium, slow and partly duplicate)

13 files, 3,458 lines.

- **Same journey in two CI jobs:** `TestTutorialConfigEffectiveLaunch` (`tutorial_config_test.go:24`) and `TestTutorialExtensionEffects` (`tutorial_extensions_test.go:28`) call `runTour` for configuration/cli and extensions/cli with no opt-in. `docs.yml` runs all four scenarios on both surfaces through `TestTutorialTours`, on pull requests. The extensions test took 5.33 s and 7.39 s in CI logs, over the 3 s per-test ceiling.
- **Fix:** keep one owner per journey. Before removing the default-suite copy, confirm the docs job is required for merge and record the coverage change, since the docs job may not feed coverage.
- **Tests of test helpers:** 12 tests, 411 lines, mostly check tutorial scaffolding: for example `TestTutorialCheckpointRejectsFailedEvidence` (`tutorial_tours_test.go:22`), `TestTutorialReceiptOracle` (`tutorial_receipt_test.go:25`), `TestTutorialDriverActionData` (`tutorial_driver_test.go:10`). `testing.md` bars tests of test-only helpers, while `areas/hub-go.md:484` says to keep the oracles. That conflict needs a decision.
- **Keep:** `TestTutorialProviderDiscoveryOwned` and `TestTutorialChildScratchOwnership` (`tutorial_support_test.go:32`, `:81`) also run the real registry and sandbox sweep. Name survivors before removing either.
- **Status: added as HB-46.** The helper tests wait for decision 13. HB-46 names 13 tests, 442 lines: 12 helper tests (363 lines) plus `TestTutorialConfigRunningIdentityBeforePromptSave`, which starts a real hub and daemon and needs its own decision. I could not reproduce the 411-line figure.

### 2.4 Token-count replacement tests (medium-low, duplicate and one weak check)

- **Duplicate shape:** `llm/token_count_replacement_test.go:130` (chat, responses) and `llm/token_count_replacement_native_test.go:93` (anthropic, google) test one rule over four protocols. So do `:217` and native `:166`. Their catalog builders (`:15` in both files) are near-identical.
- **Fix:** two four-protocol tables, about -150 lines. Keep the Stream, CountInputTokens and catalog checks that only the OpenAI pair has. Proof: make one protocol price the discarded catalog; only that row fails.
- **Weak check:** at `:49` the substituted list is checked only with `got == 9_999`. Any other wrong price passes. Compare with the size of the emitted list.
- **Status: added as GO-E13.**

### 2.5 Feedback plugin and native cache bridge (low, mostly sound)

- `internal/bundled/evener_feedback_plugin_test.go` (759 lines) embeds an approximately 85-line Python driver in a Go string. Its secret, dry-run and repo checks are real. Move the driver to testdata; keep the tests.
- `mobile-native/src/hubWeb/transcriptCacheBridge.test.ts` and `cmd/evener-hub/frontend/src/stores/iosSQLiteTranscriptCache.test.ts` share pasted fixtures. That is two callers, so leave them.

## 3. Roadmap check

### 3.1 Order

There are no cycles, unknown dependencies, or wave or lane inversions. One rule is broken.

`ROADMAP.md:107` says CV-03 lands before the large replay and coverage-wave deletions. These Wave 0 items match that description and do not depend on CV-03, even indirectly: **AS-08 to AS-15, FZ-01, GO-B2, GO-B7 and GO-B12**. Add the dependency, or require a one-off "before" report in each PR.

Another 11 deletions of 300 lines or more also lack it: AP-E1, AP-E2, AP-F1 to AP-F3, GO-B8, GO-B9, GO-B11, GO-B13, CL-26 and PE-01. The agent ones (AP-*) should get it too. GO-B8 and PE-01 are fine without, since they remove tooling and its tests.

**Status: corrected.** Every item named here now depends on CV-03, except GO-B8 and PE-01. A recheck found no cycles and no wave or lane inversions.

### 3.2 Totals and registries

- **Adds up** (before the corrections): 327 items, 696 PRs, net -218,294. Wave and lane totals match. Item and row sums differ by at most 2 lines. **Status: updated** to 330 items, 701 PRs, net -218,682.
- **Prompt-arm harness (PE-01, -2,200):** `SYNTHESIS.md` decision 4 says it is "not in the total". The roadmap total includes it. **Status: corrected.** Both files now say which totals include it. The same goes for PE-02 (-100).
- **Gated lines:** `SYNTHESIS.md` says about 4,800; `ROADMAP.md:11` says -8,468. The second figure also leaves out WB-17 (-1,155), which is partly gated. **Status: corrected.** Both files say -8,910, plus part of WB-17. The rise is the gated part of HB-46.
- **Import rewriter:** quoted as -945 in places. The files total 931 lines, which is what WB-03a says. **Status: corrected** in `ROADMAP.md` and `SYNTHESIS.md`. `areas/cross-cutting.md` keeps its original estimate.
- **CL-04:** says one PR, but its steps describe a second. **Status: corrected** to two PRs. The second has no line estimate.
- **Survivors:** every named Go survivor exists today except `TestValidateLaunchPath` (HB-08) and `TestUpdateMetaConcurrentWithRebuildIsRaceFree` (HB-07). Both are names the items create by renaming. **Status: no change needed.**
- **Double-listed registry rows:** several fuzz rows appear in two items, such as `FuzzEvalLifecycleProgram` (AP-D5, AP-F3), `FuzzCmdutil*` (GO-B3, GO-G6) and the three persistence targets (AS-14, FZ-01). Name one owner for each. **Status: corrected.** `ROADMAP.md` has an owner table. The registry lists were also broader than the findings: they named every target in the cited files, including real fuzzers. The roadmap now says they are not removal lists, and names the targets to keep in GO-B2, GO-B3, GO-B4, HB-10, AP-D4 and FZ-01.
- **Seed corpora:** the registry lists omit committed corpus directories for targets in AS-12, AS-13, FZ-01, HB-07, HB-10 and GO-B2. FZ-02 cleans up only files already orphaned. Add "delete `testdata/fuzz/<Target>` when the target goes" to Recipe D. **Status: corrected.**

### 3.3 Ten items checked

| Item | Survivor | Verdict and fix | Status |
|---|---|---|---|
| AP-F1, agent task/profile/transcript twins (-3,260) | Partly | **Fix first.** `agent/task_store_test.go:1206` is the only ordinary test where one task needs two dependencies. The proposed survivor, `agent/task/task_store_test.go:598`, uses one. Treating any satisfied dependency as enough (`agent/task/task_store.go:587-594`) would pass the ordinary tests; I did not run `FuzzTaskStore`'s seeds against it. Also port omitted `depends_on` (`:1347`), IDs continuing after reload (`:320`), skipping in-progress tasks (`:1255`), and session scoping | **Corrected.** All five cases are port-first, with a mutation for each |
| AP-E1, API-log reader (-2,600, gated) | Real, extension planned | Dead-code claim holds. Files missing from the list: API-log cases in `session_tools_transcript_branches_test.go`, plus `apilog_read_covtest_test.go`, `apilog_page_bench_test.go` and `apilog_envelope_size_test.go` | **Corrected.** Also added two the check missed: `retained_apilog_covtest_test.go`, which will not compile without the reader, and a third scenario card |
| GO-B7, make-target docs tool (-1,000) | Real | Steps omit the verifier's port-first list. Most important is the `RuleShape` table (`internal/maketargetsdoc/main_gaps_test.go:1003`), because `internal/devtool/repoaudit/makefiletargets.go:24` also uses that function | **Corrected** |
| GO-B8, merge-queue fixture checker (-1,110) | Real | Sound. Add `gh_drain_unix_test.go`, which uses `fixtureExecDir` | **Corrected** |
| HB-13, tests of test-only cleanup (-1,915) | Real | Steps omit the helper's other hooks: `app_host_deploy_e2e_test.go:951`, `:982`, and the `managerCleanupServeHelperEnv` branch in `testmain_test.go` | **Corrected** |
| GO-A6, turn-rule fake (-360) | Real | Sound, and correctly placed before DF-03 | No change needed |
| HB-07, hubcore scenario wrappers (-295) | Real after rename | Order is right. It keeps `FuzzHubcorePersistFS`, but **FZ-01's removal list includes it**. FZ-01's steps cover only the jobstore fuzzer, so trim its lists | **Corrected** in FZ-01, which now covers the jobstore fuzzer only (-170). `FuzzSessionLogPersistence` has no owning item |
| AS-10, jobs replay (-1,360) | Not checked line by line | Its four files total 1,771 lines, leaving about 400 for ports. Needs CV-03 | **Corrected.** Port list and CV-03 added |
| KT-02, remaining channel waits (-3,250, 8 PRs) | Not a deletion | Size agrees with the finding. It names only `testwait.go`, with no package per PR, so lane conflicts cannot be checked. Add the package list | **Corrected.** One row per PR, with packages and site counts |
| GO-B4, `cmd/evener` coverage files (-1,670) | Must be converted first, and says so | **Contradiction:** it lists `FuzzRegistrationSessionID` for removal; finding `evener-cli-1` 7 says to keep it. The target, at `cmd/evener/internal/rvreg/fuzz_test.go:39`, checks real input | **Corrected.** It also keeps `FuzzRegistrationLifecycle`, which another finding relies on |

Also seen: **CL-26, "Delete the chunk view" (-470)**, overstates. `pendingTextJoined` from that file is used in production at `appwire-client/typescript/transcriptItems.ts:5`. Keep it, and add `index.ts`, `transcriptItems.ts`, `tokenFlood.bench.ts` and `tsconfig.build.json` to the file list. **Status: corrected.** The item now reduces the file to `pendingTextJoined`.

## 4. Categories missed

| Category | Size | What is missing |
|---|---|---|
| Swift copies of TS tests | 33 files, 14,364 lines | No mention anywhere (2.1) |
| Skipped tests | 942 `t.Skip*` calls in Go tests | No list of which skip in CI, or why |
| Lint exemptions for tests | 434 `nolint` in Go tests; `.golangci.yml:158-163` turns off errcheck, bodyclose and noctx for tests | `nolint` is never mentioned. The errcheck exemption hides the discarded results in theme 3 |
| Benchmarks | 142 functions, about 40 files | I found no script, make target or workflow that runs them. No keep-or-delete decision |
| Clean test output | Unknown | Your rule is pristine output. The web suite has a console guard (`cmd/evener-hub/frontend/src/testSetup.ts:37-50`). Go and native were not checked |
| Seed corpora | 1,471 committed fuzz seeds | Only orphans were reviewed; no check for redundant seeds |
| Scenario cards | 128 files, 18,259 lines | Form was checked; overlap with automated tests was not |
| Coverage holes by product risk | n/a | Accessibility, older-hub or older-daemon version skew, and Android get one to four raw mentions each. Release packaging gets none |

**Next step:** section 3 is corrected in the roadmap. The read-only pass over iOS, skips and lint exemptions is item AU-01. The other rows here have no item.

## 5. Limits

- Ten of 327 roadmap items were checked closely. The rest had only arithmetic, dependency, survivor-name and registry-name checks. Survivor names were checked for Go only.
- The mutation described for AP-F1 comes from reading the code and was not run.
- Counts are from this worktree on 2026-12-24.

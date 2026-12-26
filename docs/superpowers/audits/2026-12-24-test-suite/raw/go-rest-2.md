# Test audit: go-rest-2

Slice: 156 files, 38,345 lines (root gate and install tests, `identifier`, `execsupport`, `fuzz/*`, `internal/acp*`, `internal/app*`, `internal/codeworker`, `internal/bundled`, `internal/binresolve`, `gittest`, `hubapi`). Static reading only: no test, build, coverage run or mutation was executed, so every "survivor" below still needs its seeded-mutation proof at PR time.

## Health

Most of the slice is healthy: `appoverlay`, `apphistory`, `appitempaging`, `acpbridge`, `gittest`, `hubapi`, `fsatomic` and the small gate-library tests assert behavior and are proportionate. The debt sits in four places: `internal/codeworker` (6,725 lines), the installer and gate-runner tests in the root package, coverage-driven files in `identifier` and `fuzz/*`, and the generator tests.

## Inventory

| Area | Lines | Files | State |
|---|---|---|---|
| internal/codeworker | 6,725 | 11 | hand-copied frame pumps, round-labelled tests |
| identifier | 2,318 | 18 | coverage-labelled files with redundant cases |
| internal/acpclient | 2,055 | 6 | healthy, small folds |
| internal/acpprofile | 2,044 | 14 | healthy, fixture-heavy |
| internal/appoverlay | 1,897 | 6 | healthy |
| install_test.go, install_fuzz_test.go | 1,907 | 2 | clones, table hidden in a fuzz target |
| internal/appitempaging | 1,533 | 9 | healthy |
| internal/acpbridge | 1,477 | 9 | healthy |
| execsupport/valueexpr | 1,281 | 5 | healthy, repeated preamble |
| internal/acpinstall | 1,271 | 7 | two 1.1 s sleeps |
| internal/appwirets | 1,241 | 2 | golden clones, private AST parser |
| gatemodulerunner_test.go | 1,177 | 1 | expensive end-to-end runs |
| internal/apphistory | 1,059 | 4 | healthy |
| internal/bundled | 992 | 3 | healthy apart from a pseudo-fuzz target |
| fuzz/* | 2,984 | 13 | finite selectors registered as fuzz targets |
| everything else | about 8,400 | 46 | mostly healthy |

Read in full: the codeworker worker, node-modules and host-call-sync tests, most of bootstrap_diagnostics; install, install_fuzz, gatemodulerunner, golangcicachesweep, gatebounded, gatebudgets, gatescratchroot, gaterootshards, gatesurface, goconsumercheck, getting_started and hooks tests; all of `identifier`; appwirets, appwiredoc, appwireswift; appoverlay except the benchmark; bundled; binresolve; fsatomic; shellquote, syncio, tailbuf, orphanpipe.

Sampled: acpclient, acpprofile/managed, acpinstall, apphistory/paging, valueexpr, `fuzz/typegen`, `fuzz/schemagen`, `fuzz/promoter`, `fuzz/fault`, `fuzz/oracle`, gitleaks, hubapi, and three codeworker files.

Not opened beyond test names or greps: aliascheck, diagwire, proclive, the main procgroup test, acpdiag, acpprofile candidates/version/mcp/owner_env/observation/profile/secrets, acplaunch classify/diagnose, acpbridge harness_failure/store_prompt/tombstone/vendor_group_strict, acpinstall staging/prerequisite, appitempaging page/window_cursor/stamp/bound/key/fetch_range, apphistory cursor/notifications, valueexpr expr/evaluate_unix, `fuzz/fault/fault_test.go`. No finding claims those are clean.

One constraint on the fuzz findings: `make fuzz` seed replay is a required PR job (`.github/workflows/ci.yml:992-1013`). Code reached only through `evenerfuzz` targets is tested in CI. It is missing from `make test`, `go test ./...` and any untagged coverage number.

## Findings

### go-rest-2-1. Codeworker has four frame pumps and more inline copies (medium, duplicate-helpers, about -500)
`evalSimple` (worker_test.go:138), `evalWithRealBootstrap` (bootstrap_diagnostics_test.go:23), `evalNodeModuleCellWithOutputs` (bootstrap_node_modules_test.go:38) and `runSyncCell` (worker_host_call_sync_test.go:13) all read frames until cell_done. Inline versions with `goto` labels sit at bootstrap_diagnostics_test.go:940, 1025, 1101, 1215, 1285, 1424; worker_host_call_sync_test.go:404; worker_test.go:393, 998. Raw `FrameInit, 0` sends: worker_test 10 (one is the helper), node_modules 4, diagnostics 3, alias 1. Several check only `Type != FrameReady` and ignore `ReadyPayload.OK` (worker_test.go:825, 866, 1041, 1428; bootstrap_diagnostics_test.go:54-61, 884-891; bootstrap_node_modules_test.go:17-25, 595-605, 950-958, 1016-1025), so a refused init surfaces later as an unrelated failure.
Fix: move `testHarness` to `codeworker_helpers_test.go`, make `runSyncCell` (it already takes a reply callback and returns calls) the single pump, name the anonymous blob struct, use `initOK` everywhere except handshake-refusal tests.

### go-rest-2-2. Seven round-labelled tests bundle unrelated behavior (medium, organization, about -50)
worker_test.go:1508, 1652, 1766, 1895, 2096, 2215, 2328 (`Round1Fixes` to `Round8Fix`) break the AGENTS.md naming rule. One failure hides the rest of its bundle. Split the 2,465-line file by topic (compiler, checkpoint and restore, host calls and settlement, lifecycle), one behavior per test.

### go-rest-2-3. Codeworker repeats settlement and import-restore cases (medium, duplicate-tests, about -200)
`TestWorker_SyncSettlementFenceBlocksDetachedMicrotask` (worker_test.go:371-407) repeats the second half of `TestWorker_DirectPromiseReturn...` (1465-1497). The microtask host-call cases at 1437, 1614, 1836, 1976 and 2030 belong in the control-flow table at 2024-2090. Restoring a dynamically imported builtin is covered in workspace_builtin_alias_test.go:223 and bootstrap_node_modules_test.go:581 and 982. `llm.map` invalid-argument rows repeat at bootstrap_diagnostics_test.go:129-130 and 314-315.
Keep: `TestWorker_HostCallSyncFencedAfterSettlement` (sync:382), which pins a different binding, and the missing-module refusal inside the alias test.

### go-rest-2-4. Concurrency-cap tests wait on timers and pass if concurrency drops to 1 (high, weak-oracle, about -100)
bootstrap_diagnostics_test.go:1057-1120 answers one call per 25 ms idle period; 1156-1239 does it twice at 15 ms. With 40 calls each, that is roughly 2.2 s of designed waiting. The only cap assertion is `maxInFlight > 16` fails, so a regression to serial calls passes. `h.readFrame` can call `t.Fatalf` from the reader goroutine. The production cap is `__evenerToolMaxConc = 16` (agent/internal/codemode/bootstrap.js:1124).
Fix: one three-row table. Read 16 host calls without replying. Then have the worker handle a probe that proves no 17th was sent, answer one and require exactly one more, and drain to 40. If no probe exists on the wire, keep one short quiet window and assert `== 16`.

### go-rest-2-5. The golangci cache-sweep test is one 445-line sequence with a mid-test skip (medium, organization, about -120)
golangcicachesweep_test.go:129-574 runs about a dozen scenarios on shared state. `t.Skipf` at line 374 reports SKIP and drops later scenarios when `shasum` is missing, even though earlier ones ran. `TestGolangciCacheSweepTargetIsWired` (579) checks `err == nil && Contains` for `make -n lint`, so a failing `make -n lint` passes. Fix: one subtest per scenario with a `staleCache` helper, scope the skip, and fail on the make error.

### go-rest-2-6. Installer platform and layout cases live only in a fuzz target (medium, coverage-gap, about -90)
`FuzzInstallScript` (install_fuzz_test.go:71) selects from 3 x 3 x 2 x 3 x 4 = 216 combinations. Its nine seeds are the only slice coverage of unsupported OS, unsupported architecture, unavailable pair, missing archive root, missing binary, neither HOME nor PREFIX, and explicit bin directories. It carries its own fake curl, tar and uname. Developers running `make test` never see these; CI does through `make fuzz`. A failed `checksums.txt` download (install.sh:109-111) has no test in either file.
Fix: move the nine cases into an ordinary table on `runInstallScript`, add the checksums.txt row, delete the target and its registry row (scripts/fuzz/fuzz-targets.txt:490).

### go-rest-2-7. install_test.go repeats its preamble and two download cases (medium, duplicate-tests, about -220)
The skip/getwd/script preamble appears at 521, 609, 681, 716, 747, 781, 834 and 1005, with a Windows skip for a Linux/Darwin product. Tests at 681 and 716 repeat the "latest 404" and "pinned 404" rows at 632 and 641. The checksum tests at 747, 781 and 834 fold into one table. 521 and 1005 re-inline `runInstallScript` (866). Single-element loops over `evener` at 392, 588 and 1569.

### go-rest-2-8. The install test hashes the developer's node_modules twice (medium, slow, about -125)
`installGeneratedHome` (install_test.go:349) fingerprints the source `frontend/node_modules` before and after `make -o build-web install`, which runs in a separate tracked copy with the web build left out. The hashing helpers (1322-1400) then need their own test (488-519). Remove the guard and its helper test. If the guard is wanted, stat the directory instead of hashing its contents.

### go-rest-2-9. `go env` is forked repeatedly through seven local helpers (medium, duplicate-helpers, about -50, cross-cutting)
gatemodulerunner_test.go:96, install_test.go:1623, scripts_merge_enqueue_unix_test.go:631, ci_cache_save_order_test.go:332, cmd/evener-hub/testmain_test.go:793, cmd/evener/testmain_test.go:120, agent/session_tools_worktree_create_test.go:68. `runnerEnv` (gatemodulerunner_test.go:52) forks six per gate run. Start with one `sync.OnceValue` multi-key lookup for the four root-package callers.

### go-rest-2-10. Gate-runner tests pay full gate runs for small claims (medium, slow, about -110)
gatemodulerunner_test.go performs about 14 real gate-script runs inside the root package, budgeted at 320 CPU seconds (testing-budget.json). `TestModuleRunnerLeavesAnEnclosingTimingDestinationUntouched` (856) tests that the helper `runnerEnv` strips a variable: assert on the returned slice. The timing-export failures at 890 and 927 share a fixture and fold to one table.

### go-rest-2-11. Registered fuzz targets that search nothing (medium, coverage-tracking, about -230, cross-cutting)
- `FuzzPackageUnion` ignores its input and calls ordinary tests: internal/appwiredoc/package_union_fuzz_test.go, internal/bundled, internal/binresolve, and more outside the slice.
- Finite selectors: `FuzzAssets` (bundled_test.go:14, `% 3`), `FuzzFieldsOf` (appwiredoc/main_test.go:16, `% 3`), `FuzzOracleCombinators` (`% 13`, repeating oracle_test.go:58-153).
- Constant work on every iteration: fuzz/schemagen/schemagen_fuzz_test.go:63-65, fuzz/fault/fault_fuzz_test.go:30, fuzz/typegen/typegen_test.go:392.
These raise the target count and the tagged coverage number without searching. Move unique cases to ordinary tests, delete the wrappers with their registry rows, and run constant checks once.

### go-rest-2-12. fuzz/promoter/coverage_fuzz_test.go is four switch tables, partly duplicate (medium, over-testing, about -190)
Selectors: `% 12` (32), `% 8` (132), `% 8` (199), `% 5` (266). `FuzzPersistPaths` modes 0-2 and 4 repeat persist_test.go; only the empty-root case and whitespace trimming are new. `FuzzPromoterOutcomes` cases 3-7 repeat promoter_test.go with weaker assertions. The file name is a coverage label, and it matches six error strings. Move the unique store and emission failures to tables.

### go-rest-2-13. identifier has coverage-labelled files with redundant cases (medium, over-testing, about -130)
git_coverage_test.go (247), identifier_covtest_test.go (125), project_coverage_test.go (27), with comments citing source line numbers. Redundant:
- `TestMainCheckoutLocal_RealGitRepo` (146) says it covers `gitBinaryMainRootLocal`, but a `.git` directory returns at git.go:118 before that. It asserts only a non-empty root. Survivor: `TestResolveProjectLocalGitIntegration`.
- `TestRunGitCmd_Failure` (190). Survivor: `TestMainCheckoutLocal_SubmodulePointer_NonGitDir` (89).
- `TestValidateLinkedWorktreePointer_TargetNotDir` (201) and the refusal half of `TestValidateSubmodulePointer_RejectsNonSubmoduleTargets` (212). Survivor: the table at git_test.go:147, rows "linked worktree gitdir is a file", "submodule pointer target is a file" and "not shaped like a submodule gitdir".
- project_test.go:201 "selected EvalSymlinks error" fails on the first evaluation, so it repeats the "initial" case; the real one is at 365.

Keep and move into git_test.go, project_test.go and uuid_test.go: the three malformed-pointer tests (33, 172, 181), because `mainCheckoutLocal` rejects malformed text itself at git.go:130 and never reaches the validators' own check; relative gitdir; both read errors; both submodule cases; the accepted submodule shape; the worktree-candidate hit; `TestPointerTarget`; the UUID overflow.

### go-rest-2-14. The ID domain table exists three times and two copies omit turn and round (low, coverage-gap, about -45)
domains_test.go:8-23 and 43-60 list 11 domains; `domainCases()` in domains_fuzz_test.go:20-36 lists 13, adding turn (`t_`) and round (`r_`). The untagged suite does not check those two through this table. Move `domainCases()` to an untagged helper file and use it in all three.

### go-rest-2-15. appwiredoc has eight one-type presence tests (medium, duplicate-tests, about -150)
main_test.go:131, 144, 169, 195, 284, 311, 337, 414 each build the document and look for one type's fields. The table shape exists at 357 and `TestReachableWireSchemasAndLinks` (449) checks reachability for all. Fold field expectations into one table over one build.

### go-rest-2-16. appwirets golden clones and a private Go parser (medium, duplicate-tests, about -260)
Single-struct emit tests at emit_test.go:26-275 and panic tests at 281, 293 and 246 fold into two tables. The AST parser at 586-707 repeats `appwiregen.StringConstants` (internal/appwiregen/source.go:90), which has its own test. The TypeScript emitter reads `appwire.AllThreadItemEventKinds`, not that function, so the oracle stays independent. Tests at 807, 816 and 909 re-check content pinned by `TestGeneratedFileCurrent` (796).

### go-rest-2-17. acpinstall sleeps 2.2 s to outlast a one-second window (medium, slow, 0)
install_test.go:88 and 108 sleep 1,100 ms each to pass `deadline := time.Now().Add(time.Second)` in `observedDamage` (install.go:169). Changed-file and missing-file damage must keep its guard after that window. Pass the deadline or clock in, and test with an expired one.

### go-rest-2-18. The permission probe is locked inside evener-hub (medium, missing-kit, about -20, cross-cutting)
`testperm` lives at cmd/evener-hub/internal/testperm, so nothing else can import it. This slice uses uid checks: acpbridge/store_test.go:504, gatescratchroot_test.go (unwritable case), fsatomic_unix_test.go:34, 62, 103, proclive_unix_test.go:18, git_coverage_test.go:14 and 67; acpinstall hand-writes the probe. Move the package to `internal/testperm` for the root module. `identifier` and `execsupport` are separate modules and stay as they are.

### go-rest-2-19. Executable-fixture and git helpers are cloned (low, duplicate-helpers, about -50, cross-cutting)
In the root package, `writeExecutable` (install_test.go:1585) and `writeRunnerFixtureFile` (gatemodulerunner_test.go:793) repeat `writeTestFile` (repofixture_test.go:19). `runGit` in identifier/git_test.go:11 inherits the ambient git environment; `FilteredGitEnvironment` in the same package is the fix. getting_started_test.go and hooks_test.go set git config variables by hand where `gittest` is importable. gatescratchroot_test.go repeats the same noexec-tmpfs probe at 108, 135 and 164.

### go-rest-2-20. Tests for platforms Evener does not ship (low, dead-code, about -75)
binresolve/sibling_test.go:282-320 sets `goos = "windows"` to reach branches at sibling.go:51 and 104. `TestSiblingDir_AbsFailsWithVeryLongPath` (260) says in its own comment that it never reaches the failure it names. internal/acpprofile/version_blocking_other_test.go and execsupport/procgroup/procgroup_other_test.go build only on `!linux && !darwin` and never run. Keep whatever the Windows cross-vet needs to compile; the first file defines a helper other tests call, so check that before deleting it.

### go-rest-2-21. Pinned connector versions are repeated across tests (low, organization, about -5)
Pi `0.1.23` appears at pi_claude_test.go:21-22 and 60-61, install_test.go:378, managed_test.go:74 and cmd/evener-hub/app_harness_recovery_test.go:190, 260. Keep one pin of version, URL and hash; compare elsewhere with the catalog value.

### go-rest-2-22. Small folds in acpclient, acpprofile, acpbridge and valueexpr (low, duplicate-tests, about -180)
acpclient/launch_error_test.go:395 and 455 differ only by `cmd.Cancel`. acpprofile/managed_test.go spreads connector/agent/node presence over about six tests that fit one table; each row is distinct, so fold and delete nothing. acpbridge/vendor_group_test.go repeats its claim preamble four or five times. valueexpr/evaluate_test.go repeats a reset/cleanup/clock preamble in about 15 tests, and timeout_hardbound_linux_test.go has two near-identical WaitDelay tests.

### go-rest-2-23. Error text used as an oracle (low, weak-oracle, 0)
`strings.Contains(err.Error()` appears 33 times in 12 slice files: promoter coverage 6, binresolve 5, valueexpr/evaluate_unix 5, acpprofile/managed 4, identifier/project 3, two each in acpclient session and launch_error and appitempaging cursor, one each in four others. More copy checks read `done.Error` in bootstrap_diagnostics_test.go:69-149 and 205-282, and hook output in hooks_test.go. Matching a path or variable name the caller supplied is fine. Replace phrase matches with error identity, exit status or state while touching each file; no sweep.

### go-rest-2-24. History and issue numbers in test comments (low, docs, about -30)
gatemodulerunner_test.go:682, 726, 748, 801-802, 885, 921, 959; gatebounded_test.go:203, 208; appwirets/emit_test.go:368, 400, 979; appwiredoc/main_test.go:189, 310, 331; apphistory/paging_test.go:537, 625; gitleaks_dist_allowlist_test.go:17, 44; goconsumercheck_test.go:86; hubapi/attention_test.go:139, 179; appwiregen/wirefields_test.go:112; appoverlay/overlay_delta_alloc_bench_test.go:11; appitempaging/stamp_test.go:12; shellquote's "pre-consolidation" and "the finding named them" comments. Keep the invariant, drop the provenance. The golang/go#22315 references are upstream facts and stay.

## Recommended sequence

1. Fix weak checks first: the concurrency cap (4), the cache-sweep wiring check (5), the checksums.txt row (6).
2. Codeworker: one harness and pump (1), then duplicates (3), then the split (2). Order matters because the split should move already-shrunk tests.
3. Installer and gate runner: 7, 8, 6, 10, 9.
4. Fuzz bookkeeping: 11 and 12, with registry rows removed in the same change. Tagged coverage may drop; report ordinary and tagged numbers separately.
5. identifier: 13 and 14.
6. Generators: 15 and 16.
7. Small fixes: 17, 18, 20, 21. Do 19, 22, 23 and 24 when a file is already open.

Estimated net change: about -2,900 lines.

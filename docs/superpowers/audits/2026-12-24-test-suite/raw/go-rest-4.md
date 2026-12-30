# go-rest-4: root script tests, plugins, schedule, selfupdate, rendezvous, tool-fluency, e2e fakes

Scope: 136 files, 35,492 lines, 914 `Test`/`Fuzz` functions. Paths are relative to the repository root. Line numbers are at commit e07fce9ff7.

## Health

Most of this slice tests real behavior through good fixtures: schedule's `newHarness`, plugins' `installURLPlugin` and `snapshotMigrationTree`, fakellm's session driver. The largest drag is `timingbudget_test.go`, which sends about 60 verdict cases through bash and a built binary although the comparer now has in-process Go tests. The next is coverage-driven code: a fuzz target that ignores its input and discards results, two "package union" fuzz targets that replay ordinary tests, and coverage-named files for the e2e fakes. `internal/selfupdate` has the most repetition, and several of its concurrency tests cannot fail for the thing their names claim.

**No tests, builds, mutations or coverage runs were done.** Every "survivor still catches this" statement is reasoned from the code. Each removal PR needs the seeded mutation proof described in `docs/developing-evener/testing.md`. Line changes are estimates.

**Read in full or nearly so:** `internal/selfupdate`, `rendezvous`, `tools/commit-provenance`, `timingbudget_test.go`, `scripts_merge_enqueue_unix_test.go`, `loadawareworkers_test.go`, `makelint_test.go`, the agent-chrome, fuzz-bisect and gitleaks script tests, `internal/remoteinstall`, `internal/reviewmcp`, `test/e2e/turncpu/main_test.go`, `test/e2e/fakellm`, `test/e2e/fake429`; in schedule: loop, service, cron and doctor; in plugins: resolve, resolve_unix, updates, metadata_migration, migration_preservation and store_changed; in tool-fluency: coverage_program_fuzz, issue187, offline_coverage, sandbox_live, person, review, ask_log, rank, matrix, version_manifest and hermetic_*.
**Read in part:** `timingbudget_classes_test.go`, `release_workflow_test.go`, `ios_workflow_test.go`, `prose_stats_test.go` (300-433), plugins `source_selection_test.go` and `revision_preservation_test.go` (openings).
**Names or inventory only:** plugins `openblock_fifo_unix`, `shared_cache_historical_ownership`, `upgrade`, `seed`, `paths`; tool-fluency `prompt_eval_tasks`, `echo_suppression`, `expect`, `fixture`, `check_sandbox`, `parsers_fuzz`; root `packageimportpaths_audit`, `scripts_fuzz_oracle_audit`, `runner_isolation_audit`, `jstoolchainpins_audit`; schedule state, definition and reference example; `internal/testwait`, `test/scenarios`, `invariant`, `internal/shorthash`. No finding relies on these.

## Inventory

| Package | Files | Lines | Budget CPU / wall (s) |
|---|---:|---:|---|
| internal/plugins | 31 | 8,934 | 15.21 / 67.48 |
| tools/tool-fluency/cmd/evener-fluency | 26 | 7,578 | 27.24 / 21.67 |
| root package | 17 | 5,261 | 320.0 / 225.28 |
| internal/schedule | 8 | 3,609 | 2.0 floor |
| internal/selfupdate | 15 | 2,963 | 2.0 floor |
| rendezvous | 9 | 1,337 | 2.0 floor |
| test/e2e/fakellm/cmd | 3 | 1,333 | 2.0 floor |
| test/e2e/fakellm | 5 | 1,125 | 2.0 floor |
| test/e2e/turncpu | 2 | 943 | 2.0 floor |
| tools/commit-provenance | 3 | 671 | 2.0 / 6.18 |
| internal/remoteinstall | 1 | 410 | 2.0 floor |
| internal/reviewmcp | 3 | 331 | 2.0 floor |
| test/e2e/fake429 | 3 | 267 | 2.0 floor |
| internal/testwait | 2 | 255 | 2.0 floor |
| test/scenarios | 2 | 146 | 2.0 floor |
| test/e2e/providers and cmd | 3 | 182 | 2.0 floor |
| invariant | 2 | 103 | 2.0 floor |
| internal/shorthash | 1 | 44 | 2.0 floor |

Budgets come from `testing-budget.json`. The root figure covers the whole root package; how much of it `timingbudget_test.go` accounts for was not measured.

## Findings

### 1. The timing comparer's verdicts are tested twice, the second time through bash (high, about -900)

`cmd/evener-dev/timingcompare.go` holds every verdict. The script only assembles flags and runs `evener-dev dev timing-compare`. `cmd/evener-dev/timingcompare_test.go` (426 lines) covers the verdicts in process: CPU over budget (39), stale units (57), wall backstop (71), uniform slowdown (94), ceilings (119), a malformed-budget table (143), bless layout (187), `--bless-full` (236), no baseline (262), broken measurement (272), duplicate keys (281).

`timingbudget_test.go` (1,402 lines, 62 tests, one `t.Parallel`) repeats most of that with a subprocess per case.

- Strict and "InEveryMode" twins: 563/595, 701/844, 724/745, 807/829, 1067/1097, 1113/1137, 1154/1168.
- Malformed file, three tests: 886, 905, 919. Ceiling breach, four: 421, 487, 651, 681. Keeps exit 0, four: 860, 936, 951, 962.
- Slowdown and backstop scaling: 1232, 1245, 1254, 1264, 1276, 1308, 1317, 1326, 1374, 1390.
- Oracles that cannot trip: 762 looks for "Traceback", a leftover from the Python version (the Go test repeats it at 176). 1340 checks `strings.Contains(out, "e")`.
- 979, 1195 and `timingbudget_classes_test.go`'s `TestTimingBudgetRunnerBoundTestsStayUnnamed` pin entries of the checked-in budget file, so a deliberate re-bless needs a test edit.

Plan: list each shell case against the Go table, add missing rows there, then keep 8 to 10 script tests: one pass and one fail, forwarding of `--strict`, `--bless` and `--bless-full`, CI implying strict, missing measured file (376), a path with a space (288), the TSV parser (152, 1210), the check that the checked-in budget is still armed (1178) and bless refusing `--measured`. This keeps the ratchet and its gate, as DECISIONS.md requires.
Proof: mutate each verdict branch in `timingcompare.go`; the Go table must fail. Drop each flag from the script; the smoke tests must fail.

### 2. FuzzFluencyCoverage asserts nothing (high, about -470)

`tools/tool-fluency/cmd/evener-fluency/coverage_program_fuzz_test.go` (446 lines) takes `_ uint8`, ignores it, and makes hundreds of calls whose results go to `_`. It also builds the evener binary twice. It is registered at `scripts/fuzz/fuzz-targets.txt:509`, although `scripts/coverage/fuzzcov-ignore.txt:20` excludes the package as "dev/eval tool, not shipped runtime".

Production variables that only this file swaps: `exitProcess` (main.go:42), `runnerMarshalEvent` (1191), `resultAppendFile` (1978), `runnerMarshalProbeResult` (1983), `runnerOpenResultAppend` (1987), `runnerMarshalSummary` (2010).

Plan: delete the file and row 509, and inline those seams. Survivors: `offline_coverage_test.go`, `issue187_test.go`, `sandbox_live_test.go`, `FuzzFluencyParsers` (row 489). The only thing lost is panic detection on error paths. If one matters, write a test that asserts it.

### 3. selfupdate: concurrency, atomicity and cancellation tests do not prove their names (high, about +20)

- `install_lock_test.go:33` runs four concurrent upgrades of the same archive and checks only the final links. By inspection it would probably still pass with the `acquireInstallLockCtx` call at `update.go:637` removed, because staging plus rename converges on the same bytes. A grep for the lock functions found no other test that holds the lock and then calls `Upgrade`. The hub tests (`cmd/evener-hub/app_restart_test.go:572`, 693) cover the restart side.
- `install_lock_test.go:79` `TestSymlinkSwapIsAtomic` would pass with Remove followed by Symlink.
- `upgrade_bounds_test.go:100` "CancellationDuringInstall" cancels before the call, so it never reaches install. 171 and `install_rollback_test.go:172` cover real cancellation.
- `update_test.go:376` "ConcurrentStages" stages one after the other.

Plan: hold the lock with `AcquireInstallLockForVerify`, call `Upgrade` with a context that ends, assert the context error and an untouched install. That replaces 33. Fail the rename in the swap and assert the old link survives, or rename that test. Delete 100. Make 376 concurrent or rename it.
Proof: remove the lock call at `update.go:637`; the new test must fail.

### 4. selfupdate: release server and happy path copied (medium, about -200)

The archive-plus-checksums handler is written by hand seven times: `update_test.go` 94, 173, 196, 221; `cov_rhub_selfupdate_test.go` 254, 269; `tempdir_test.go` 43. `checksumTestServer` (`upgrade_checksum_test.go:18`) and `upgradeForChecksumTest` (37) already exist. Options literals repeat at `install_lock_test.go:40`, `install_rollback_test.go:402`, `upgrade_timeout_test.go:40`.

Duplicates: `update_test.go:171` repeats 91, since `releaseArchive` already builds an evener-only archive; `upgrade_checksum_test.go:51` is the same happy path; `install_rollback_test.go:138` is contained in 429; `cov_rhub` 148 overlaps 323.
Plan: use the existing helpers and delete the repeats. Survivors: `update_test.go:91` (install) and 194 (legacy archive), `upgrade_checksum_test.go:72` (tampered archive).

### 5. selfupdate: coverage-named file, with one subtest that can reach the network (medium, about -100)

`cov_rhub_selfupdate_test.go` (437 lines) breaks the naming rule, and its tests belong with download, extract and install. The "temp" subtest (241-250) calls `Upgrade` with no `RepoURL`. If the temp-dir failure it expects ever stopped happening, the test would contact the default GitHub repository. `tempdir_test.go:26` covers the same refusal. `TestFirstNonEmpty` (63) tests `envvars.FirstNonEmpty` from the wrong package. Many cases assert only `err == nil`.
Plan: move the tests to topic files, delete the "temp" subtest, move the `FirstNonEmpty` case into a plain `envvars` test (today `envvars` covers it only in a fuzz helper), and tighten oracles with `errors.Is`.

### 6. selfupdate: ten InstallDirs tests in three files are one table (medium, about -180)

`installdirs_test.go` 28, 44, 63; `installdirs_symlink_test.go` 18, 52, 82; `installdirs_custom_test.go` 18, 56, 88, 165. Each builds a layout, calls `InstallDirsFromExecutable`, and compares two directories.
Plan: one `installdirs_test.go` table with a row per layout. Move `installdirs_custom_test.go:129` (commit failure) to `install_rollback_test.go`. No case is dropped.

### 7. selfupdate: production code that only tests call (medium, about -80)

`verifyChecksumFile` (`update.go:431`) parses a checksums file when `want == ""`. Its own comment says "(tests)", and the one production caller (423) always passes a digest. `upgrade_checksum_test.go:150` and `upgrade_bounds_test.go:73` use the branch. `acquireInstallLock` (`install_lock_unix.go:29`, `install_lock_other.go:11`) is called only from `install_rollback_test.go` 21 and 431.
Plan: remove the branch, the `checksumsPath` parameter and the wrapper. Keep the missing-archive and digest-mismatch checks with an explicit digest. Missing and ambiguous entries stay covered through `Upgrade` at `upgrade_checksum_test.go` 93 and 110.

### 8. selfupdate: check and rollback tables (low, about -100)

`check_test.go` 54, 75, 104, 142, 223 differ only in SHA and channel. The rollback tests at `install_rollback_test.go` 49, 94, 287, 307, 324, 348, 366 repeat the same installed-pair setup, and 307 looks like a subset of 324. String oracles: `check_test.go` 121, 134, 158, 166; `update_test.go` 128, 269; `upgrade_checksum_test.go:84`; `upgrade_bounds_test.go:92`. There is no digest-mismatch sentinel.
Plan: a check table, an `installedPair(t)` fixture, and one `errChecksumMismatch` sentinel.

### 9. FuzzPackageUnion replays ordinary tests (medium, -152, cross-cutting)

`internal/plugins/package_union_fuzz_test.go` (112) and `internal/selfupdate/package_union_fuzz_test.go` (38) ignore the fuzz input and call the package's `Test*` functions as subtests. Registry rows are `scripts/fuzz/fuzz-targets.txt` 505 and 506. The section at 501-506 and the plugins rows 554-559 look like the same pattern in files owned by other slices.
Plan: delete both files and their rows. The ordinary tests are the survivors. Expect fuzz-lane coverage to fall; the floor is not a protected gate.

### 10. Permission skips are hand-written where testperm would serve (medium, about -10, cross-cutting)

`testing.md` requires `testperm`, but it lives at `cmd/evener-hub/internal/testperm` and these packages cannot import it. There are 16 `Geteuid` skips: `resolve_test.go` 2032, 2061, 2113, 2178, 2219, 2233, 2253; `resolve_unix_test.go` 25, 157, 262, 646; `update_test.go` 342; `install_rollback_test.go` 95, 147; `install_lock_readonly_unix_test.go` 19, 38.
Plan: adopt it after the move to `internal/testperm` that `agent-mcp-1.md` already proposes.

### 11. The bundled-plugin store tests need a split and shared setup (medium, about -450)

`internal/plugins/resolve_test.go` is 2,555 lines, over the 2,500-line guide, and mixes selection with the bundled store. `resolve_unix_test.go` adds 790.

- The preview-or-launch resolver table is copied at 706, 781, 1193, 1512 and `resolve_unix_test.go:348`.
- Near clones: 1699/1736 (2060 is close), 1594/1620, 442/508, 1653/2427, 1511/2163; 551, 1192 and 669 overlap; so do 648, 846 and 1989.
- Abandoned-staging setup repeats in `resolve_unix_test.go` at 431, 509, 603, with a variant at 570. The hold-the-lock block repeats at 369, 441, 474, 519, 613.
- Seam save-and-restore is written out about 14 times, for example 1563, 1708, 1745, 1899, 1974, 2002, 2037, 2077, 2373, and keeps those tests serial.
- `resolve_unix_test.go:67` calls `os.Rename` itself at 128, so its main assertion is about the kernel. The only production call is `classifyBundledDestination` at 145, which `resolve_test.go:846` also reaches.

Plan: move the store tests to `bundled_store_test.go`. Add package-local helpers for the resolver table, abandoned staging and holding the lock. Fold the clone pairs. Before removing `resolve_unix_test.go:67`, move its foreign-file and symlink rows into 846.
Proof: skip the digest check, skip the set-aside restore, and sweep without the lock; each must fail a named survivor.

### 12. updates and migration clones, and a row that tests its own select (medium, about -160)

In `updates_test.go`, five tests built on `duringCheckFetch` (937, 950, 963, 1031, 1046) have one shape, and each waits a 300 ms negative window. The "delayed select" row (575-580) sleeps 700 ms before the test's own `select`; its comment says it guards a race in the fake, so no production change can fail it. The ghost-plugin tests at 516 and 534 share setup. The relative-source marketplace setup repeats at 268, 312, 341, and the two-marketplace setup at 815, 859. In `metadata_migration_test.go`, 525 and 557 differ only in a numbered payload directory.
Plan: one table with parallel rows if the git seam allows it, delete the delayed row, and make the migration pair two rows. All migration coverage stays.

### 13. Upper-bound wall-clock assertions (medium, about -15)

- `internal/schedule/cron_test.go:461`: 200 ms, in a parallel test.
- `internal/plugins/resolve_unix_test.go`: 386 (5 s), 493 (1 s), 531 (2 s).
- `internal/plugins/updates_test.go:749`: 5 s.

A loaded runner can break these without a code change, and 200 ms and 1 s are the tightest. `updates_test.go:565` already says a bound on elapsed time "measures the machine".
Plan: drop the timer where the return value already proves the point (386 asserts `context.Canceled`; 493 holds the lock while adopting). For cron, bound the work: count slot evaluations or run the scan under a generous context.

### 14. schedule: repeated edits, folds and a sleep poll (medium, about -230)

"Rewrite the definition, then Chtimes" appears at `loop_test.go` 579, 620, 917, 977, 1061. `stateFor` (1544) duplicates `harness.state` (174). Table candidates: 246/278/1152; 1219/1234/1250/1262; 788/852/899/1039. Healthy-job seeding repeats at 1450 and 1777, and the 25-run history at 1490 and 1697. 1676 polls with a sleep although the log handler could signal. 1508 only asserts that the change count is not zero.
In `service_test.go`, the state-entry subtest of 362 overlaps 217, and 239 overlaps 254. `cron_test.go` has about 20 parse-and-check blocks.
Plan: `h.editDefinition`, `mustCron`, the tables above, and a channel at 1676.

### 15. Coverage-named tests of the e2e fakes (medium, about -350)

`fakellm_coverage_test.go` (176), `fakellm_covtest_test.go` (174), `cmd/run_coverage_test.go` (53) and `fake429/main_coverage_test.go` (85) are 488 lines whose subject is test-only code. `TestCovNew` and `TestHandleModels` overlap. The accessors are exercised by every e2e test that uses the fake.
Plan: keep the tests that protect consumers from a misleading fake (`TestNextOnClosedServer`, `TestNextWithDoneChannel`, `TestCovRespondOnce`, `TestFake429Smoke`), move them to topic files, and delete the rest. This follows the settled ruling on coverage-wave files.

### 16. fakellm driver boilerplate (low, about -120)

In `test/e2e/fakellm/cmd/main_test.go`, log capture is copied seven times (260, 330, 375, 456, 764, 809, 845) and context plus `startDriver` thirteen times. 642 and 788 poll with sleeps. 808 and 844 are two rows of one test.
Plan: `startLoggedDriver(t, opts)` returning driver and log, and `testwait` for the polls.

### 17. issue187_test.go (medium, about -280)

An 855-line file named after an issue. The root id, metadata, transcript and `computeProbeMetrics` scaffold repeats in about ten tests (109, 169, 247, 316, 346, 394, 437, 471, 577, 599). Flag tests at 688, 711, 773, 789, 805 build a FlagSet by hand though `parseRunFlags` exists (`sandbox_live_test.go:68`). The comment at 38-43 describes the test at 109 but sits on the one at 49.
Plan: split into `probe_metrics_test.go`, with a `{turns, model, want}` table, and `run_flags_test.go`.

### 18. Other tool-fluency scaffolds (medium, about -350)

- A fake evener script plus chmod is written by hand at `offline_coverage_test.go` 220, 247, 278, 290, 315, 332 and in five other files, though `fakeEvenerWithHelp` exists (`hermetic_plugins_test.go:14`).
- The live-probe seam block repeats at `sandbox_live_test.go` 420, 479, 531. The bwrap fixture repeats at 122, 212 and `person_test.go:246`.
- `review_test.go` repeats the packet scaffold at 172, 194, 221, 270, 294, 377.
- One table each: `ask_log_test.go` (eight tests), `person_test.go` 308/328/367, `hermetic_memory_test.go:95` with `hermetic_plugins_test.go:27`.
- `sandbox_live_test.go` 282 and 325 call only `cmdutil` functions and belong there.
- `offline_coverage_test.go` carries a coverage label over real behavior tests. Split by topic and keep them.
- `matrix_test.go`'s concurrency-bound test checks only that the peak is at most 2, so a serial implementation passes.

### 19. A parallel test swaps os.Stdout (low, -1)

`rank_test.go:342` calls `t.Parallel()` and then `captureStdout` (357), which replaces the global `os.Stdout`. The sibling at `prose_stats_test.go:318-320` says such a test "cannot run in parallel". I found no other parallel test in the package that prints today, so this is latent.
Plan: remove the `t.Parallel()`.

### 20. merge-enqueue: hand-written polls and a redundant build (medium, about -80)

Five polling loops in `scripts_merge_enqueue_unix_test.go` (367, 392, 406, 444, 465) do what `testwait.Until` does. 626, 674 and 696 each build evener-dev; the assertions in 674 (scratch removed) are a subset of what the other two make. 222 and 795 both prove a missing helper exits 2; 795 adds the absent TMPDIR.
Plan: adopt `testwait`, drop 674 and fold 222 into 795.
Proof: skip the scratch cleanup in the script; 626 must fail.

### 21. Cgroup tests in loadawareworkers are one table written several times (low, about -110)

`loadawareworkers_test.go` 199, 284, 321, 379 and 476 build the same mount, membership and mountinfo files and call `load_aware_cgroup_cores_from`. The loop bodies at 352-371, 422-443 and 514-535 match apart from escaping.
Plan: one table `{name, dir, root, member, files, want}` that always uses `mountinfoEscaped`. Keep the v1 (235), hybrid (257) and decode (450) tests. Every row survives.

### 22. remoteinstall and relay fixtures (low, about -110)

`remoteinstall_test.go` 111-243 and 270-389 repeat the platform skip, tool probe, archive build, curl shim and environment; 63 repeats the platform skip and script staging. `reviewmcp` builds the same unix-socket HTTP server at `relay_test.go:22`, `relay_progress_test.go` 29 and 180, and `relay_test.go:57` is a 2 s sleep poll that `testwait` replaces.
Plan: one `newInstallScriptRun(t)` and one `serveWorker(t, handler)`, both package-local.

### 23. Tests of git's own behavior (low, about -100)

`tools/commit-provenance/git_behavior_test.go` 55 (six rows) and 153 record how git treats extra headers on rewrite. 153 calls no production code. The package hand-rolls git isolation that `gittest` provides.
Plan: keep the conclusions in the tool's README, delete both, and adopt `gittest`. Survivors for the tool: 23, 120 and `main_test.go`. If the experiment is meant to catch a future git change, keep 55 and say so.

### 24. Copy oracles outside the findings above (low, about -10)

`testing.md` forbids matching human-readable phrasing. Sites: `scripts_merge_enqueue_unix_test.go` 202-207, 230, 583, 649, 686, 715, 718; `updates_test.go:547`; `resolve_test.go:322`; `remoteinstall_test.go` "must be absolute" and "Installed Evener binaries to"; `tools_gitleaks_retry_test.go` "after 4 attempts"; `prose_stats_test.go:302-315`; about 15 `Contains` checks in `rank_test.go`; `review_test.go` 406, 420, 435, 542; `timingbudget_test.go:362`.
Plan: exit status, files, counters or sentinels. Fix each file when another PR touches it.

### 25. History in comments (low, about -60)

AGENTS.md puts history in commit messages. "Fails today" text: `install_rollback_test.go` 17, 45; `upgrade_bounds_test.go` 28, 153; `upgrade_timeout_test.go` 14; `installdirs_test.go` 27; `installdirs_symlink_test.go` 15; `installdirs_custom_test.go` 17, 55, 87, 126, 163; `install_lock_test.go` 31, 78. Those claims are now false. Issue, PR and review references run through `timingbudget_test.go`, `timingbudget_classes_test.go`, `makelint_test.go`, `issue187_test.go`, `store_changed_test.go`, `store_changed_rename_rollback_test.go` and `remoteinstall_test.go:40`. In `makelint_test.go` the long comment for `makeTargetsDryRun` sits on `cleanMakeEnv`.
Plan: keep the invariant, drop the history, in the same PRs that touch each file.

### 26. rendezvous leftovers (low, about -50)

`ownership_test.go:13` and `identity_test.go:12` each define a full Entry fixture. `ownership_flock_race_unix_test.go` (39 lines) tests the atomicity of a test seam. The `removeFS` and `listFS` fault checks run only inside `FuzzRendezvousPersistence` under the `evenerfuzz` tag, so `go test` never runs them.
Plan: share one fixture, delete the seam test, and move the fault checks into ordinary tests with structured oracles.

## What to leave alone

The makelint, release-workflow, iOS-workflow and other audit tests stay under the settled ruling. The migration preservation tests are strong and stay. `cron_test.go`'s exact oracles, the agent-chrome tests, the fuzz-bisect integration test, `turncpu` and `internal/testwait` need no structural change.

## Recommended sequence

1. Finding 3, because it adds missing protection before anything is removed. Finding 19 rides along.
2. Finding 1, the largest cut and the likeliest runtime gain. Measure the root package before and after.
3. Findings 2 and 9: delete the coverage-style fuzz targets with their registry rows.
4. selfupdate as two PRs: 5, 6 and 7, then 4 and 8.
5. plugins as two PRs: a pure move for the file split, then the folds in 11 and 12.
6. Finding 13 with 14 for schedule, and with 11 and 12 for plugins.
7. tool-fluency: 17, then 18.
8. 15 and 16 together; 20 to 23 and 26 as small PRs. Finding 10 waits for the `testperm` move. 24 and 25 travel with whichever PR touches the file.

The estimates total roughly -4,700 lines.

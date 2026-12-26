# go-rest-3: plugins, launchconfig, mergeq, maketargetsdoc and small internal packages

Slice: 125 files, 37,885 lines. No test, build or benchmark was run for this report. Line figures for changes are estimates of net change.

## Inventory

| Area | Files in slice | State |
|---|---|---|
| internal/plugins | 31 | Strong behavior coverage of real git and real files. Two files over 3,400 lines, many near-twins, and 1,524 lines of coverage-only fuzz files |
| internal/launchconfig | 28 | Good checks, but 108 of them are hidden behind one fuzz target. A reflective field suite already replaces several hand-written tests |
| internal/devtool/mergeq | 5 (6,165 lines for 2,583 production) | Thorough on real races. Carries about 1,100 lines that test its own fixture, and one bespoke fake per case |
| internal/maketargetsdoc + makefile | 8 | Three coverage-era files (1,281 lines) restate the real tests |
| internal/daemonprocess | 9 | Healthy: signals and synctest instead of sleeps. One Linux test does not test what it names |
| internal/hubendpoint, internal/credentials | 7, 3 | Healthy |
| internal/devtool/{repoaudit,testredundancy,scratch,covstmt,procgroup,gatesurface,shardrun}, internal/{mcpresolve,codeworker,knobtable,commitprovenance,httpguard,fuzzroutes,e2ecap,effortts} | 34 | No large problem seen; a few coverage-named files |

### Read depth

- **Read in full or nearly:** all maketargetsdoc tests; the six plugins `coverage_*` files; mergeq `gh_test.go` from line 685 and most of `mergeq_test.go`; launchconfig behavior program, coverage, merge_coverage, io, io_fuzz, wire, layer_fields, types, memory and idle tests; daemonprocess `process_wait*`; the scratch, covstmt and procgroup coverage-named files.
- **Read in large part:** plugins `marketplace_migration_test.go`, `marketplaces_test.go`, `marketplaces_path_scrub_test.go`, `doctor_test.go`, `managed_publication_test.go`; launchconfig env and merge tests; the mergeq fixture helpers.
- **Function list or a short excerpt only:** plugins install, manifest_fallback, gc, list, locks, autoupgrade; launchconfig resolver, local_trust, args, schema; mcpresolve; credentials store; hubendpoint; codeworker; testredundancy; knobtable; the rest of daemonprocess.
- **Not opened:** repoaudit, gatesurface, shardrun, commitprovenance, httpguard, fuzzroutes, e2ecap, effortts, the smaller plugins files (components, catalog, atomic, git_*, lifecycle, explicit_rename), and launchconfig paths, trust, mcp_trust, worktree_identity, commit_provenance, admit, manager_start. I make no claim about these.

## Findings

### go-rest-3-1 (high, never-runs, cross-cutting): 108 launchconfig checks do not run in `make test`

`internal/launchconfig/behavior_program_fuzz_test.go:8-125` indexes 108 `check*(t)` functions (about 2,450 lines across the package) by a fuzz byte. `make test` selects `^(Test|Example)`, so none of them run there. They run in the fuzz lane and in a plain `go test ./...`. A failure shows as `seed#N`, no check can be selected by name, and mutating the selector only replays the same functions. All 108 are registered; none is orphaned.

The pattern also exists in `cmd/evener-hub/internal/fspaths` (40 checks), `cmd/evener-hub/internal/hubedge` (31) and `cmd/evener-hub/internal/hostlock` (5). `scripts/coverage/coverage-floors.txt:10` describes it as a known habit.

Fix: rename `checkX` to `TestX`, delete the program file and its row at `scripts/fuzz/fuzz-targets.txt:338`. `FuzzTestSkip` in `internal/devtool/gatesurface/gatesurface.go:22` still lists `LaunchConfigThreeStateRoundTrip`; remove it and regenerate `scripts/lib/gate-surface-lib.sh`, or the renamed test may still be skipped in the gate. Check for name collisions with the 66 existing tests. The launchconfig budget rows (`testing-budget.json:51`, `:213`) may need a rebaseline. About -125.

### go-rest-3-2 (high, over-testing): mergeq tests its own fixture's directory-trust checker

`internal/devtool/mergeq/gh_test.go:51-650` implements an ancestry and ACL trust walk for the directory that holds fake `gh` scripts: `fixtureBaseCandidates` :77, `fixtureChainTrusted` :146, `fixtureComponentReplaceable` :161, `localACLTools` :253, `fixtureReadACL` :310, `aclForeignWrite` :361, `darwinACLEntries` :441, `aclForeignGrant` :492, `execDirUnder` :559, `replaceableAncestor` :597, `widenedFixtureDir` :617. `TestMergEQFixtureBaseIsTrustedAndExecutable` (:1443-1941, 499 lines) then tests those helpers. Several of its cases skip when setfacl or getfacl is missing. Nothing outside this file uses them, and no production symbol is involved. testing.md rules out testing test-only helpers.

Fix: use `t.TempDir()` at the `fixtureExecDir(t)` call sites (32 matching lines including the definition), then delete the helpers and the test. Keep `writeExecutable` :654 and `pidGone` :665. `t.TempDir()` sits under a `MkdirTemp` directory that is private to the user.

Risk: on a host whose TMPDIR is noexec or group-writable, the fixture no longer relocates. A noexec TMPDIR fails the test and needs TMPDIR set. No production behavior loses coverage. About -1,100.

### go-rest-3-3 (high, duplicate-tests): three maketargetsdoc coverage files restate the real tests

`main_gaps_test.go` (1,046 lines), `main_edges_test.go` (120) and `main_coverage_test.go` (115) came from one statement-coverage commit (b21db7bd78). About 20 `TestParseFamily*` tests in package main exercise the `makefile` package, which has its own `parse_test.go`.

| Gap test line(s) | Survivor |
|---|---|
| 17, 227 | makefile/parse_test.go:127 |
| 215 | parse_test.go:137 |
| 240 | parse_test.go:100 |
| 253 | parse_test.go:217 |
| 562 | parse_test.go:249 |
| 577, 1024 | parse_test.go:20 |
| 596 | parse_test.go:184 |
| 609 | parse_test.go:228 |
| 621 | parse_test.go:163 |
| 972, 991 | parse_test.go:66, 52 |
| 636-673, 928-958 | render_test.go:17, 42, 70, 89, 145, 184 |
| 161, 174, 187, 200, 468, 795, 771 | render_test.go:319, 308, 272, 282, 293, 236, 328 |
| 131, 266, 286/504, 311, 333, 357, 736/750 | main_test.go:256, 219, 184, 198, 333, 94/119, 43 |
| 698, 711, 417 | main_edges_test.go:30, 12, 92 (then folded) |

Weak tests in the set:

- `main_coverage_test.go:93` TestGenerateOneMissingDoc never reaches the missing doc. Its fixture has no annotation block, so `ParseFamily` returns `ErrTargetUnannotated` first (`makefile/parse.go:156-158`; `generateOne` parses before it reads the doc). It passes because it only checks `err != nil`.
- `main_gaps_test.go:97` says in its own comment that it does not reach its branch.
- `main_gaps_test.go:648` passes `heading=true` and never checks a heading.
- `main_gaps_test.go:1045` is `var _ = fmt.Sprintf`, an import guard.

**Do not delete these outright.** The gap tests check error sentinels (`ErrBlockDetached`, `ErrBlockOnDirective`, `errRegionCount` and others) where the survivors check only `err != nil`.

Fix: give parse_test.go one `source -> sentinel` table and render_test.go one for `RewriteRegion`. Move the unique cases: directive with a pending block, block without a summary, rewrite error (edges:45), write failure on a read-only doc (edges:65), sorted `filesWithSuffix` (coverage:35), no-op rewrite, and a corrected missing-doc test. Then delete the three files. About -1,050.

### go-rest-3-4 (high, over-testing): plugins `coverage_*` fuzz files, and the seams that exist for them

Six files, 1,524 lines, all tagged `evenerfuzz`: `coverage_marketplaces` (357), `coverage_install` (313), `coverage_misc` (260), `coverage_source_manifest` (212), `coverage_doctor_gc` (193), `coverage_atomic_git` (189). Each is a "fuzz" target that ignores its input and has one seed. Many cases stub the internals and check only that some error came back, and several discard the result. `coverage_source_manifest_fuzz_test.go:14-46` just calls 19 existing Test functions again.

Thirty function-variable seams in production are swapped only by these files, and two (`marketplaceGitHeadSHA`, `sourcePathTree`) by no test:

- doctor.go: doctorAcquireLock, doctorReadDir, doctorRemove, doctorStat
- gc.go: gcReadDir, gcRemoveAll
- git.go: gitMkdirAll
- install.go: installEnsureFetched, installFetchSource, installLoadRegistry, installManifestVersion, installParseCatalog
- locks.go: lockMkdirAll, lockNow, lockOpenFile, lockSleep
- manifest_fallback.go: manifestMarshal, manifestMarshalIndent, manifestMkdirAll, manifestReadFile, manifestStat, manifestWriteFile
- marketplaces.go: marketplaceGitSparseClone, marketplaceMarshalIndent
- registry.go: marshalRegistry
- source.go: sourceGitClone, sourceGitHeadSHA, sourceRemoveAll, sourceSparseClone, sourceStat

This falls under the settled ruling to prune coverage files and keep real behavior tests.

Fix: first move the real behavior into ordinary tests: lock backoff capped at 200 ms, the SeedDefaultMarketplaces recheck under the lock, doctor's writable-probe failures, the install and upgrade failure tables, `List` order, and `DefaultRoot` without a home. Then delete the files, `scripts/fuzz/fuzz-targets.txt:554-559`, and every seam with no remaining test. Keep `lockSleep`; go-rest-3-6 uses it. About -1,200.

### go-rest-3-5 (medium, weak-oracle): the Linux EINTR cancellation test never polls

`internal/daemonprocess/process_wait_linux_test.go:20` says it pins that an interrupted poll cannot restart the full timeout. It passes `time.Now()` as the deadline, so `exitPollUntil` returns at its `remaining <= 0` check (`process_linux.go:106-111`) before calling the injected poll. The context it cancels is never passed to anything; the test only checks that its own context is cancelled. `TestLinuxProcessExitedHandlesInterruptedPoll` covers `exitPoll`, a different function, so the EINTR retry in `exitPollUntil` (:114) has no test.

Fix: use a short real deadline and a poll stub that always returns EINTR. Assert that the call returns not-gone, that poll ran more than once, and that the timeout argument never grows. Drop the unused context. Mutation: compute `remaining` once before the loop; the new test must fail. About +5.

### go-rest-3-6 (medium, flaky-risk): four plugins tests sleep to "make sure" a waiter is blocked

- `doctor_test.go:170` sleeps 200 ms so Doctor is waiting on the lock.
- `autoupgrade_test.go:297` sleeps 20 ms so sweep B has read its list.
- `locks_test.go:202` and `marketplace_migration_test.go:425` sleep 50 ms before cancelling.

On a loaded host the first two pass without testing anything: if Doctor or sweep B starts late, it sees the finished state and the race never happens. The last two can turn into a cancel-before-wait test.

Fix: every lock wait goes through `flockUntil`, which calls `lockSleep` when the lock is contended (`locks.go:352`). One small helper wraps `lockSleep` and closes a channel on its first call. The tests wait on that channel instead of sleeping. Mutation for doctor: read the registry before taking the lock. About -5.

### go-rest-3-7 (medium, duplicate-helpers): 23 one-off fake clients in mergeq_test.go

There are 23 client types besides `fakeClient`, about 580 lines with their comments, at lines 151, 863, 1222, 1286, 1305, 1357, 1407, 1485, 1567, 1627, 1652, 1738, 1767, 1855, 1958, 2009, 2157, 2234, 2476, 2507, 2522, 2537 and 2629. `drop_cancel_unix_test.go:21` adds `dropStub`. Most change one call: return an error, advance the clock, or cancel. `cancellingClient`, `deadlineRecordingClient` and `lateReplyClient` implement the whole interface by hand. There are also 19 hand-written `Clock{` literals, because the existing `fakeClock` copies its time; comments record two cases that first passed against the mutant for that reason.

Fix: add optional per-method hooks to the existing `fakeClient` (context and call number in, result out) and let it share a `*fakeClock`. Keep every test and assertion. Re-run each test's recorded mutation, since these pin narrow races. About -400.

### go-rest-3-8 (medium, duplicate-tests): overlapping mergeq cases

- `gh_test.go:961` and `:1950` are two tables over `graphqlRefusal` with the same loop, and the UNPROCESSABLE row appears in both. Merge into one table of nine rows.
- `mergeq_test.go:609` TestDropWithoutAClassifiableReasonStillNamesTheRun repeats the "unreadable event" row of `:179`, which checks the same class and run and also the printed reason. Delete it.
- `mergeq_test.go:271, 349, 384, 421, 452, 488, 526, 570` share one drop-and-resolve harness and vary the runs, the list error and the expected run. Fold to one table and keep every row. `:313` (no base, lookup skipped) can join if its call-count check stays.
- `gh_test.go:1341` and `:1358` (empty timeline, null node) become two rows.

Mutations: drop UNPROCESSABLE from the accepted types; return no run when the event is unreadable; ignore run conclusion or age when choosing a sibling. About -150.

### go-rest-3-9 (low, docs): mergeq comments tell history, and some sit above the wrong test

The two main files hold about 1,720 comment lines. At `mergeq_test.go:1040-1092`, doc comments for three other tests are stacked above `TestAConfirmedEnqueueThatIsGoneIsADropNotAFailure`. Others narrate review rounds: `gh_test.go:1993` "pins the fourth medium", `:1894` "The high:", `:109-117` "It used to ask the launcher". AGENTS.md puts history in commit messages.

Fix: move or drop the stranded comments and cut the rest to the invariant. Do this after findings 2, 7 and 8. Both files are over the 2,500-line guide now; finding 2 brings `gh_test.go` under it. About -500, all comments.

### go-rest-3-10 (medium, duplicate-tests): Remove and Rename twins in the sweep guard

In `marketplaces_test.go`, eight pairs build the same store layout and run one operation each: 1041/1055, 1093/1112, 1133/1158, 1186/1202, 1272/1288, 1309/1338, 1370/1403, 1500/1526.

Fix: one table of layouts run under both `remove` and `rename`. **Both operations must stay**, because each calls the guard separately. Keep the seeds that differ in 1186/1202 and 1500/1526 as row data. Mutation: remove the guard from each operation in turn; every "spares" row for that operation must fail. About -150.

### go-rest-3-11 (medium, duplicate-tests): the "names no path" family is written out longhand

`marketplaces_path_scrub_test.go` holds about 24 tests that build a manager and marketplace, inject one failure, run one operation, then check that the error has no path and names the marketplace. Sites: 144, 171, 194, 218, 242, 339, 360, 389, 415, 437, 592, 644, 674, 699, 729, 758, 802, 834, 870, 905, 928, 956, 983, 1035. The same shape appears in `marketplace_migration_test.go:2829, 2942, 2969, 2999, 3023`.

Fix: tables grouped by operation with columns for setup, injection, call, forbidden paths and expected sentinel. Reuse the stub helpers at `marketplaces_path_scrub_test.go:32-139`. Keep every row: each covers a different return site. Mutation: return the raw error at each site. About -200.

### go-rest-3-12 (medium, organization): marketplace_migration_test.go is 4,214 lines and skips the existing helpers

- It hand-writes `NewManager(t.TempDir())` plus `m.Stderr = io.Discard` 61 times (101 across the package). `newQuietManager` already exists at `marketplaces_path_scrub_test.go:23`.
- It installs its own write stub 8 times, for example at 2673, 2722, 2772 and 2876. `stubMarketplaceWriteFailingFile` exists at `marketplaces_path_scrub_test.go:62`.
- "This name is registered, alone" is spelled out about 38 times, and load-registry-or-fatal 48 times.

Fix: move the shared stubs and planting helpers to `marketplaces_helpers_test.go`, use them, and add `onlyMarketplace(t, mk, name)` and `mustLoadRegistry(t, m)`. Then split the file by topic: names, directory ownership, alias merges, marker recovery, failure and rollback. Move tests whole and prove it with `scripts/ops/test-inventory.sh`. No migration coverage is removed. About -350.

### go-rest-3-13 (low, organization): marketplaces_test.go is 3,410 lines

It covers add/replace, edit/rename, the sweep guard, refresh and registry re-keying. After finding 10, split it on those lines. Fix the merged doc comment above `readStoreFileIfAny`, which begins with `readStoreFile`'s. About 0.

### go-rest-3-14 (medium, duplicate-tests): doctor tests repeat one scaffold

`doctor_test.go:51-489` has eleven tests that write a one-entry registry, run Doctor and check one finding: 51, 73, 273, 297, 322, 350, 374, 397, 419, 445 and 468. `:273` and `:322` use identical fixtures and differ only in what they assert, so one test can hold both.

Fix: one table of `entry -> expected check, level, category, or absent check`. Keep the "no warning" rows. Mutation: invert each check's condition. About -110.

### go-rest-3-15 (medium, duplicate-tests): launchconfig per-field tests repeat the reflective suite

`layer_fields_test.go:90-163` checks every `Layer` field for a schema row, merge, wire round trip and arguments. These repeat it:

- `merge_coverage_test.go:9, 27, 44` (stale line-number comments; only provenance is extra)
- `coverage_test.go:33` checkMergeAdditionalLaunchFields

Fix: assert `Provenance[layerFieldKey(f)] == LayerGlobal` in `TestEveryLayerFieldSurvivesMerge`, naming any exception, then delete the four. Mutation: drop one field's merge line, then one provenance line.

Keep `merge_test.go:467`, which checks that lists append and launch wins, and `wire_test.go:170`, which checks the three SandboxNet states. The reflective suite covers neither. Three tests guard the removed raw-HTTP setting (`types_test.go:11`, `env_test.go:273`, `schema_test.go:194`); delete them unless someone still needs that guard. About -100.

### go-rest-3-16 (low, organization): files named for coverage

`scratch_coverage_test.go` (65), `scratch_gaps_test.go` (17), `covstmt_gaps_test.go` (34), `procgroup_gaps_test.go` (11), launchconfig `coverage_test.go` (104). Comments cite production line numbers. `TestReclaimOwnInvalidPrefix` (`scratch_coverage_test.go:59`) asserts nothing.

Fix: move the cases into the topical file. The two covstmt cases become rows in the overflow table at `covstmt_test.go:369`. Give the invalid-prefix test a planted directory that must survive. About -50.

### go-rest-3-17 (low, over-testing, cross-cutting): credentials FuzzPackageUnion replays eight unit tests

`internal/credentials/package_union_fuzz_test.go:12` ignores its input and calls eight existing tests plus one failure helper. The helper's claims are covered by `store_test.go:276` (no file refuses writes) and `:29` (environment never read). The one extra is that a refused `Set` leaves an existing value and folds the name's case.

Fix: add that assertion to `store_test.go:276`, then delete the file and `scripts/fuzz/fuzz-targets.txt:504`. Same pattern as go-rest-1-2. About -40.

### go-rest-3-18 (low, weak-oracle): tests that match error or log wording

- `launchconfig/io_test.go:138, 153, 170, 185`: "launchconfig: read/parse "
- `launchconfig/coverage_test.go:18, 28, 66`
- `covstmt_test.go:369-380` and `covstmt_gaps_test.go:17, 31`: "parsing ..."
- `scratch_gaps_test.go:14`: "not reclaiming"
- `marketplace_migration_test.go:1720, 1858, 1901, 1970, 2032, 3164, 3854`: "merged"

The negative "merged" checks are the risky ones: reword the warning and they pass forever. The store-state checks beside them already tell a merge from a rename.

Fix: drop the wording checks where state is asserted. Elsewhere use `errors.Is`/`errors.As` on the wrapped cause plus the path. Checks that an error contains **no** path are fine. About -20.

## Recommended sequence

1. Finding 1, so the gate runs these checks before anything else moves.
2. Findings 5 and 6: small fixes to tests that can pass without testing.
3. Findings 2, 3, 4 and 17, one PR each: the large deletions. Port sentinels and unique cases first in 3 and 4.
4. Findings 7 and 8, then 9.
5. Findings 10, 11, 12 and 14, then the split in 13.
6. Findings 15, 16 and 18.

Estimated total: about -5,500 lines, of which about 500 are comments. No product defect was found in this slice.

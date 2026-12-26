# Test audit: agent-session-tools-worktree

Scope: 36 files, 23,873 lines, all in `agent/`. File names below drop the `session_tools_worktree_` prefix where that is unambiguous (`errors:152` is `agent/session_tools_worktree_errors_test.go:152`); `test.go` is `session_tools_worktree_test.go`. `close`, `orphan`, `resume` and similar are `agent/session_worktree_<name>_test.go`.

This was a read-only audit. No test, build, benchmark or coverage run backs any number here. Line deltas are estimates. Every deletion needs the named survivor proven by a seeded mutation in its PR (`go run ./cmd/evener-dev/bin dev test-redundancy`).

## What was read

- **Read in full (20):** fault_fuzz, seed100_exact_fuzz, fuzz, covtest, dispose_covtest2, dispose_branches, branches, test.go, errors, remove, remove_order, switch, prune, scripted, unlock, adopt, orphan, lane_lock, switch_refusal, switch_ctx_refusal.
- **Read in part (8):** close (36 to 1430 of 1,569), create, create_refusal, stranded_own_marker, relock, resume, resume_scratch_unix, swap_scratch_unix.
- **Not opened (8), test names and grep counts only:** livework, sweep, child_lane, prune_owner_report, dispose_only, dead_anchor, scripted_fuzzhelpers, owner_liveness_rendezvous_linux.

## Assessment

The behavior coverage is strong. Lock ownership, close ordering, orphan reclaim and live-tree protection all have real tests with specific oracles, and `unlock` is the model to copy: it asserts typed sentinels. The drag comes from accretion:

- `errors` restates behavior files to pin message text.
- Two fuzz targets (2,109 lines) are example tests that ignore or barely use their input.
- `orphan` is 3,404 lines and holds four topics.
- Real git is the default harness (about 230 sites) even where evener's own decision is the subject.

No product defect was confirmed.

## Inventory

| Area | Files | Lines | Note |
| --- | --- | --- | --- |
| Operations | create 1,249; switch 1,117; remove 1,246; remove_order 98; prune 1,683; adopt 319; unlock 423; test.go 326; livework 697; dispose_only 208; dead_anchor 188; prune_owner_report 236 | ~7,700 | Main behavior suites |
| Error text | errors 692 | 692 | Mostly second copies |
| Coverage residue | branches 951; covtest 639; dispose_branches 382; dispose_covtest2 258 | 2,230 | Helper units, prose checks, unrelated subsystems |
| Fuzz | fault_fuzz 1,865; seed100 244; fuzz 280 | 2,389 | Only `fuzz` explores its input |
| Scripted harness | scripted 673; scripted_fuzzhelpers 173 | 846 | Second harness beside `scriptedLaneRepo` |
| Session lifecycle | close 1,569; resume 1,180; swap_scratch 1,102; sweep 580; relock 254; resume_scratch 196; child_lane 239; lane_lock 89; create_refusal 282; switch_refusal 136; switch_ctx_refusal 36; stranded 546; rendezvous 313 | ~6,500 | |
| Orphan reclaim | orphan 3,404 | 3,404 | Four topics |

## Findings

### 1. The errors file is a second, text-only copy of the behavior files (high, about -430)

`errors:21-29` says the behavior is already covered by the create/switch/remove/prune files and that this file exists to make "the error-TEXT contract explicit". `testing.md` forbids that oracle. The file has 29 `strings.Contains(err.Error(), ...)` checks.

| errors row | Survivor |
| --- | --- |
| 62 invalid name | create:963 |
| 82 bad base_ref | create:906 |
| 111 name exists | create:929 |
| 152 switch nonexistent | switch:397 |
| 195 by-path unregistered | switch:688 |
| 213 foreign session lock, 237 delegate marker | switch:354 (add the delegate marker as a row) |
| 261 remove foreign lock | remove:624 |
| 293 own-marker residue | remove:653 |
| 345 exit outside | switch:872 |
| 368 git too old | create:987 |
| 389 live work | remove:879 |
| 429 cross-creator | remove:922 |
| 453 no safe restore | remove:767 |

Move, do not delete: the zero-git-call assertions in 62 and 82, escape by symlink (321), empty remove name (184), prune dispatch (540), missing git binary (562), same-response ordering (614). Row 495 should assert `errWorktreeLocalEnvRequired`. Then delete the file.

### 2. Two fuzz targets are example suites behind a build tag (high, about -1,700)

- `FuzzWorktreeFaultLifecycleProgram` (fault_fuzz:27-85) uses byte 0 to pick one of 17 scenarios. `faultName` (:1611) only puts byte 1 in a lane name.
- `FuzzWorktreeSeed100ExactProgram` (seed100:18-23) discards its input: `func(t, _ []byte)`.
- Both are registered (`scripts/fuzz/fuzz-targets.txt:91`, `:525`), and `agent/testdata/fuzz` holds no worktree corpus. The commits say why they exist: "reach exact worktree fuzz coverage" (1a553650a0) and "cover worktree lifecycle error tails" (abd5c8c2a1).

Keep `FuzzWorktreeSessionProgram` (`fuzz-targets.txt:310`), which does explore. Run `test-redundancy unique` on the other two. Port only unique cases, untagged, to `scriptedLaneRepo`. Candidates: create-away and switch-away unlock failure rollback, sidecar write/update/delete failures, enter failure, restore-relock failure on remove/exit, unreadable metadata dir, prune sweep error dispositions. Then remove both targets and their registry rows.

### 3. orphan_test.go is 3,404 lines and mixes four topics (high, about -60)

- Prune orphan arm: 123-462, 2886-3036, 3269, 3328.
- Delegate revive, send and wake re-lock: 477-800, 1242-1320, 2811.
- Attention delivery: 1855-2290 (cold held lane, stop mid-presentation, busy commit, user stop). None of these calls prune.
- Activity evidence: 1414-1720, 2294-2800, 3038-3404.
- A shared-descendant fixture and its diagnostics fill 770-1190, and drive helpers 1731-1845. One timeout message (1592-1650) is a single dump of about 60 values.

Move whole tests into one file per topic, with fixtures in `worktree_delegate_lane_helpers_test.go`. Reduce the four attention timeout dumps to one helper.

### 4. Orphan-arm eligibility tests are near-clones (medium, about -130)

Tests at orphan:123, 249, 282, 308, 329, 351, 371, 403, 430 each build a repo, cut a delegate lane, seed a parent, prune with 7 days and check bucket plus lock. Make one table: name, marker owner, parent age, closure reason, setup hook, armed flag, wanted bucket, wanted lock. Keep 152 and 196 (livelock held, then released) and 2886 separate, since they are sequences.

### 5. The "lane spared" and "acknowledge the send" blocks are copied across orphan (medium, about -150)

The same block (prune at 7 days, not removed, not unlocked, still locked with the delegate's marker) appears at 1490, 1691, 2342, 2500, 2776 and 3133. One `requireLaneSpared` helper replaces six copies. The Complete-then-execute-plans block appears at 1367, 1517, 2371, 2530, 2650, 3054 and 3301, though `settleSendDelivery` (`delegate_messaging_test_helpers_test.go:261`) already does it and is used in this same file. That helper also completes earlier commits, so check that difference while converting.

### 6. Revive and wake tests rebuild a fixture the file already has (medium, about -130)

477, 523 and 632 differ in one step (unlock, foreign lock, delete directory) and one outcome: three rows. 574, 672, 722 and 2930 hand-write the cold fixture, restore, unlock, re-lock and first turn that `spawnRetainedDelegateLane` (1325) provides.

### 7. The covtest file holds four unrelated subsystems (medium, about -300)

`covtest`: sidecar and git helpers 21-210, nested jobs 215-416, queue 422-566, attention 570-639. Specific problems:

- The three `TestCovDrainAsSteerWithInput_*` tests (486, 498, 507) call a method defined in a test file (`session_queue_entrypoints_test.go:110`). Production has no such method, so they test a test adapter.
- NotProcessing (498) and CanceledCtx (507) assert only `err != nil`, and an idle session errors either way.
- `TestCovTrySteerWithProvenanceAndNotify` (476) covers only the empty message.
- `NoController2` (603) repeats the nil-guard topic in `session_attention_cov_test.go:57` and `nil_guards_covtest_test.go:38`.

Delete those, move real tests to their topical files, delete the file.

### 8. watchesTargeting has 15 tests for one predicate (medium, about -170)

There are 13 in `dispose_covtest2` and 2 in `dispose_branches` (191, 208). `dispose_covtest2:98`, `:111` and `dispose_branches:191` are the same scenario. Use one table that keeps ReceiverSessionMismatch, TerminalFlushReceiverMatch, ReceiverMatchInSubagent and DescendantReceiverClass as named rows. Comments there cite production line numbers; drop them.

### 9. Trivial and duplicate helper units (medium, about -300)

- branches:88 = dispose_branches:159 (metaDirForLane).
- branches:20 = test.go:141 (short SHA).
- branches:182 overlaps branches:148 (managed-dir containment).
- Six resolveBase tests (branches:279-352) and four partition tests (393-435) are tables.
- dispose_branches:239 is a subset of :121; :224 is a row of :74.
- dispose_branches:180 pins a constant. branches:261 checks non-nil. branches:135 and :767 check only non-empty. branches:750 covers only nil.
- `var _ = fmt.Sprintf` at the end of dispose_branches is dead.

### 10. Prose is the oracle for about 109 refusals (high, about -120, cross-cutting)

`strings.Contains(err.Error()` counts: errors 29, remove 17, switch 13, branches 12, create 11, prune 7, dispose_branches 6, adopt 5, livework 3, dispose_only 3, unlock 2. Beyond errors:

- list-summary wording: branches:477-568, 600-645; test.go:276-315.
- `TestPruneDescriptionConveysBulkCleanup` (test.go:317) asserts tool-description prose.
- `TestKeepWarningCopy_LumpedWording` (close:609) is copy only.
- adopt:112-127 pins two guarantee phrases.
- relock:82-86 and :104-108 assert a phrase is absent. If the warning is reworded, those tests pass whatever the code does.

`session_tools_worktree_unlock.go:15-18` shows the fix: four sentinels, and unlock tests use `errors.Is`. Add a few refusal sentinels per operation family (locked by another owner, unmanaged provenance, live work, dirty or unmerged, outside root). Keep path and lock-reason checks, which are data. Delete the pure-copy tests.

### 11. Seven git fault mechanisms (medium, about -170)

Shell shims: `gitFailOnArgsRepoShim` (close:218), `hideGitInRepo` (close:232), `gitLogRepoShim` (close:486) and `gitArgvRecordingRepoShim` (remove:77); the last two do the same job. In-process: `scriptedGitRunner`/`failGitArgsFrom` (`worktree_scripted_failures_test.go`), `withStrandedLaneRunner` (stranded:22), `worktreeFaults` (fault_fuzz:1625), plus inline wrappers at remove:978, 1076, 1141; close:1120, 1194; prune:1658; orphan:1290.

Standardize on the `worktreeGitRunner` seam. Convert the fail-on-args callers (close:885, 1011; prune:775, 804, 829, 1059, 1590) and log callers (close:548, 591; remove:491, 559) first. Check each `hideGitInRepo` caller, because some target main-root resolution, which may not pass through that seam. `writeExecUnderForkLock` stays: create:1231 uses it for a hook.

### 12. Real git runs where evener's decision is the subject (high for time, about -100)

Harness sites, real/scripted: close 37/0, prune 38/2, orphan 37/0, stranded 12/0, unlock 10/0, adopt 7/0. `testing.md:1618` puts real git at about a dozen subprocesses per test, against a few hundredths of a second scripted. Move to `scriptedLaneRepo`: close 806, 835, 881, 940, 972, 1006 and the unlock-own group 1041-1430; prune 448, 477, 770, 824, 1033, 1049, 1337, 1378, 1409; switch 185, 833; unlock 145-254. Keep real: ancestry, cherry and remote-tracking judgments, tracked-file dirtiness, prunable porcelain, branch checked out elsewhere, one adopt round trip, and one round trip per operation. The scripted model refuses `merge-base`, `cherry` and `rev-list --count`, so a wrong conversion fails loudly.

### 13. Stale comments send tests to real git (medium, about -30)

remove:28-37, 191-195, 476-478 and 939-947 say the scripted model reports every tree clean and that `merge-base` always succeeds. scripted:104-160 shows it derives untracked dirtiness from disk and refuses unmodeled verdicts. `findPruneEntry`'s comment (prune:311) says it fails when absent, but it returns nil. prune:466-476 admits its own test name is wrong. Fix this before finding 12.

### 14. Close release-budget test burns three seconds and can skip (medium, about -55)

close:1194 is serial, waits out 3/4 of a 4 second cascade budget, and calls `t.Skipf` on a loaded host, so it can stop testing without failing. `unlockOwnManagedWorktreeAtClose` takes the close context as an argument and derives its own deadline from `context.Background()` (`session_worktree_close.go:636-641`). Call it with a live context that has a large captured budget and a much shorter deadline, and assert the runner's deadline falls after that context's. No wait, no skip, parallel. Mutation: derive the pass from `closeCtx`.

### 15. Unlock-at-close tests are one table (medium, about -150)

close:1041, 1078, 1285 and 1313 plant a marker and check whether it survives: rows for own, parent's, delegate and foreign. close:764 is contained in 1041, whose occupied lane is the same case. close:691 and 728 are two policy rows.

### 16. Prune sweep and pagination clones (medium, about -300)

- Sweep 2: prune:1337, 1378, 1409, 1444, 1488, 1519, 1551 share seed, age, prune, find and assert; 842, 872 and 932 share a gone-branch fixture. Fold like the sweep 1 matrices (1095, 1167).
- Pagination: prune:49 is subsumed by branches:899 plus an offset-past-end row. prune:139 cuts 24 real worktrees and branches:847 cuts 8. Use scripted lanes.
- branches:572 repeats prune:531 except for its `merged` false check, which moves over.

### 17. Two scripted session harnesses and nine dispatch drivers (medium, about -260)

`scriptedWorktreeSession` (scripted:215-345 plus fuzzhelpers) and `scriptedLaneRepo` wrap the same `scriptedWorktreeGit` with near-identical config. Merge after finding 2 removes most callers. The manage_worktree dispatch body is copied at create:470, switch:80 and 100, remove:58, prune:30 and 255, unlock:16, adopt:22 and scripted:259; unlock:120-140 inlines it again. One `manage(t, op, args)` replaces them.

### 18. Shared harness lives in topical files (medium, about 0)

The package `TestMain` and base-repo fixture are in create:65-480. `wtRepo` helpers are in switch:50-115, remove:58, prune:26-425, close:107-240, sweep:44-90, resume:54-135 and orphan:43-120. `testing.md` says topical files never import each other. Move `TestMain` to `testmain_test.go` and the harness to `session_worktree_helpers_test.go`, as a pure move after the deletions.

### 19. Tests of test fixtures (medium, about -110)

- orphan:1192 re-executes the test binary to prove a fixture calls `t.Fatalf`, with two env constants and a signal writer (1170-1190).
- create:335 injects a setup error to check the fixture's cleanup root.
- close:70 tests restore order of `SetLaneClosePassBudget`, which production declares only for tests (`jobs.go:319`).

Delete these. Keep create:266 and :303 unless Jesse says otherwise: each guards a past CI failure of a package-wide fixture. Keep the scripted-model honesty tests (scripted:104, 144).

### 20. Serial tests without a serial reason (medium, about +10)

- unlock: 1 of 11 is parallel. Only 277 touches a process-wide hook (`setRetirementReleaseFault`). The rest use per-session state.
- lane_lock: 0 of 2, no global or env write.
- resume_scratch: 1 of 5.
- swap_scratch: 0 of 16, though `t.Setenv` appears in only four tests (308, 702, 773, 1011).
- switch:425, 451, 477, 545 are serial because they set `PATH`. `failAllWorktreeGit` (prune:428) reaches the same arms in parallel. Keep errors:562 as the one missing-binary test.

Add `t.Parallel()` where nothing process-wide is written. Read each scratch test for temp-root scans first.

### 21. Close-fence scaffolding is repeated (low, about -70)

remove:1076 and 1141, switch_refusal:70 and create_refusal:162 and 224 each write a runner that holds one git command while a close proceeds. One `holdGitCommand` helper covers all five. `switch_ctx_refusal` (36 lines) folds into `switch_refusal`. create_refusal:224 sleeps twice the budget (`time.Sleep(2 * budget)`); wait on the fence warning instead if the hook allows.

### 22. Permission injection checks uid instead of enforcement (low, about -20, cross-cutting)

`chmodReadOnly` (close:170) and remove:446 skip on `os.Getuid() == 0`. `testing.md` asks for an enforcement probe, but that probe lives in `cmd/evener-hub/internal/testperm`, which the agent module cannot import. Lock and unlock failures here are better injected at the git runner. Where the file system is the subject, move `testperm` somewhere importable.

### 23. Adopt's detached-HEAD and bad-name refusals are untested here (medium, about +25)

`session_tools_worktree_switch.go:316` refuses a directory name that fails `ValidateName`, and `:325` refuses a detached HEAD. The adopt tests cover outside root, foreign lock, branch mismatch and already managed. No test under `agent/` pairs adopt with a detached lane. Without the guard at 325, the mismatch check still refuses, so the risk is a poor message; the name guard has no such backstop. Add both as rows when the four adopt refusals become a table.

## Recommended sequence

1. Fix the stale harness comments (13) and add refusal sentinels (10).
2. Delete the errors file (1), covtest (7), and helper duplicates (8, 9, 19).
3. Run `test-redundancy` on the two fuzz targets, port unique cases, delete them (2).
4. Fold tables: orphan (4, 5, 6), prune (16), close (14, 15), adopt (23).
5. Merge harnesses and fault seams (11, 17, 21, 22), then convert real-git tests (12) and add parallelism (20).
6. Do the pure moves last: split orphan (3), relocate the harness (18).

Estimated net: about -4,700 lines of 23,873, before the overlap between findings 1, 10 and 12.

# Test audit slice: agent-execenv-sandbox-1

Scope: 132 test files, 34,588 lines, all in `agent/execenv/`. They hold 703 `Test` functions, 14 `Fuzz` targets and 311 `t.Parallel()` calls. Paths below are relative to `agent/execenv/` unless they start with a directory name.

## Health

The core of this slice is sound. The best tests compare the two implementations (plain and sandboxed, or ripgrep and native) through exact tables: `grep_shape_test.go`, `grep_arm_parity_unix_test.go`, `file_op_arm_parity_test.go`, `read_window_equivalence_test.go`. Budget tests assert typed errors and peaks, and grep timeouts use `synctest`. The supplied measurement run shows the package passing with no failures.

The drag is accretion around that core. Early example tests and coverage-wave files repeat what the tables now prove. Plain and sandboxed twins are written out twice. Setup for "no ripgrep", "this fake rg" and "fake command runtime" is copied per file. Four scripted programs hide unit contracts in fuzz targets that `make test` never runs. Nothing here rates high: I found no reachable product bug and no test seen to flake.

Statement coverage for `agent/execenv` in the supplied profile is 88.8% (6180 of 6958).

### What was read

I ran no tests. Timings and coverage come from the supplied `agent.test.json` and `agent.test.cov`; timings include contention on a loaded host.

- **Read in full or nearly so (about 75 files):** `local_test`, all coverage-label files, the grep suites, the glob budget, cancel and walk suites, `gitpath*`, `project_resolver*`, `list_dir_budget`, `dead_sandbox_root`, `dead_working_dir`, `file_op_arm_parity`, `local_edit_batch`, `read_file_v2`, the read cap and stall files, and the four program fuzzers.
- **Partly read:** `local_edit_match`, `local_env`, `probe_output_cap`, `glob_budget_unix`, `read_window_equivalence`, `command_runtime`, `buffered_output_drain`, `capped_output_port`, `detach`, `local_grepnative_fuzz`.
- **Function names only:** `project_files`, `local_pipe`, `dispose_scratch`, `line_window`, `codemode_fs_admission`, `confined_files`, `confined_files_delete`, `open_beneath_root`, `local_spawnenv_cache`, `read_window_cost`, `read_capped*` (other than the stall file), `local_search`, `ignore_read_ctx`, `glob_stat`, `local_fsfuzz`, `local_fuzz`, `gitignore_match_fuzz`.
- **Not opened (text searches aside):** the seven benchmark files, `detached_retirement_*`, `file_stat`, `local_scratch`, `login_shell_path_orphan`, `open_regular_*`, `apps`, `process_runtime_session_tmp`, `argv_cancellation`, `read_window_nul`, `read_window_cap`, `read_capped_overflow`, `read_ctx_unix`, `list_directory_modtime`, `list_dir_entry_parity`, `list_dir_budget_unix`, `launch_venv`, `filetool_capability`, `confined_files_other`, `race_*`, `glob_budget_toctou`.

No finding claims a duplicate in a file I did not open.

## Findings

Every deletion below needs its seeded mutation run at PR time with `go run ./cmd/evener-dev/bin dev test-redundancy`, against the named survivor. `net` is an estimate.

### agent-execenv-sandbox-1-1: Native grep modes are tested in three files (duplicate-tests, medium, net -380)

Example tests with `strings.Contains` checks sit under exact tables that prove the same modes.

| Behavior | Repeats | Survivor |
|---|---|---|
| content, files, count | `local_test.go:743, 1394, 1425, 1446, 1474, 1517`; `cov_s4_local_test.go:170, 181, 198`; `local_execseam_test.go:38` | `grep_shape_test.go:57` |
| context lines | `local_test.go:1029, 1057` | `grep_shape_test.go:57`, both arms |
| named file has no prefix | `local_test.go:852` | `grep_shape_test.go:57`, "one named file" |
| hidden directories | `local_test.go:801` | `glob_grep_scoping_test.go:101` |
| result cap | `local_test.go:936`, `cov_s4:237`, `local_grepnative_count_test.go:18` | `grep_truncation_test.go:71` |
| case-insensitive plus glob | `local_test.go:763`, `cov_s4:212, 223` | none exact: add table rows |
| invalid regex | `local_test.go:964`, `cov_s4:253` | keep one |
| binary file skipped | `local_test.go:826`, `cov_s4:261` | none exact: add a table row |

The arm parity table (`grep_arm_parity_unix_test.go:85`) only proves the arms agree. Both could start returning binary matches and it would still pass, so the binary row must state its expected output.

Plan: first add rows for case-insensitive, a brace glob and a binary file to the shape table. Then delete the repeats. Keep `TestGrepNative_ExplicitSymlinkRoots` (`local_test.go:885`), `TestBuildRipgrepArgs_DashPatternGetsLiteralSeparator` (984), the dash integration test (1009) and the relative-path fallback (`local_execseam_test.go:60`).
Mutations: drop the `(?i)` handling, the binary check, the glob filter, and the count sort.

### agent-execenv-sandbox-1-2: Over-cap grep disclosure is pinned by two files (duplicate-tests, medium, net -230)

- `TestGrepWalkDisclosesFilesPastTheReadCap` (`grep_oversize_test.go:195`) and `TestGrepSkipsFilesPastTheReadCap` (`grep_readcap_test.go:84`) use the same small.txt and big.txt fixture with a 64-byte cap. The first adds only-big and no-note cases. The second adds named reads.
- The sandboxed side repeats this: `grep_oversize_test.go:273, 298` against `grep_readcap_test.go:145`.
- `TestGrepDisclosesOverlongLinesInANamedOverCapFile` (`grep_oversize_test.go:139`) scans a 17 MiB line three times and took 2.8s. `grep_oversize_test.go:334` and `grep_oversize_scan_test.go:139` cover overlong lines with a small cap. Only its count mode is unique.
- `grep_pseudo_stream_unix_test.go:87` and `admit_readfd_unix_test.go:65` repeat the named-file step in `grep_pseudofs_test.go:131` and `170`.

Plan: one two-arm table with rows for walk content, files and count, only-big, no-note, named big and named small. Move the count check to the small-cap test, then delete the 17 MiB test and the two pseudo-root repeats.
Mutations: suppress the note in one mode; make the named read apply the walk cap; drop the overlong-line count.

### agent-execenv-sandbox-1-3: Environment policy is tested in process and again by spawning `env` (duplicate-tests, medium, net -170)

Spawning: `local_test.go:581, 601, 616, 639, 654, 671, 1244`. In process: `local_test.go:106, 1337, 1354`; `cov_s4_local_test.go:284, 306, 318, 333, 353, 366`. The four policies and "extras pass through" appear in both sets.

Plan: one `filteredEnvWithPolicy` table with parent variables, policy, extras, and wanted present and absent names. Keep every distinct row, including the language toolchain variables, the Go settings (353), and the TOKEN, PASSWORD and CREDENTIAL patterns. Keep one spawn test under CoreOnly with an extra, to prove the policy reaches the child. Replace the inline map loops at `local_test.go:1342, 1361` with `envToMap` (`cov_s4_local_test.go:379`).
Mutations: make ExecCommand ignore `EnvPolicy` (the spawn test must fail); remove one name from the core list and one deny pattern (the table must fail).

### agent-execenv-sandbox-1-4: Resolver and gitpath coverage tests repeat stronger tests (duplicate-tests, medium, net -330)

| Repeat | Survivor in `project_resolver_test.go` |
|---|---|
| `project_resolver_covtest_test.go:45` | 36 |
| covtest 56, 73 | 271, 263 |
| covtest 138 | 298 |
| covtest 154, 253, 268 | 366, 252 |
| covtest 171, `project_resolver_misc_covtest_test.go:11` | 207 |
| covtest 189, misc 50 | 374, 337 |
| misc 30 | 366 |

Several repeats only check that the root is non-empty.

- `DirsFromRootToCwd` is tested at `cov_s4_local_test.go:712` and `gitpath_mainroot_test.go:502, 512, 525, 533`. One table holds all of it.
- `gitpath_cache_unix_test.go:17` and `61` are the same test on two resolvers. Use a two-row table so both resolvers stay covered.
- The scripted-answer cases at `gitpath_mainroot_test.go:277-500` rebuild `fakeExecEnv` each time. Fold the empty, blank and unrelated-root answers into a table.

Keep: the unreadable `.git` case (misc 67), exec error and nonzero exit (covtest 106, 122, 205), and `TestEnvHasGitEntryAncestor` (227).
Mutations: memoize a stat error as absence in each resolver; accept a root that does not contain the working directory; treat a nonzero exit as success.

### agent-execenv-sandbox-1-5: Edit tests repeat one scaffold and one set of cases (duplicate-helpers, medium, net -520)

`local_edit_batch_test.go` has 1,776 lines. It builds the environment with the same line 43 times, reads the result back with `os.ReadFile(filepath.Join(dir` 52 times, and declares `finishCalled := false` 7 times. Most subtests write a file, edit it and compare bytes.

Plan: a table row of name, content, edits, and either wanted bytes or a wanted refusal. The runner always checks that a refusal leaves the file unchanged and never calls finish. Fold in Disjoint (18-92), Atomicity (94-177), Overlap (432), SelfOverlap (498), no-op (679-750), CRLF and BOM (752-918), and most of the blank-line fallback (1300-1776). Fold the `TestFindFuzzyMatchSpans_*` subtests in `local_edit_match_test.go:26-374` into the table shape already used there.
Then delete `cov_s4_local_test.go:464, 486, 504, 516` and `local_test.go:471, 496`, which those exact-byte cases cover.

Keep the permission, inode, symlink, filesystem-seam and confined tests separate.
Mutations: write before validating every edit; drop the BOM; accept an ambiguous fuzzy match; allow overlapping spans.

### agent-execenv-sandbox-1-6: Plain and sandboxed twins are written out twice, and one global seam exists for the plain half (duplicate-tests, medium, net -330)

- `list_dir_budget_test.go`, 9 pairs: 137/481, 228/516, 254/565, 370/540, 589/617, 640/667, 723/753, 807/833, 878/908.
- `glob_grep_scoping_test.go`, 6 pairs: 49/259, 79/289, 101/405, 141/190, 317/347, 367/385.

The arms are separate implementations, so both must keep running. Only the test body should be shared: loop over a small `{name, env}` pair and run each body as a subtest per arm. Keep arm-specific checks such as the mask test (`glob_grep_scoping_test.go:230`).

The plain twins count listings through the package variable `listDirRead` (`listdir.go:237`, stubbed at `list_dir_budget_test.go:36`). Both arms already report through `budget.listings` and `budget.onListing` (`listdir.go:323`, `securepath_fdops_unix.go:1237`). Use those, delete the seam, and let the tests run in parallel.

The sandboxed cancellation twin (516) never checks that the walk stopped; the plain one (228) does. The shared body should check both.
Mutations: per arm, ignore cancellation, skip the entry cap, and drop the exclusion count.

### agent-execenv-sandbox-1-7: `dead_sandbox_root_test.go` repeats its setup 22 times (duplicate-tests, medium, net -300)

The file has 879 lines. The check "masked denial, sensitive, and never the recovery error" is copied 7 times (202, 326, 408, 573, 615, 713, 876). Each test pins a different symlink layout, so every layout must stay as a row.

Plan: two tables, one for "refuses with the recovery error" and one for "keeps the masked denial". A row holds a layout function and the target path. Name rows by layout and drop the labels "F2 (roborev 42975, finding 2)", "F3" and similar.

`TestSandboxMutations_EquivalentRootsShareTheLivenessAnswer` (726) loops 200 times to beat map ordering and took 3.8s. Assert which cached descriptor is chosen, or cut the loop.

The refusal outcomes in `dead_working_dir_test.go:17`, `dead_sandbox_root_test.go:24` and `93` overlap the "deleted" rows of `file_op_arm_parity_test.go:140`. The parity table checks only the error class, so add "the root is still absent" to those rows before removing anything.
Mutations: resolve `..` lexically; check liveness on the wrong descriptor; test the mask after the dead-root check.

### agent-execenv-sandbox-1-8: Four "program" fuzzers are scripted unit tests that `make test` never runs (never-runs, medium, net -900)

`process_runtime_program_fuzz_test.go:32`, `gitpath_program_fuzz_test.go:25`, `local_operations_program_fuzz_test.go:30`, `local_edge_program_fuzz_test.go:24`: 1,711 lines behind the `evenerfuzz` tag.

The input only names a fixture or picks a grep mode. The same fixed script runs whatever the input is, twice, so mutation explores almost nothing. They do replay in CI through `make fuzz`. Developers running `make test` do not get them, and they are absent from the supplied coverage profile: `DetachAfterStart` in StreamCommand (`local_exec.go:521-523`) reads as uncovered there.

Plan: move the unique contracts into ordinary named tests, then delete the four targets and their rows in `scripts/fuzz/fuzz-targets.txt:187, 188, 189, 191`. Unique contracts:
- ExecArgv exit codes for cancel (130), deadline (124), start failure (127) and generic wait failure (1).
- StreamCommand signals once, honors cancellation, detaches after start, and is inert after completion.
- Submodule fallback call order.
- The `lookPathInEnv` table, blank venv paths, OS version caching, and write fault handling.

These are tests, so the ruling against deleting gate tooling does not apply. Keep the real fuzzers: edit, read window, ripgrep arguments, grep directory and native grep.
Risk: the fuzz registry and any count checks change with it. Coordinate with the `agent-cov-fuzz-files` slice.

### agent-execenv-sandbox-1-9: "No ripgrep" and "this fake rg" setup is copied per test (missing-kit, medium, net -130)

The line returning `errors.New("rg unavailable")` appears 24 times in 17 files, for example `grep_cancel_unix_test.go:56`, `grep_oversize_test.go:47, 153, 218, 350`, `grep_shape_test.go:61, 174` and `grep_truncation_test.go:77, 171`. About 22 more sites return a fixed rg path. `rgFakeRgEnv` already does the second job (`rg_capture_test.go:33`).

Plan: add `nativeGrepEnv(t, root)` next to `rgFakeRgEnv` in a grep helpers file and use both everywhere. That also removes the package-variable swap in `grepNativeEnv` (`cov_s4_local_test.go:153`) and `local_execseam_test.go:39, 61`.
Use the existing stubs where tests swap limits by hand: `stubGrepRetainedBytes` (`grep_truncation_test.go:100`) at `grep_overflow_exclusions_test.go:21` and `grep_rg_capture_test.go:60`. Write fake rg scripts through `writeExecFixture`, as `grep_rg_capture_test.go` does.

### agent-execenv-sandbox-1-10: Ripgrep oversize-note tests overlap (duplicate-tests, medium, net -120)

`TestRgArmLaunchesOneListingPerSearch` (`grep_rg_oversize_unix_test.go:233`) checks the entries and a non-empty note for both match and no-match. That is all 111 and 142 check. `TestRgArmOverCapNoteBytesAreStable` (329) compares the note's wording with golden files, which the copy rule forbids.

Plan: delete 111, 142 and 329 with `testdata/grepoversize/rg-arm-{match,nomatch}.txt`. In 233, compare with `grepOversizeNote(1)` so the count stays pinned. Keep 20 and 174.
Mutations: drop the note on no-match; launch the listing twice; report the wrong count.

### agent-execenv-sandbox-1-11: Seven fakes of `commandRuntime` (duplicate-helpers, medium, net -120)

`command_runtime_test.go:185`, `buffered_output_drain_test.go:24`, `capped_output_port_test.go:68`, `gitpath_cache_test.go:20`, `grep_argv_quoting_test.go:158`, `detach_test.go:376`, and `processRuntimeCommand` in the process program. Outside this slice, `shell_words_test.go:884` matches the inert one in `grep_argv_quoting_test.go`. Most methods in each are empty.

Plan: one inert base type and one fixed factory in `command_runtime_helpers_test.go`. The others embed it and override only what they script.

### agent-execenv-sandbox-1-12: Grep budget tests still describe two passes, and the file repeats its scaffolding (duplicate-tests, medium, net -130)

- `TestGrepIgnoreDiscoveryIsChargedToTheBudget` (`glob_ignore_budget_test.go:231`) and `TestGrepWalkIsChargedToTheBudget` (259) make the same call on the same fixture with different numbers. The comment at 253 says the walk and discovery share one pass. Keep 259, which also checks the kind.
- The comment above `TestGrepWalkStopsOnADirectoryWithTooManyEntries` (345-354) describes a separate earlier pass and names `TestGrepWalkCarriesTheEntriesRefusalWhenADirectoryGrowsAfterIgnoreDiscovery`. No such test exists.
- Comments are detached from their code at 18-20 and 226.
- `loadWholeIgnoreSet` (25) exists, yet the same whole-base load is inlined at 213, 408, 788, 879, 1086 and 1102. Check each filesystem wrapper before folding.
- `errors.AsType[*globBudgetError]` plus kind and op checks appears 14 times in this file. Add `requireBudgetRefusal(t, err, op, kind)` to `glob_budget_helpers_test.go`.

Mutation: stop charging listings in the grep walk; 259 must fail.

### agent-execenv-sandbox-1-13: Read-window tests repeat the "both entries agree" block and number-line cases (duplicate-helpers, medium, net -100)

`read_file_v2_test.go` compares the whole read with the windowed read 13 times (83, 244, 487, 510, 532, 602, 627, 659, 698, 729, 792, 877, 914). A `readBothWays(t, env, path, offset, limit)` helper shortens each one. The two subtests around 309-378 use one input and want one result: fold them.

`TestNumberLines` (`number_lines_test.go:5`) has three cases already in the golden table at `numberlines_bytes_test.go:41`: delete it. The comments in the golden file describe a bytes variant it does not exercise. Drop `v2` from the file name.
Mutations: number from zero; drop the final unterminated line.

### agent-execenv-sandbox-1-14: Tests whose checks cannot catch what they name (weak-oracle, medium, net -110)

| Test | Problem | Action |
|---|---|---|
| `TestRgListingCountRetainsNothing` (`grep_rg_listing_bounds_unix_test.go:31`) | The comment promises an allocation measure; the body checks only `count == 1` | Retitle as a counting test, or delete. Retention survivor: `TestRgListingCounterRetainsNothing` (66) |
| `TestGrepAccum_ClonesRowTextAwayFromFileBuffer` (`grep_structured_test.go:10`) | The first half computes `textPtr` and never checks it | Keep the `emitLine` half |
| `TestExecCommand_UsesNonLoginShell` (`local_test.go:1227`) | `bash -l -c` does not change `$0`, so a login flag passes | Delete. Survivor `TestShellCommand_ReturnsValidCmd` (1155) |
| `TestExecCommand_ShellSelection` (1085) | Echoes hello and never checks which shell ran | Delete, same survivor |
| `TestExecCommand_SIGTERM_ThenSIGKILL_Escalation` (1315) | Passes if SIGTERM alone ended it | Add `elapsed >= terminateGrace`, as `cov_w2conc_streamcommand_test.go:60` does |
| `TestProcessGroupGuards_NonPositivePID` (`cov_s4:702`) | Same four calls as `agent/execsupport/procgroup/procgroup_test.go` | Delete |
| `TestLoadIgnoreSet_SkipFile` (`gitignore_covtest_test.go:116`) | Never checks the skip | Assert it |

The survivor compares the exact argument list (`-o pipefail -c`). Adding `-l` in `shellCommand` is the mutation it must catch.

### agent-execenv-sandbox-1-15: Assertions on message wording (weak-oracle, medium, net 0)

The testing guide forbids matching copy. Sites:
- `local_test.go:166, 339, 416, 435, 486, 975`
- `cov_s4_local_test.go:256, 477, 496, 499, 511, 525, 646`
- `grep_partial_timeout_test.go:442, 480, 497, 513, 549, 552`
- `project_resolver_test.go:41`; `project_resolver_covtest_test.go:49, 66, 131, 147`
- `probe_output_cap_test.go:70, 107`; `context_truncation_test.go:69, 96`; `open_beneath_root_test.go:138, 258, 288`
- `grep_rg_oversize_unix_test.go:53`; `grep_rg_capture_test.go:72`; `grep_rg_overflow_test.go:89`; `grep_overflow_exclusions_test.go:59`; `command_capture_cap_test.go:42`; `grep_truncation_test.go:43`
- `local_edit_batch_test.go:408, 1079`, and `TestEditMissShowsOriginalDrift` (233), whose 18 rows match a full sentence
- `local_operations_program_fuzz_test.go:106, 121, 130, 135, 139, 144, 299`

Several go away with other findings. For the rest, use typed errors, truncation flags, `grepTruncationNote(n)`, or the file on disk. For the drift test, check the reported line, column and differing text as values. Checks that a suggestion names a real file, such as `session_tools.go` at `local_test.go:416`, are behavior: keep them and drop the "Did you mean" half.

### agent-execenv-sandbox-1-16: Cancellation tests that can pass early, and fixed waits (flaky-risk, medium, net -60)

- `TestReadWindowReportsCancellationNotAStall` (`read_window_err_test.go:52`) starts the read in a goroutine and cancels at once. It can pass on the entry check without ever parking a read. `signalingDeadlineReader` (`read_bounded_ctx_test.go:16`) is the same fake plus a "read started" signal: use it and delete `windowStallFile` (19-46).
- `TestSandboxedGrepStreamSearchReturnsTheCancellationError` (`grep_oversize_scan_test.go:103`) cancels after 10ms and passes even if the scan has not begun.
- Upper time bounds: `local_test.go:63, 82-101, 1289, 1331`; `grep_cancel_unix_test.go:117`.
- Hand-written polling beside `internal/testwait.Until`: `grep_cancel_unix_test.go:92-111`, `grep_rg_listing_bounds_unix_test.go:142-157`, `grep_oversize_scan_test.go:39`, and `detach_test.go:345-364`, whose helper has its own test at 422.

Plan: signal that the read has started before cancelling, use `testwait.Until`, and keep time bounds only as hang guards.

### agent-execenv-sandbox-1-17: Fixtures larger than the contract needs (slow, medium, net -5)

- `TestGrepNativeArmsDifferOnSymlinksAndMissingTargets` (`grep_arm_parity_unix_test.go:169`) writes two files past the real 16 MiB cap; 2.04s. Its sibling at 85 stubs the cap to 64 KiB. Stub it here too.
- The 17 MiB overlong-line test (finding 2; 2.8s) and the 200-iteration loop (finding 7; 3.8s).

`TestStartRefusalAppliesOnlyToTheUnwrappedArgvRoute` shows 4.22s but does no heavy work, so I read that as contention.

### agent-execenv-sandbox-1-18: Serial tests with no stated reason (slow, medium, net 0)

The guide makes agent tests parallel by default, with a comment on any serial test. A text scan for environment changes, stubs and known package swaps found none in these serial tests:

| File | Tests | Serial with no visible reason |
|---|---:|---:|
| `local_test.go` | 62 | 50 |
| `cov_s4_local_test.go` | 42 | 27 |
| `gitpath_mainroot_test.go` | 23 | 21 |
| `project_resolver_test.go` and both covtests | 41 | 41 |
| `glob_grep_scoping_test.go` | 13 | 13 |
| `glob_walk_test.go` | 15 | 10 |
| `glob_cancel_test.go` | 11 | 9 |

The scan is a candidate list. Read each test before marking it parallel, and run the race lane. Do this after the deletions. I have not measured the gain; the tests are mostly short.

Budget tests stay serial because limits such as `maxGlobDirListings` and `grepMaxFileBytes` are package variables. `GlobBudget` already takes per-call overrides for some limits (`search_patterns.go:363`). Extending that is a production change and optional.

### agent-execenv-sandbox-1-19: Seven files are named for coverage work (organization, medium, net -90)

`cov_s4_local_test.go`, `cov_w2conc_streamcommand_test.go`, `gitignore_covtest_test.go`, `project_resolver_covtest_test.go`, `project_resolver_misc_covtest_test.go`, `command_runtime_covtest_test.go`, `local_covtest_test.go`. AGENTS.md bans these names. Test names carry them too (`TestW2Conc_*`, `TestCov*`, `FuzzFc2*`).

Most of what remains after findings 1, 3, 4 and 5 is real behavior, so move it whole:
- The matcher cache tests in `gitignore_covtest_test.go` go to `ignore_matcher_cache_test.go`. Fold the six `TestIgnoreSet_Matches_*` tests (17-92) into a table; their comments cite stale production line numbers. `countCompiles` (161) and `countEntryPointCompiles` (426) are one helper.
- The three StreamCommand tests go to `stream_command_signal_test.go`.
- `cov_s4_local_test.go` leftovers go to the env, edit and glob files.
- Renaming `FuzzFc2*` needs the registry rows at `scripts/fuzz/fuzz-targets.txt:425-426`.

Prove moves with `scripts/ops/test-inventory.sh`.

### agent-execenv-sandbox-1-20: Small-file sprawl, history comments and dead Windows skips (organization, low, net -150)

- 29 files start with `grep_`, 13 with `read_`, 9 with `glob_`. 26 files are under 65 lines. Merge by topic when a file is touched: grep read cap and oversize, grep ripgrep capture, grep cancellation, read caps.
- 130 lines in 56 files carry issue numbers, review rounds or reviewer names. Examples: `dead_sandbox_root_test.go:717`, `grep_shape_test.go:48`, `dead_working_dir_test.go:11`. Keep the invariant and drop the history.
- About 24 `runtime.GOOS == "windows"` branches can never run on supported platforms, for example `local_test.go:692, 725` and `local_edit_batch_test.go:1130, 1153, 1234`.

### agent-execenv-sandbox-1-21: `buildRipgrepArgs` has no production caller (dead-code, low, net -10)

`local_search.go:210` is called only from `fuzz_fc2_grepargs_test.go:35, 37`. Production uses `buildRipgrepArgsWithFilters`. Point the fuzz test at that function, with a nil or one-item filter list, and delete the wrapper.

### agent-execenv-sandbox-1-22: Reachable behavior with no test in the measured run (coverage-gap, medium, net +130)

- **Read paging at the byte cap.** `read_window.go:1288-1306` stops early when a long partial line cannot fit after earlier rows. 1131 and 1329-1332 handle a row crossing the cap in the tail scan and at end of file. These choose where the next page starts. Add rows to the read-window equivalence test with a long line, spanning chunks, after ordinary rows. The single-line arm at 1288 may be unreachable once a row has been emitted: confirm, then delete it if so.
- **Atomic write cleanup.** `securepath_fdops_unix.go:1367-1376` removes the temporary file after a failed chmod or write. The `secureWrite` seam already exists. Fail the write, then assert that the target is unchanged and no temporary file is left.
- **Ancestor ignore rules in project listing.** `project_files_unix.go:183-185, 265-298`: cancellation and masked ancestors.
- **A rule stripped to nothing.** `gitignore.go:225-230`.

Most other uncovered lines are system-call error returns. I would not chase them. The evenerfuzz-tagged tests are not in this profile, so check each gap against them first.

### agent-execenv-sandbox-1-23: Small duplicate groups (duplicate-tests, low, net -150)

- `TestShellEscape` (`cov_s4_local_test.go:825`) and the table at `local_covtest_test.go:125`: move the missing rows into the table.
- `TestDetectImageFormat*` (`cov_s4:777, 809, 817`): one table.
- `TestCovEnsureUnderRoot` (`local_covtest_test.go:103`) and `local_root_containment_test.go:7`: one table.
- Directory listing flags and depth: `local_test.go:508, 543` and `cov_s4:660`.
- Four wrappers that count directory reads across `glob_walk`, `glob_budget` and `glob_cancel` tests: one recording filesystem.

Leave `TestLoadIgnoreSetReportsCancellation` and its mid-walk siblings alone; they pin different branches.

## Recommended sequence

1. Delete repeats that already have exact survivors, and tests with no check (findings 1, 4, 10, 14).
2. Turn the four program fuzzers into named tests (8), so the contracts are in `make test` before other refactors.
3. Add the grep setup helper and fold the over-cap tests (9, 2, 17).
4. Fold the env, edit and read-window tests into tables (3, 5, 13).
5. Share the plain and sandboxed bodies and remove `listDirRead` (6), then the dead-root tables (7).
6. Shared runtime fake, budget helper and cancellation fixes (11, 12, 16).
7. Add the missing coverage (22).
8. Renames, merges, comments and parallel marking last (19, 20, 18), to avoid conflicts with the moves above.

Estimated total: about 4,200 fewer lines. The estimates overlap in places, chiefly where findings 1, 3, 4, 5 and 19 touch the same coverage-label files.

## Inventory

| File | Lines | Tests | Fuzz | `t.Parallel()` |
|---|---:|---:|---:|---:|
| local_edit_batch_test.go | 1776 | 13 | 0 | 53 |
| glob_ignore_budget_test.go | 1601 | 39 | 0 | 0 |
| local_test.go | 1565 | 62 | 0 | 2 |
| list_dir_budget_test.go | 931 | 25 | 0 | 14 |
| read_file_v2_test.go | 917 | 8 | 0 | 12 |
| dead_sandbox_root_test.go | 879 | 22 | 0 | 22 |
| cov_s4_local_test.go | 844 | 42 | 0 | 0 |
| glob_budget_test.go | 809 | 19 | 0 | 0 |
| glob_walk_test.go | 788 | 15 | 0 | 0 |
| project_files_test.go | 779 | 7 | 0 | 20 |
| process_runtime_program_fuzz_test.go | 768 | 0 | 1 | 0 |
| local_edit_match_test.go | 731 | 9 | 0 | 30 |
| grep_partial_timeout_test.go | 728 | 16 | 0 | 0 |
| gitignore_covtest_test.go | 709 | 19 | 0 | 10 |
| local_env_test.go | 655 | 18 | 0 | 0 |
| local_fsfuzz_test.go | 552 | 0 | 2 | 0 |
| gitpath_mainroot_test.go | 539 | 23 | 0 | 0 |
| local_fuzz_test.go | 511 | 0 | 4 | 0 |
| codemode_fs_admission_unix_test.go | 456 | 6 | 0 | 5 |
| detach_test.go | 439 | 10 | 0 | 1 |
| glob_grep_scoping_test.go | 436 | 13 | 0 | 0 |
| grep_oversize_test.go | 399 | 8 | 0 | 2 |
| project_resolver_test.go | 383 | 21 | 0 | 0 |
| probe_output_cap_test.go | 374 | 11 | 0 | 2 |
| local_pipe_test.go | 370 | 5 | 0 | 6 |
| dispose_scratch_unix_test.go | 363 | 11 | 0 | 0 |
| grep_rg_oversize_unix_test.go | 360 | 6 | 0 | 0 |
| glob_cancel_test.go | 353 | 11 | 0 | 0 |
| gitpath_program_fuzz_test.go | 351 | 0 | 1 | 0 |
| local_operations_program_fuzz_test.go | 339 | 0 | 1 | 0 |
| grep_timeout_test.go | 338 | 4 | 0 | 0 |
| line_window_test.go | 329 | 11 | 0 | 15 |
| local_grepnative_fuzz_test.go | 319 | 0 | 1 | 0 |
| local_spawnenv_bench_test.go | 318 | 0 | 0 | 0 |
| read_window_equivalence_test.go | 317 | 5 | 0 | 7 |
| grep_shape_test.go | 308 | 3 | 0 | 0 |
| open_beneath_root_unix_test.go | 291 | 8 | 0 | 8 |
| file_op_arm_parity_test.go | 287 | 3 | 0 | 4 |
| confined_files_test.go | 284 | 8 | 0 | 6 |
| project_resolver_covtest_test.go | 275 | 16 | 0 | 0 |
| command_runtime_test.go | 274 | 6 | 0 | 2 |
| confined_files_delete_unix_test.go | 272 | 6 | 0 | 5 |
| local_spawnenv_cache_test.go | 266 | 9 | 0 | 0 |
| read_capped_unix_test.go | 259 | 9 | 0 | 7 |
| login_shell_path_orphan_unix_test.go | 256 | 5 | 0 | 1 |
| local_edge_program_fuzz_test.go | 253 | 0 | 1 | 0 |
| glob_budget_unix_test.go | 249 | 4 | 0 | 0 |
| grep_pseudofs_test.go | 246 | 5 | 0 | 2 |
| gitignore_perf_test.go | 236 | 0 | 0 | 0 |
| grep_truncation_test.go | 229 | 5 | 0 | 3 |
| list_dir_budget_unix_test.go | 220 | 6 | 0 | 0 |
| read_window_cost_test.go | 217 | 3 | 0 | 3 |
| grep_arm_parity_unix_test.go | 214 | 2 | 0 | 2 |
| buffered_output_drain_test.go | 208 | 2 | 0 | 0 |
| detached_retirement_external_test.go | 205 | 2 | 0 | 0 |
| file_stat_test.go | 200 | 4 | 0 | 2 |
| grep_oversize_scan_test.go | 192 | 4 | 0 | 0 |
| capped_output_port_test.go | 190 | 4 | 0 | 1 |
| grep_rg_ignored_unix_test.go | 187 | 4 | 0 | 0 |
| grep_readcap_test.go | 180 | 3 | 0 | 1 |
| fuzz_fc2_grepargs_test.go | 178 | 0 | 2 | 0 |
| local_scratch_test.go | 176 | 3 | 0 | 3 |
| grep_argv_quoting_test.go | 170 | 1 | 0 | 0 |
| grep_control_path_test.go | 168 | 7 | 0 | 7 |
| grep_rg_listing_bounds_unix_test.go | 167 | 3 | 0 | 0 |
| gitpath_cache_test.go | 167 | 3 | 0 | 0 |
| read_window_err_test.go | 161 | 4 | 0 | 4 |
| grep_percall_bench_test.go | 148 | 3 | 0 | 0 |
| glob_budget_helpers_test.go | 147 | 0 | 0 | 0 |
| local_covtest_test.go | 146 | 5 | 0 | 0 |
| open_regular_unix_test.go | 144 | 4 | 0 | 4 |
| read_capped_stall_test.go | 140 | 3 | 0 | 2 |
| read_bounded_ctx_test.go | 140 | 2 | 0 | 2 |
| git_exec_bench_test.go | 139 | 0 | 0 | 0 |
| apps_test.go | 139 | 2 | 0 | 0 |
| command_runtime_covtest_test.go | 138 | 7 | 0 | 0 |
| read_capped_test.go | 132 | 6 | 0 | 6 |
| read_capped_sandbox_unix_test.go | 132 | 3 | 0 | 1 |
| detached_retirement_export_test.go | 128 | 0 | 0 | 0 |
| cov_w2conc_streamcommand_test.go | 125 | 3 | 0 | 0 |
| grep_cancel_unix_test.go | 121 | 3 | 0 | 0 |
| process_runtime_session_tmp_test.go | 112 | 1 | 0 | 1 |
| grep_pseudo_stream_unix_test.go | 111 | 2 | 0 | 0 |
| grep_rg_capture_test.go | 102 | 1 | 0 | 0 |
| read_window_nul_test.go | 101 | 1 | 0 | 5 |
| context_truncation_test.go | 99 | 2 | 0 | 2 |
| grep_alias_routing_unix_test.go | 98 | 2 | 0 | 1 |
| gitpath_cache_unix_test.go | 96 | 2 | 0 | 0 |
| grep_structured_test.go | 94 | 2 | 0 | 2 |
| argv_cancellation_test.go | 94 | 1 | 0 | 0 |
| grep_rg_overflow_test.go | 93 | 1 | 0 | 0 |
| gitpath_test.go | 90 | 3 | 0 | 0 |
| dead_working_dir_test.go | 88 | 3 | 0 | 3 |
| ignore_read_cap_test.go | 86 | 1 | 0 | 0 |
| project_resolver_misc_covtest_test.go | 85 | 4 | 0 | 0 |
| list_dir_entry_parity_unix_test.go | 85 | 1 | 0 | 0 |
| admit_readfd_unix_test.go | 85 | 2 | 0 | 0 |
| local_execseam_test.go | 82 | 3 | 0 | 0 |
| launch_venv_unix_test.go | 79 | 1 | 0 | 0 |
| grep_stream_routing_unix_test.go | 79 | 1 | 0 | 0 |
| numberlines_bytes_test.go | 76 | 2 | 0 | 0 |
| gitignore_match_fuzz_test.go | 75 | 0 | 1 | 0 |
| grep_fifo_unix_test.go | 70 | 1 | 0 | 1 |
| list_directory_modtime_test.go | 64 | 1 | 0 | 3 |
| read_window_cap_test.go | 63 | 1 | 0 | 0 |
| read_capped_overflow_unix_test.go | 63 | 1 | 0 | 0 |
| gitpath_fifo_pointer_test.go | 63 | 1 | 0 | 1 |
| grep_overflow_exclusions_test.go | 62 | 1 | 0 | 0 |
| grep_skipping_test.go | 61 | 1 | 0 | 1 |
| gitignore_stream_unix_test.go | 60 | 1 | 0 | 1 |
| command_capture_cap_test.go | 59 | 1 | 0 | 1 |
| local_grepnative_count_test.go | 57 | 1 | 0 | 0 |
| grep_stream_cancel_unix_test.go | 55 | 1 | 0 | 1 |
| read_ctx_unix_test.go | 48 | 2 | 0 | 2 |
| grep_timeout_bench_test.go | 48 | 0 | 0 | 0 |
| glob_stat_unix_test.go | 48 | 1 | 0 | 0 |
| glob_budget_toctou_unix_test.go | 48 | 1 | 0 | 0 |
| local_search_test.go | 44 | 1 | 0 | 2 |
| mutator_test.go | 38 | 1 | 0 | 1 |
| grep_unbounded_file_test.go | 37 | 1 | 0 | 1 |
| grep_feed_bench_test.go | 36 | 0 | 0 | 0 |
| filetool_capability_unix_test.go | 32 | 1 | 0 | 0 |
| open_regular_linux_test.go | 31 | 1 | 0 | 1 |
| confined_files_other_test.go | 31 | 1 | 0 | 1 |
| ignore_read_ctx_test.go | 29 | 1 | 0 | 1 |
| numberlines_bench_test.go | 26 | 0 | 0 | 0 |
| capped_output_test.go | 24 | 1 | 0 | 1 |
| number_lines_test.go | 18 | 1 | 0 | 1 |
| local_root_containment_test.go | 14 | 1 | 0 | 0 |
| grace_test.go | 9 | 0 | 0 | 0 |
| race_enabled_test.go | 5 | 0 | 0 | 0 |
| race_disabled_test.go | 5 | 0 | 0 | 0 |

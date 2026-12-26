# Test audit slice: agent-execenv-sandbox-2

Paths are relative to `agent/`. `S/` is `agent/sandbox/`, `X/` is `agent/execenv/`. No tests, builds or benchmarks were run. Net line changes are estimates, and every removal still needs the seeded-mutation proof named in its finding.

## Health

The slice tests real behavior well: real files, real descriptors, typed denials, real git, and a shared golden contract table. The cost is repetition. The same policy literal, content-root fixture and mask matrix are rebuilt test by test, so `S/env_floor_test.go`, `S/content_roots_test.go` and the state-mask files are several times longer than the rules they pin. Two Linux-tagged fuzz files and one sandbox fuzz file are fixed programs, not searches: they mix useful assertions with calls whose results are discarded, and they are the only users of about 20 replaceable production variables. The macOS backend has a strong live suite that no CI job runs. One test claims to cover a file-descriptor recheck that it never reaches. No product defect was found.

### What was read

- In full or nearly: `S/env_floor`, `content_roots`, `bwrap`, `resolve`, `argvtest_helpers`, `developer_tools`, `state_mask`, `state_root_mask`, `config_mask`, `denial`, `policy`, `contract`, the three `S/*_covtest` files, `fuzz_policy_assembly`, `fuzz_probe`, `fuzz_contract_structural`, `contract_harness_fuzz`, `fixture_home_audit`, `sandboxtest/contract_test`; `X/rg_capture`, `sandbox_escape`, `sandbox_tools`, `securepath_test`, `securepath_covtest`, `runtime_edges_fuzz`, `securepath_edge_program_fuzz`, `stale_carve_out_fd_unix`, `testmain`.
- In part: `S/git_global_config`, `mcp_oauth_mask`, `seatbelt`, `seatbelt_live`, `probe_adoption_linux`, `gitsurface`, `reroot`, `probe_inconclusive`, `managed_content_clean`, `sandboxtest/prober_test`; `X/sandbox_content_roots`, `sandbox_lifecycle_program_fuzz`, `shell_words`, `streaming`, `stream_reap_unix`, `rungit`.
- Function names or grep hits only: every other file in the inventory, including `S/backend`, `probe`, `session_tmp`, `session_scratch*`, `gitdir`, `code_worker`, `rootguard`, `managed_content_*`, `bwrap_integration`, `reroot_integration`; `X/sandbox_lifecycle`, `securepath_program_fuzz`, the grant, race and stat-recheck files, and `read_window_*`. No finding claims those are clean.

## Inventory

114 files, 34,475 lines, 783 `Test` functions, 351 `t.Parallel()` calls (subtests included).

| File | Lines | Tests | Fuzz | `t.Parallel()` calls | Build tag |
|---|---:|---:|---:|---:|---|
| sandbox/env_floor_test.go | 1613 | 55 | 0 | 0 |  |
| sandbox/seatbelt_live_test.go | 1348 | 27 | 0 | 0 | darwin |
| sandbox/bwrap_test.go | 1247 | 46 | 0 | 0 | linux |
| sandbox/seatbelt_test.go | 1163 | 23 | 1 | 19 |  |
| sandbox/content_roots_test.go | 1080 | 39 | 0 | 4 |  |
| sandbox/resolve_test.go | 1072 | 39 | 0 | 18 |  |
| execenv/sandbox_tools_test.go | 1033 | 29 | 0 | 38 |  |
| execenv/rg_capture_test.go | 960 | 29 | 1 | 23 |  |
| execenv/securepath_program_fuzz_test.go | 954 | 0 | 1 | 0 | evenerfuzz |
| execenv/sandbox_lifecycle_test.go | 944 | 16 | 0 | 0 |  |
| execenv/shell_words_test.go | 885 | 12 | 0 | 21 |  |
| sandbox/probe_adoption_linux_test.go | 844 | 4 | 0 | 0 | linux |
| sandbox/fuzz_policy_assembly_test.go | 814 | 0 | 1 | 0 | evenerfuzz |
| sandbox/backend_test.go | 718 | 20 | 0 | 0 |  |
| execenv/sandbox_content_roots_test.go | 668 | 19 | 0 | 3 |  |
| sandbox/bwrap_integration_test.go | 574 | 12 | 0 | 0 |  |
| sandbox/session_tmp_test.go | 543 | 8 | 0 | 0 | darwin or dragonfly or freebsd or linux or netbsd or openbsd or solaris |
| sandbox/mcp_oauth_mask_test.go | 517 | 6 | 0 | 19 |  |
| sandbox/git_global_config_test.go | 494 | 11 | 0 | 13 |  |
| sandbox/gitdir_test.go | 476 | 12 | 0 | 11 |  |
| execenv/runtime_edges_fuzz_test.go | 453 | 0 | 1 | 0 | evenerfuzz && linux |
| execenv/securepath_edge_program_fuzz_test.go | 435 | 0 | 1 | 0 | evenerfuzz && linux |
| execenv/streaming_test.go | 415 | 7 | 0 | 0 | linux or darwin |
| execenv/securepath_test.go | 415 | 11 | 0 | 11 |  |
| sandbox/managed_content_clean_test.go | 412 | 9 | 0 | 0 |  |
| sandbox/code_worker_test.go | 404 | 8 | 0 | 9 |  |
| sandbox/reroot_integration_test.go | 395 | 6 | 0 | 0 |  |
| sandbox/probe_test.go | 391 | 17 | 0 | 16 |  |
| sandbox/session_scratch_tree_unix_test.go | 387 | 14 | 0 | 0 | unix |
| execenv/securepath_grant_target_test.go | 370 | 6 | 0 | 4 | linux or darwin |
| sandbox/session_scratch_test.go | 363 | 14 | 0 | 2 |  |
| execenv/sandbox_lifecycle_program_fuzz_test.go | 359 | 0 | 1 | 0 | evenerfuzz |
| sandbox/reroot_test.go | 356 | 7 | 1 | 0 |  |
| sandbox/gitsurface_test.go | 354 | 11 | 0 | 0 |  |
| sandbox/rootguard_test.go | 350 | 14 | 0 | 0 |  |
| execenv/sandbox_escape_test.go | 336 | 8 | 0 | 14 |  |
| execenv/sandbox_reroot_test.go | 294 | 9 | 0 | 0 |  |
| execenv/shell_words_guard_test.go | 287 | 5 | 0 | 6 |  |
| sandbox/probe_inconclusive_test.go | 278 | 9 | 0 | 9 |  |
| sandbox/developer_tools_test.go | 277 | 8 | 0 | 8 |  |
| execenv/securepath_stat_recheck_linux_test.go | 273 | 5 | 0 | 0 | linux |
| execenv/rungit_test.go | 271 | 7 | 0 | 1 |  |
| execenv/securepath_grant_test.go | 258 | 8 | 0 | 8 | linux |
| execenv/securepath_race_test.go | 257 | 3 | 0 | 0 | linux |
| sandbox/sandboxtest/sandboxtest_test.go | 253 | 4 | 0 | 0 |  |
| sandbox/escape_test.go | 250 | 6 | 0 | 0 |  |
| sandbox/policy_test.go | 237 | 5 | 0 | 5 |  |
| sandbox/contract_test.go | 237 | 6 | 0 | 6 |  |
| execenv/sandbox_off_scope_test.go | 234 | 5 | 0 | 5 |  |
| execenv/sandbox_wrap_test.go | 233 | 7 | 0 | 4 |  |
| sandbox/host_temp_bases_test.go | 222 | 7 | 0 | 0 | darwin or dragonfly or freebsd or linux or netbsd or openbsd or solaris |
| sandbox/toolchain_path_test.go | 217 | 10 | 0 | 10 |  |
| execenv/sandbox_scratch_lease_unix_test.go | 217 | 4 | 0 | 0 | unix |
| execenv/stream_reap_unix_test.go | 209 | 3 | 0 | 0 | linux or darwin |
| execenv/securepath_readregular_unix_test.go | 203 | 5 | 0 | 5 | linux or darwin |
| sandbox/sandboxtest/contract_test.go | 198 | 2 | 0 | 2 |  |
| sandbox/state_mask_test.go | 195 | 5 | 0 | 2 |  |
| sandbox/fuzz_probe_test.go | 176 | 0 | 1 | 0 | evenerfuzz |
| sandbox/fuzz_contract_structural_test.go | 174 | 0 | 1 | 0 | evenerfuzz |
| execenv/sandbox_tools_ignoreset_unix_test.go | 169 | 3 | 0 | 2 | linux or darwin |
| execenv/read_window_scanner_test.go | 169 | 4 | 0 | 4 |  |
| execenv/read_window_remaining_count_test.go | 164 | 2 | 0 | 2 |  |
| sandbox/argvtest_helpers_test.go | 159 | 0 | 0 | 0 |  |
| sandbox/fuzz_resolve_test.go | 154 | 1 | 1 | 0 | evenerfuzz |
| sandbox/content_fixture_test.go | 146 | 0 | 0 | 0 |  |
| execenv/securepath_fuzz_test.go | 146 | 0 | 1 | 0 |  |
| sandbox/state_root_mask_test.go | 144 | 4 | 0 | 2 |  |
| execenv/sandbox_unconfirmed_test.go | 142 | 4 | 0 | 4 | unix |
| sandbox/go_env_file_unix_test.go | 140 | 4 | 0 | 0 | unix |
| sandbox/gitsurface_covtest_test.go | 129 | 8 | 0 | 0 |  |
| sandbox/seatbelt_darwin_test.go | 124 | 3 | 0 | 3 | darwin |
| execenv/securepath_fdunlinked_darwin_test.go | 124 | 2 | 0 | 0 | darwin |
| execenv/securepath_fdops_mount_linux_test.go | 117 | 3 | 0 | 3 | linux |
| execenv/sandbox_remove_unix_test.go | 113 | 3 | 0 | 0 | linux or darwin |
| sandbox/denial_test.go | 110 | 6 | 0 | 0 |  |
| sandbox/managed_content_count_test.go | 108 | 1 | 0 | 0 |  |
| sandbox/go_path_probe_test.go | 108 | 3 | 0 | 5 |  |
| execenv/read_window_sandbox_unix_test.go | 108 | 2 | 0 | 3 | linux or darwin |
| execenv/securepath_browse_case_test.go | 106 | 2 | 0 | 2 | linux or darwin |
| sandbox/confine_env_test.go | 103 | 2 | 0 | 0 |  |
| execenv/sandbox_tmpbase_test.go | 97 | 2 | 0 | 0 |  |
| sandbox/resolve_canread_test.go | 94 | 6 | 0 | 6 |  |
| sandbox/secret_env_test.go | 90 | 3 | 0 | 0 |  |
| execenv/stale_carve_out_fd_unix_test.go | 89 | 1 | 0 | 0 | unix |
| execenv/securepath_covtest_test.go | 88 | 5 | 0 | 0 |  |
| sandbox/config_mask_test.go | 83 | 4 | 0 | 2 |  |
| sandbox/sandboxtest/prober_test.go | 77 | 1 | 0 | 1 |  |
| execenv/sandbox_teardown_drain_test.go | 77 | 3 | 0 | 0 |  |
| execenv/shell_words_guard_unix_test.go | 76 | 1 | 0 | 1 | linux or darwin |
| sandbox/session_scratch_tree_cancel_test.go | 75 | 1 | 0 | 0 | unix |
| sandbox/managed_content_alias_test.go | 75 | 2 | 0 | 2 |  |
| sandbox/remove_tree_unix_test.go | 74 | 3 | 0 | 0 | unix |
| execenv/stream_pipe_unix_test.go | 72 | 2 | 0 | 0 | linux or darwin |
| sandbox/seatbelt_contract_test.go | 71 | 1 | 0 | 1 |  |
| sandbox/provider_web_test.go | 71 | 3 | 0 | 0 |  |
| sandbox/sandbox_covtest_test.go | 66 | 3 | 0 | 0 |  |
| sandbox/disk_spelling_test.go | 64 | 2 | 0 | 2 |  |
| execenv/securepath_fdops_unix_test.go | 62 | 1 | 0 | 1 | linux or darwin |
| sandbox/session_scratch_covtest_test.go | 61 | 5 | 0 | 0 |  |
| execenv/stat_file_mode_unix_test.go | 61 | 2 | 0 | 4 | linux or darwin |
| sandbox/gitdir_pointer_fifo_unix_test.go | 55 | 1 | 0 | 0 | unix |
| sandbox/fixture_home_audit_test.go | 53 | 1 | 0 | 1 |  |
| sandbox/contract_backend_test.go | 50 | 1 | 0 | 0 |  |
| execenv/securepath_darwin_test.go | 50 | 1 | 0 | 0 | darwin |
| execenv/sandbox_carrier_test.go | 49 | 2 | 0 | 2 |  |
| execenv/shell_escape_args_scope_test.go | 44 | 1 | 0 | 0 |  |
| sandbox/contract_harness_fuzz_test.go | 42 | 0 | 2 | 0 | evenerfuzz |
| execenv/readfile_window_bench_test.go | 42 | 0 | 0 | 0 |  |
| execenv/rg_capture_bench_test.go | 41 | 0 | 0 | 0 |  |
| sandbox/seatbelt_stub_test.go | 39 | 2 | 0 | 2 | !darwin |
| sandbox/gitdir_pointer_guard_test.go | 35 | 1 | 0 | 0 |  |
| sandbox/session_scoped_path_test.go | 27 | 1 | 0 | 0 |  |
| execenv/testmain_test.go | 26 | 1 | 0 | 0 |  |
| sandbox/seatbelt_live_contract_test.go | 24 | 1 | 0 | 0 | darwin |

## Findings

"Mutation" is the seeded break the surviving test must catch before the old one is removed.

### 1. Sixteen npmrc cache-floor tests repeat one policy literal (high, duplicate-helpers, about -250)

- Where: `S/env_floor_test.go` 152, 204, 233, 256, 286, 310, 344, 372, 420, 449, 467, 486, 513, 539, 571, 622; helpers at 560 and 661.
- Evidence: each test builds the same workspace-write overlay policy (npm cache root, worktree root, session directory), writes one or two `.npmrc` files, calls the floor and checks `npm_config_cache`. `assertNpmCacheRedirected:560` and `assertNpmCacheRedirectedInDir:661` differ only in the working directory.
- Fix: one policy builder and one table with columns for the npmrc files, probed host facts, environment, working directory and expected value. Keep all sixteen rows; each reaches a different branch. Delete the second assert helper.
- Mutation: make the floor ignore each npmrc source in turn (project, user, global, last-value-wins, hidden, masked); the named row must fail.

### 2. Go cache-floor tests repeat one policy, and some repeat a scenario (high, duplicate-tests, about -200)

- Where: `S/env_floor_test.go` 137, 786, 1098, 1147, 1218, 1273, 1287, 1372, 1404, 1445, and the rest of the 786-1465 group.
- Evidence: 16 one-line `resolveHost: HostFacts{...}` policies. `KeepsRealCacheUnderOverlay:137` is the served-GOCACHE half of `RedirectsGoCacheVarsTheOverlayDoesNotServe:786`. `RedirectsGoCachesForARelativeGoEnvFile:1098` and `KeepsARelativeGoEnvForTheSpawn:1273` both pass a relative `GOENV` and assert that GOCACHE moves to scratch; 1273 alone checks that GOENV itself is kept, and 1098 alone checks GOMODCACHE and GOPATH.
- Fix: share the builder from finding 1. Delete 137. Merge 1098 and 1273 into one row that checks all four variables. Fold the go-env-in-`/tmp` group (1287, 1372, 1404, 1445) and the writable-root pair (1147, 1218) into tables.
- Mutation: redirect a served GOCACHE (786 fails); drop the relative GOENV (merged row fails).

### 3. Content-root tests rebuild the same home and config tree 58 times (high, duplicate-helpers, about -300)

- Where: `S/content_roots_test.go` (39 tests), `X/sandbox_content_roots_test.go` (19 tests), existing kit `S/content_fixture_test.go:27`.
- Evidence: nearly every test repeats 8 to 12 lines of home, config directories, host facts and resolve. The symlinked-home block recurs at 324, 438, 500, 642. The transient-mask tests at 668, 697, 733, 765, 797 run one flow (link, refuse, unlink, grant again) against different targets. The user-mask boundary tests at 167, 271, 402, 413, 536, 971 share the shape "deny entry leaves no unmasked root".
- Fix: extend `content_fixture_test.go` with one carve-out builder for package sandbox and add its small counterpart to the execenv kit in `X/securepath_test.go`. Turn the five transient-mask tests and the six boundary tests into two tables. Keep every target row, including the case and normalization variants.
- Mutation: skip the mask-points-into-root check in `CarveOutResolvesTo`; each target row must fail.

### 4. The opened-descriptor recheck for content roots is claimed but not tested (medium, weak-oracle, about +15)

- Where: `X/sandbox_content_roots_test.go:96`; production `X/securepath_fdops_unix.go:170`; nearby `X/sandbox_content_roots_test.go:69`, `X/stale_carve_out_fd_unix_test.go:21`, `S/content_roots_test.go:920`.
- Evidence: `TestFileToolsJudgeTheOpenedCarveOutRoot` says it covers a swap between the check and the open. It only calls `CarveOutResolvesTo` twice and never uses a file tool. The test at 69 swaps the root before the read, so the earlier `CarveOutIntact` check at line 155 refuses it. The stale-descriptor test covers the cached branch at line 147. No test that swaps `canonicalPathForFd` (`securepath_grant_target:246`, `securepath_stat_recheck_linux:185`) or fuzz program that does so sets a content root. By reading, deleting lines 168-173 would leave the suite green.
- Fix: keep the fixture, build the environment, set `canonicalPathForFd` to return the other directory, and assert that `ReadFile` is denied. The seam already exists.
- Mutation: delete the post-open `carveOutFdValid` check; the rewritten test must fail.

### 5. `sandbox_tools_test.go` repeats the escape suite (medium, duplicate-tests, about -150)

- Where: `X/sandbox_tools_test.go` 41, 62, 89, 372 (`/proc` half), 428, 845, 858, 911; `X/sandbox_escape_test.go` 51, 85, 113, 215; denial checks at `X/securepath_test.go:16`, `X/sandbox_tools_test.go:27`, `X/sandbox_escape_test.go:43`.
- Evidence: 89 is the read half of escape 51, on the same fixture and modes. 41 lists the same `/proc` environ paths as escape 85. 62 checks the sibling read that escape 215 compares with the contract. 845 and half of 372 test a `/proc` base for grep and list, where escape 113 tests `.ssh` through every tool. 858 and 911 share a vault fixture and differ in whether ripgrep is found.
- Fix: add a `/proc` base to escape 113 and the content check from 62 to escape 215, then delete 41, 62, 89, 845 and the `/proc` half of 372. Merge 858 and 911 into a two-row table that uses a fake `rg`, so the present-ripgrep row no longer skips on hosts without it. Use one denial helper.
- Mutation: follow symlinks in `openRead` (escape 51 fails); remove `/proc` from the default denylist (escape 85 and 113 fail).

### 6. Spawned-only read grants are tested three times over (medium, duplicate-tests, about -180)

- Where: `S/developer_tools_test.go` 42, 63, 93, 119, 157, 190; `S/git_global_config_test.go` 43, 76, 118, 141, 163, 187, 447, 476; `S/resolve_test.go` 674, 703, 727.
- Evidence: developer tools, global git config and infrastructure roots each repeat "spawned only", "restricted only", "never widens writes" and "denylist wins". `TestResolveWithoutDeveloperToolsStillStarts:190` and `TestResolveWithoutGlobalGitConfigStillStarts:187` have identical bodies.
- Fix: one table over the grant source. Keep one "still starts" test under a neutral name. Keep the file-exact git config and the non-removable `/proc` cases separate.
- Mutation: append each grant source to the file-tool read roots in turn; its row must fail.

### 7. State-root credential masks are pinned in three near-identical files (medium, duplicate-tests, about -150)

- Where: `S/state_mask_test.go` 15, 76, 157; `S/state_root_mask_test.go` 15, 48, 127; `S/mcp_oauth_mask_test.go` 12, 141; `S/config_mask_test.go:31`.
- Evidence: 15 and 15 create `auth`, `run` and `auth-token`, resolve three modes and make the same read, mask, write-mask and bwrap checks. They differ in whether `EvenerStateRoot` or `EvenerHubStateRoot` names the root. The MCP store test repeats that loop for `mcp-oauth`. The two managed-worktree tests overlap too, but only the hub one has a symlinked token. The file names do not tell a reader which is which.
- Fix: one `credential_root_mask_test.go` with a table over which host field names the root and which credential path is checked. Keep the symlinked token, trailing-space and symlinked-root cases as named tests. Put the probe tables in one test over field and environment.
- Mutation: drop each credential child from the mask for each root field; its row must fail.

### 8. Four coverage-labelled files need pruning and rehoming (medium, over-testing, about -200)

- Where: `S/sandbox_covtest_test.go`, `S/gitsurface_covtest_test.go`, `S/session_scratch_covtest_test.go`, `X/securepath_covtest_test.go` (344 lines).
- Evidence: comments cite production line numbers. `UnixScratchLease_Release:119` repeats `AcquireScratchLease_Success:56`. `CanonicalScratchRoot_Valid:35` checks only for a non-empty string. `ContainingRoot_AbsClean:82` calls `filepath.Clean` itself, so it cannot test cleaning in `containingRoot`. `CreateFileIfAbsent_Success` and `_AlreadyExists` are covered by `S/gitsurface_test.go:54` and `:107`. Lease success is covered by `S/session_scratch_test.go:94`.
- Fix: keep the curable-denial table (move to `denial_test.go`), the symlink and non-regular lease refusals, and the no-valid-base refusal (move to `session_scratch_test.go`). Delete the rest and all four files. This follows the settled ruling on coverage-wave files.
- Mutation: drop `O_NOFOLLOW` from the lease open, and overwrite an existing commondir; the kept lease test and `gitsurface:107` must fail.

### 9. Three "fuzz" programs are fixed scripts and hold test-only production seams in place (high, over-testing, about -600)

- Where: `S/fuzz_policy_assembly_test.go` (814 lines; residual branches at 709, copied helpers at 797 and 807), `X/runtime_edges_fuzz_test.go` (453), `X/securepath_edge_program_fuzz_test.go` (435); seams in `X/local_probe.go:60-82`, `X/securepath_fdops_unix.go:27-33`, `X/securepath_linux.go:13`, `X/securepath.go:23`, `X/gitpath.go:345`, `X/command_runtime.go:166`, `S/bwrap.go:16-17`, `S/gitdir.go:14`, `S/probe.go:415`, `S/resolve.go:15`, `S/session_scratch.go:18`.
- Evidence: input only varies a token or component name. The assembly program has 37 discarded results beside about 125 assertion lines; the runtime program has 27 beside about 48. Fifteen execenv variables are swapped by no test except `runtime_edges_fuzz` (`grepReadFile`, `processExitCode`, `secureBrowseReadFile`, `secureClose`, `secureOpenat2`, `securePathRel`, `secureRandRead`, `secureRenameat`, `secureWrite`, `splitEditLines`, `splitPathComponents`, `streamAfterTimer`, `streamBeforeSignalOnce`, `venvCandidateDirs`, `wrapperWithPolicy`), and six sandbox variables by none except the assembly program (`bwrapEvalSymlinks`, `bwrapStat`, `gitWalkDir`, `probeUserHomeDir`, `resolveAbs`, `sessionScratchReadDir`). `docs/developing-evener/coverage.md` says replay targets that discard results do not belong in the tree. CI does replay these through `make fuzz`, so they run; `make test` never compiles them.
- Fix: first move assertions with no untagged counterpart into ordinary tests, mainly the edge program's error mapping, invalid-descriptor, temp-file cleanup and granted-parent checks, plus the quoted-include and assembly tables. Then delete the three programs, their registry rows (`scripts/fuzz/fuzz-targets.txt:198`, `scripts/fuzz/run-fuzz.sh:39-40`) and each seam left without a behavior test. Lower the agent coverage floor by hand if it moves. Keep `X/securepath_program_fuzz_test.go`, which appears to be a model-based fuzz test (function names only read).
- Mutation: leave the temp file behind after a failed rename, and map `EXDEV` to a plain I/O error; the moved tests must fail.
- Risk: some assertions may be the only cover for a real failure path, so the move must be checked assertion by assertion.

### 10. ripgrep capture tests repeat scenarios and carry review history (medium, duplicate-tests, about -250)

- Where: `X/rg_capture_test.go` pairs 309/349, 445/486, 588/612, 669/694, 827/848; boundary group 382, 412, 445, 465, 513, 539, 565, 588, 646, 669.
- Evidence: `WholeStreamRefusesACappedSlot:513` and `ReportsACutSlotWithNothingOmitted:588` feed the same stream (a short record, then one longer than its slot, with the cap at the boundary); 588 also checks the cut count. The boundary group shares the steps "new capture, write, view, check tail, omitted, cut and whole stream". Comments say "round 11's finding", "MEDIUM 1 (round 13)" and "the exact defect class this PR exists to close", which the repository's comment rule forbids.
- Fix: one table of cap, framing, stream, tail, omitted, cut and whole. Delete 513 after its tail-length check joins the 588 row. Keep one end-to-end test per disclosure outcome: omitted, cut only, nothing left out. Rewrite comments to state the invariant.
- Mutation: return the joined stream when a slot was cut (588 row fails); subtract marker bytes from the omitted count (309 row fails).

### 11. Error and note wording used as the check (medium, weak-oracle, about -40)

- Where: `X/securepath_test.go:374`; `X/sandbox_tools_test.go` 114, 163, 613; `X/rg_capture_test.go` 349, 486, 612; `S/denial_test.go` 13, 19, 38, 53, 61, 68, 79, 90, 103; `S/resolve_test.go` 749, 810, 828.
- Evidence: tests match "fixed for the session", "retained-output cap", "later matches omitted", "credential denylist" and similar text. The absence checks pass after any rewording. `TestDeniedErrorCarriesShellFields:90` sets struct fields and reads them back. `contains:103` reimplements `strings.Contains` for this file only.
- Fix: check `ReasonKind`, refusal fields, and the capture view's `omitted` and `cut` instead. Keep the checks that a secret path or component is absent; those test redaction. Delete 90 and the local `contains`. Where the refusal has no field for the distinction, add one only if production also uses it; otherwise check the type alone.
- Mutation: return the escape reason for a masked path; the kind check must fail.

### 12. Probe and environment fakes spell out whole interfaces (low, duplicate-helpers, about -80)

- Where: `S/developer_tools_test.go:205`, `S/managed_content_clean_test.go:143`, `S/probe_inconclusive_test.go:15`, `S/fuzz_probe_test.go:120`; `X/rungit_test.go:186-252`.
- Evidence: `stubProbeSystem` already serves five types by embedding (git config, Go path, overlay, scripted overlay, npmrc). Three others restate all its methods. `argvOnlyEnv` and `shellOnlyEnv` each write every method of the execution interface to record one call.
- Fix: move `stubProbeSystem` to `probe_helpers_test.go` and embed it in the other three. Embed a nil `ExecutionEnvironment` in the two environment fakes and define only the methods used, so an unexpected call panics.

### 13. Nested-package and refusal cases are tested at two layers (low, duplicate-tests, about -110)

- Where: `S/resolve_test.go` 243, 258, 537, 571; `S/contract_test.go:15`; `S/bwrap_test.go` 66, 90, 104, 120, 138, 152, 166, 334, 346.
- Evidence: 537 and 571 write the same nested npm tree and make the same two checks, once through `cacheRootsForSession` and once through `Resolve`. 243 and 258 both refuse every mode on a bare Linux host. The nine bwrap tests each resolve the same fixture again to check one argument.
- Fix: keep 571 and delete 537. Fold the bare-Linux row of 258 into 243 and keep the Windows row. Resolve the bwrap fixture once and check one table of required argument sequences.
- Mutation: read the repository-root `.npmrc` for a nested package (571 fails).

### 14. Workspace fixtures exist in several copies and start git for path-only tests (medium, duplicate-helpers, about -60)

- Where: `S/argvtest_helpers_test.go:19`, `S/resolve_test.go` 42 and 50, `S/bwrap_test.go` 26 and 730, `S/fuzz_contract_structural_test.go` 29 and 98, `S/reroot_test.go:222`, `S/sandboxtest/contract.go:463`; `X/securepath_test.go` 71 and 107; `X/sandbox_escape_test.go:329`.
- Evidence: `mainRepo(t)` appears at 93 sites in 9 files and `materializeWorkspace(t, MainCheckout)` at 61 sites in 15. Each runs a real `git init`. `TestWorkspaceWriteStopsAtGitCeiling:73` shows that a bare `.git` directory is enough when only paths matter. `newSB:107` repeats the body of `sbWorktree:71`. `runGitInit:329` calls git directly rather than through `gittest`.
- Fix: one structural checkout helper and one structural linked-worktree helper in the sandbox helper file, untagged, replacing `mainRepo`, the fuzz fixtures and the re-root fixture. Keep real git where layout detection or git itself is the subject (`gitdir_test.go`, git surfaces, live and integration tests).
- Mutation: break worktree-pointer parsing; `gitdir_test.go` must still fail with real git.
- Runtime: removes most of about 150 subprocess starts; not measured.

### 15. The macOS sandbox backend has no CI run (high, never-runs, about +45)

- Where: `S/seatbelt_live_test.go:33`, `S/seatbelt_live_contract_test.go:15`, `S/seatbelt_darwin_test.go`, `X/securepath_darwin_test.go`, `X/securepath_fdunlinked_darwin_test.go`; case and normalization skips in `S/content_roots_test.go` (544, 566, 624, 773, 901, 980, 1007) and `X/sandbox_content_roots_test.go` (219, 254, 279, 362, 593, 624); `.github/workflows/hub-lock-proof.yml`.
- Evidence: `ci.yml` uses Linux runners only. The macOS jobs are the iOS workflows and a path-filtered lock proof for one hub package. So 1,670 lines of Darwin-only tests, and the case-insensitive content-root checks, run only when someone runs them on a Mac. `docs/developing-evener/testing.md` calls the live Seatbelt suite manual by design, but macOS is a shipped platform and this is its confinement boundary.
- Fix: a path-filtered macOS job on the lock-proof pattern, triggered by `agent/sandbox/**` and `agent/execenv/**`, that runs both packages, then the live suite with `EVENER_SEATBELT_LIVE=1`. Update `testing.md`. This reverses a documented choice, so it needs Jesse's decision.
- Risk: the network case needs outbound access, and skips without it. Runner cost and stability were not checked.

### 16. Tests whose subject is test code (medium, over-testing, about -330)

- Where: `S/contract_test.go` 31, 118, 214; `S/sandboxtest/contract_test.go` 79, 111; `S/sandboxtest/prober_test.go:15`; `S/fuzz_resolve_test.go:17`; `S/reroot_test.go:195`; `S/contract_harness_fuzz_test.go`.
- Evidence: these check that the golden table has all its cells, that two calls return equal tables, that a scripted git makes the fixture shapes, that assertion helpers reject bad input, and that struct literals hold their fields. `testing.md` lists a test whose subject is test-only code as a removal candidate. `recordingT` is defined twice.
- Fix: delete them along with the scripted-git harness and `contract_harness_fuzz_test.go` (registry rows 196 and 197). Keep `TestAssertResolveRejectsOverBroadGrants:183` as the one check that the shared oracle can fail. Generate the bwrap and refusal rows by looping over mode and network in `ContractCases`, so a cell cannot be dropped by hand.
- Mutation: return the root directory as a write root from `Resolve`; `TestContractMatrix` must fail.

### 17. Sandbox package tests run almost entirely in series and write to host temp directories (low, organization, 0)

- Where: `S/env_floor_test.go` (55 tests, no parallel calls), `S/bwrap_test.go` (46), `S/content_roots_test.go` (39 tests, 4 calls), `S/backend_test.go` (20), `X/sandbox_content_roots_test.go` (19 tests, 3 calls); `X/testmain_test.go:17`.
- Evidence: most of the `env_floor` and content-root tests build a policy value and check strings; only a few change the process environment, working directory or a package variable. `X/` has a `TestMain` that isolates git and collects temporary directories; `S/` has none, and creates directories directly under `/tmp` (18 sites, both packages) and `/var/tmp` (16 sites). An unwritable `/var/tmp` fails at `bwrap_test:828` and `resolve_test:990` but skips elsewhere.
- Fix: mark the new tables from findings 1 to 3 parallel as they are written, leaving tests that change a package variable or the environment serial. Add a `TestMain` from the external `sandbox_test` package that uses the same two helpers. Send every `/var/tmp` fixture through `overlayFixtureDir`.
- Risk: check that the overlay tests still get a directory outside the private `/tmp` once temp directories are redirected.

### 18. A cancellation test sleeps instead of waiting, and another test already does it properly (low, flaky-risk, about -20)

- Where: `X/rg_capture_test.go:284`; `X/grep_cancel_unix_test.go:77` (another slice).
- Evidence: 284 cancels after a fixed 100 ms while a fake `rg` sleeps for 10 s. On a loaded host the cancel can land before `rg` starts, and the test still passes without covering a running search. `TestGrepRipgrepStopsWhenContextIsCanceled:77` runs the same scenario with a started marker, in files-only mode, and discards the returned text.
- Fix: add content mode and the empty-result check to 77, then delete 284.
- Mutation: return partial text or a nil error on cancellation; 77 must fail.

## Recommended sequence

1. Finding 4: rewrite the test that misses the descriptor recheck. It is small and closes a security test gap.
2. Finding 15: ask Jesse whether the macOS sandbox should have a path-filtered CI job.
3. Findings 8 and 16, then the exact duplicates in 5, 6, 10 and 13. These are mostly deletions.
4. Finding 14, so later tables use one workspace fixture.
5. Findings 1, 2 and 3 as three separate changes, marking tables parallel as they land (17).
6. Findings 6, 7, 10 and 11 as table folds.
7. Finding 9 last and on its own: move assertions, then delete programs, then delete unused seams.
8. Findings 12 and 18 whenever those files are open.

Estimated net change: about -2,860 lines, most of it test code.

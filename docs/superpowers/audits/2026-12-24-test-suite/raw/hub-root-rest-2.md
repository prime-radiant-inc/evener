# Test audit: hub-root-rest-2

Scope: 122 `_test.go` files in `cmd/evener-hub` (root package), 35,286 lines, 655 Test/Fuzz/Benchmark functions. All paths below are relative to `cmd/evener-hub/`. No tests, builds or benchmarks were run, and no hub timing data was available, so runtime statements are derived from the code. Net line counts are estimates.

## Health

The navigation tests assert real behavior and the row-field, location-alias, wake-gate and archived-list files are in good shape. The weight sits in four places: `project_delete_test.go` copies one fixture about 22 times, `manager_readiness_cleanup_test.go` spends 1,207 lines testing helpers that exist only in test files, `navigation_service_test.go` is over the 2,500-line cap with repeated scaffolding, and `navigation_schema_test.go` states the same graph rules in two tables. A small number of tests cannot fail for the reason they name.

**Read in full or nearly full:** navigation_service, navigation_pacing, navigation_refresh, navigation_projection_bounds, project_delete, project_delete_gaps, project_delete_reach, manager_readiness_cleanup, manager_readiness_attribution, main, main_background, main_hublock, output_images, output_images_outline, and the failure / question / last_message / model / task_progress / approval / activity_summary row-field files.

**Read in part:** navigation_projection (to about line 1590 of 1615), navigation_schema (to about 890 of 1156), host_diagnostics (297 to end), navigation_location_alias (100 to 445), mcp_overview (first 565 lines plus excerpts), navigation_archived_list (first 620 lines), manager_readiness_interruption (first 420), pending_launch (30 to 200), navigation_seen, navigation_catalog_graph (280 to end), navigation_remote_attention, navigation_build_scaling, pin_section_source, past_sweep, main_shutdown_order, main_ephemeral_port, main_bootstrap_fuzz.

**Function names or grep only:** everything else, notably past_slim_rows, history_serving, navigation_location_remote, host_request_dispatch, manager_await_answer_watch, launch_config_root_forwarding, navigation_pin_subagent, local_storage, pending_ask_page_measurement, remote_capabilities, plugin_store_broadcast. No finding claims these are healthy.

## Inventory (files of 300 lines or more, plus those with findings)

| File | Lines | Funcs | Topic |
|---|---|---|---|
| navigation_service_test.go | 3010 | 61 | readV3 budgets, deltas, flights, publication, scheduler |
| project_delete_test.go | 2128 | 37 | project deletion RPC, sweep, resume |
| navigation_projection_test.go | 1615 | 40 | projection build, bounds, project merge |
| mcp_overview_test.go | 1357 | 12 | MCP overview and OAuth logout RPCs |
| manager_readiness_cleanup_test.go | 1207 | 16 | cleanup helpers of the opt-in SSH e2e fixtures |
| navigation_schema_test.go | 1156 | 15 | snapshot validator |
| main_test.go | 964 | 22 | runMain wiring |
| navigation_archived_list_test.go | 961 | 29 | archived list RPC |
| host_diagnostics_test.go | 738 | 8 | host error classification |
| manager_readiness_interruption_test.go | 631 | 3 | opt-in e2e |
| output_images_test.go | 591 | 26 | file-backed output images |
| navigation_projection_bounds_test.go | 527 | 11 | bounds and cancellation |
| navigation_location_alias_test.go | 516 | 13 | alias locations |
| past_slim_rows_test.go | 496 | 9 | roster rows without metas |
| navigation_location_remote_test.go | 442 | 10 | remote locations |
| history_serving_test.go | 441 | 7 | saved history facts |
| navigation_project_repository_test.go | 431 | 7 | project repository members |
| past_sweep_test.go | 427 | 6 | past index sweep |
| host_request_dispatch_test.go | 397 | 5 | host request routing |
| manager_await_answer_watch_test.go | 393 | 1 | await-answer watch |
| launch_config_root_forwarding_test.go | 392 | 3 | launch config root |
| main_background_test.go | 389 | 8 | snapshot wake gate |
| navigation_pin_subagent_test.go | 371 | 12 | pinned subagents |
| navigation_catalog_graph_test.go | 369 | 4 | merged catalogs |
| local_storage_test.go | 367 | 3 | browser storage |
| navigation_snapshot_retention_test.go | 344 | 5 | capture retention |
| navigation_normalize_test.go | 343 | 6 | normalized containers |
| manager_readiness_approval_test.go | 343 | 1 | opt-in e2e |
| output_images_outline_test.go | 330 | 9 | outline output images |
| pending_ask_page_measurement_test.go | 330 | 1 | page measurement |
| navigation_build_stats_test.go | 325 | 9 | build stats |
| navigation_build_scaling_test.go | 321 | 8 | scaling |
| manager_readiness_own_hub_test.go | 311 | 2 | opt-in e2e |
| remote_capabilities_test.go | 309 | 6 | remote capabilities |
| navigation_fingerprints_test.go | 302 | 9 | fingerprints |
| navigation_pacing_test.go | 298 | 4 | retry pacing |
| project_delete_gaps_test.go | 285 | 16 | coverage-wave helpers |
| project_delete_reach_test.go | 194 | 6 | subagent reach |
| main_hublock_test.go | 199 | 3 | lock and plugin roots |

The other 83 files are each under 300 lines, 10,736 lines together, mostly one topic each.

## Findings

### hub-root-rest-2-1 (high, over-testing): 1,207 lines test cleanup helpers that exist only in test files

`hostHubKillCommand`, `hostHubReapCommand`, `hostHubProcessProbeCommand`, `proveHostListenerGone`, `stopHostListenerAlreadySignaled`, `removeHostFixtureAfterProof`, `cleanupManagerAcceptanceFixture` and `retainHostCleanupRoot` are defined in `app_host_deploy_e2e_test.go`, `e2e_manager_acceptance_test.go` and `testmain_test.go`; a grep finds no non-test user. `manager_readiness_cleanup_test.go` tests them in the default suite by re-executing the test binary. It also tests its own barrier: lines 331 and 382, the first with a designed 5,300 ms delay (line 349). testing.md caps this at one meta-level and calls tests of test-only code deletion candidates.

Plan: keep `TestHostHubKillRecognizesOnlyOwnedArgv` (630), because that selector can signal real host processes, and run its data-only argv rows against `hostHubReapCommand` too. Keep `TestHostHubProcessProbeFailsClosedWhenPsFails` (836) and `...RequiresAnExactAbsentMarker` (968). Delete the rest, the barrier code, `runManagerCleanupServeHelper` with its `testmain_test.go:418` branch, and the Windows stub. About -950.

Survivor proof: loosen the config comparison to a prefix match in the kill command, then in the reap command; the "config substring" rows must fail. The reap rows must exist before the two reap process tests (858, 905) go. What stops being covered by default is listener-proof timing and evidence retention in the opt-in fixtures. This needs Jesse's agreement because it retires a deliberate safety harness.

### hub-root-rest-2-2 (high, missing-kit): project deletion tests copy one fixture about 22 times

`project_delete_test.go` repeats temp root, project dir, `ResolveProject`, state dir `project-delete-0123456789`, `writeSession`, past index and rebuild, archive and favorite stores, seeded decisions and server. The opening window occurs 15 times. Samples: 300, 426, 981, 1030, 1096, 1151, 1612, 1657, 1715, 1788, 1863, 1942. `newReachFixture` (`project_delete_reach_test.go:37`) already does this for one shape. The same block is in `app_archive_test.go`, `app_session_delete_test.go`, `voice_delete_test.go` and the two `web_api_navigation_*convergence_test.go` files (17 in the hub).

Plan: add `project_delete_helpers_test.go` with `newProjectDeleteFixture(t, sessionIDs...)` returning project, state dir, past, archive, favorite and web, plus `delete(t)` and `requireDecisions(t, id, present)`. Move `writeSession`, `seedProjectDeleteDecisions` and the decision assertions there. About -450.

### hub-root-rest-2-3 (medium, duplicate-tests): five deletion failure tests share setup and outcome

`project_delete_test.go:981` (becomes live), 1030 (reserved after probe), 1151 (artifact removal fails), 1612 (session directory removal fails), 1657 (API log removal fails) all assert "skipped, decisions kept". Lines 300 and 1715 use the same partial-skip hook, one checking pins, one checking archive and favorite rows.

Plan: one table with the injected failure and the files that must remain; merge 300 into 1715. Every row stays, since each pins a different stage. Do after finding 2. About -130 further.

### hub-root-rest-2-4 (medium, duplicate-tests): project_delete_gaps_test.go is a coverage-wave file

Lines 79 and 94 have the same body: both create an empty `rendezvous` directory and expect nil, though the first claims to cover a missing directory. Line 45 asserts "some error". Line 145 repeats the stronger `TestRemoveFlatProjectSessionArtifactsRejectsInvalidSessionID` (`project_delete_test.go:507`). Lines 154, 167 and 236 are covered end to end by `TestProjectDeleteRemovesFilesAndScrubs` (426) and `...RemovesAPILogOnlyAfterResumeArtifacts` (1096).

Plan: move 20 (live owner classification), 125 (daemon log removed), 206 (meta lock preserved) and 258 (checkpoint written meanwhile) into `project_delete_test.go`; delete the others and the file. About -190. Proof: make the flat sweep remove a prefixed directory, and drop the ID validation; 426 and 507 must fail.

### hub-root-rest-2-5 (medium, weak-oracle): tests that cannot fail for the reason they name

- `project_delete_test.go:1942` `...DoesNotBroadcastWhenNothingRemoved` wires root change to navigation invalidation and then checks only that `Deleted` is an empty array. An added broadcast passes.
- `navigation_service_test.go:861` `...UnderCapManifestRetainsCompleteAuthority` compares two identical `readV3` calls, one named "legacy". Only the count of 2 is real.
- `navigation_projection_test.go:292`: `any(manifest).(hubapi.NavigationSessionSummary)` can never succeed because `manifest` has another static type.

Plan: assert no publication and no revision change in the first; compare with `source.inputs.Sources` in the second and drop one read; delete the third assertion. About -20.

### hub-root-rest-2-6 (medium, duplicate-tests): navigation schema graph rules are listed in two tables

`TestValidateNavigationResourceSnapshotRejectsWrongSchema` (`navigation_schema_test.go:21`) and `...KeepsOnlyAdditiveGraphRules` (344) share these rows: wrong root slot, extra root, wrong owned slot, missing owner, orphan entity, duplicate identity, wrong view scope, anchor tier removed, children slot removed, root on project detail, project without anchor, key outside identity. That is 12 mutations written twice. The second table asserts more, because it also pins whether `snapshot.Validate` accepts the snapshot.

Plan: delete those 12 rows from the first table. Keep its metadata, entity, `second location entity` and `root container removed` rows and its private-content check, and carry the check to the second table with `private-` identifiers. Also use the category field instead of the exact text at 304 to 311 and 329. About -125. Proof: remove each additive rule in the validator in turn; the matching second-table row must fail.

### hub-root-rest-2-7 (medium, duplicate-helpers): navigation service tests repeat request, base and wait scaffolding

In `navigation_service_test.go`: `newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())` 29 times, although `testNavigationNow()` exists (`app_navigation_test.go:679`); `appwire.NavigationReadBase{...}` 15 times, plus 8 in `navigation_delta_test.go`, 4 in `navigation_history_test.go` and 2 in `app_navigation_test.go`, although `aliasBase` exists in `navigation_location_alias_test.go`; the typed status check at 1860, 1898, 2147, 2177, 2230, 2370 and `navigation_refresh_test.go:57`; the two-tickets-attached hook at 1672, 1719, 1835; raw one-second waits at 1688, 1735, 1864, 1872, 2601, 2638, 2672, 2683, 2808 beside the shared `waitNavigationSignal`. `captureCountingSource` (2707) is the same type as `countingSource` (`navigation_pacing_test.go:66`).

Plan: create `navigation_helpers_test.go`; move in `testNavigationNow`, `waitNavigationSignal`, `testNavigationSource`, `fakeNavigationTimer`, `cancelAfterChecksContext`, `liveNavigationRows`, `navigationSummaryJSONFields`; rename `aliasBase` to `navigationBase`; add `requireNavigationStatus(t, err, code)` and `waitTickets(t, service, n)`; drop one counting source. About -170.

### hub-root-rest-2-8 (medium, duplicate-tests): near-clone navigation service scenarios

- `navigation_service_test.go:247` repeats the setup of 193; fold its two assertions (current revision, a second capture) into 193.
- 509 and 568 (oversized watch on a list row, and on a location) differ in resource key and tree slot; 475 is the same shape for jobs. One table.
- 1636 asserts one ticket and one publication, implied by 1660 (two tickets share one outcome) and 1586 (exact publication sequence).

About -150. Proof: drop the invalidated-during-build check, and drop watch compaction for each resource kind; 193 and the matching table row must fail.

### hub-root-rest-2-9 (medium, organization): navigation_service_test.go is over the 2,500-line cap

3,010 lines and 61 functions over four topics. After findings 7 and 8, split into `navigation_read_budget_test.go` (398 to 1130), `navigation_read_delta_test.go` (1131 to 1515, 2834 to 2940), `navigation_flight_test.go` (1516 to 2560) and `navigation_scheduler_test.go` (2564 to 2830, absorbing `navigation_pacing_test.go` and `navigation_refresh_test.go`). Moves only, about 0 net.

### hub-root-rest-2-10 (medium, dead-code): the replaced project merge survives as a test reference

`navigation_projection_test.go:1121-1195` keeps three functions "copied verbatim" from before the single-pass rewrite so that `...SinglePassMatchesPairwiseFold` (1196) can compare. Merge semantics now have to be edited in two places.

Plan: delete the three functions and assert literals for the existing fixture: live sum 3, attention sum 4, worktree sum, highest rollup state, expanded OR, source union, `Age` from group one, `tied-row` order, the recent overflow count. Order, identity and capacity already have direct tests at 1326, 1402 and 1437 and in `navigation_catalog_graph_test.go`. A grep found no other test of the summed rollup fields, so the literals must land in the same change. About -75.

### hub-root-rest-2-11 (medium, duplicate-helpers): runMain tests copy the hermetic config and dependency literal

`newTraceMainTestDeps` (`main_test.go:118`) returns this setup. `main_test.go:430` and 541 and `main_hublock_test.go:24` and 94 inline it, as do `main_ephemeral_port_test.go` and `main_bootstrap_degraded_fuzz_test.go`.

Plan: rename to `newHermeticMainDeps`, move to `main_helpers_test.go`, and let each test override the one or two fields it cares about (`serve`, `acquireLock`, `afterWeb`, `loadCredentials`). The fuzz file needs a `testing.TB` parameter. While there, move the comment at 506, which describes `...DegradesOnAnOldSchema` but sits above `...PrefetchSeamStaysOffline`. About -170.

### hub-root-rest-2-12 (medium, duplicate-helpers): output image tests repeat PNG setup and one-row tool tests

The PNG signature literal appears 21 times in `output_images_test.go` and 8 in `output_images_outline_test.go`, normally followed by a four-line write, although `writeOutputImageFixture` exists (outline file, 29). Seven tests differ only in tool, arguments, output and expected source: 78, 91, 104, 126, 301, 472, 489. The table at 516 already runs write_file, edit_file, read_file, shell, apply_patch and grep, checking only counts. 195 and 283 both test a write outside the cwd.

Plan: extend the 516 table with want source and want path, add rows for `run_shell_command`, repairable write and read arguments, the read mention and malformed shell (550), and delete those tests. Keep the absolute-path rejection (195) as a row beside the relative one. Add a `tinyPNG` variable. About -190. Proof: map `apply_patch` to the shell source, and skip the JSON repair; the rows must fail.

### hub-root-rest-2-13 (medium, duplicate-helpers): MCP OAuth tests bypass their own config and token helpers

`newHubOAuthTestConfig` and `hubStoredTokenRecord` live at `mcp_overview_test.go:370` and 375. The config helper has three callers (`mcp_overview_test.go:467`, 498; `app_mcp_oauth_test.go:500`), while the two files hold 35 `hubcore.WebConfig{` occurrences, 14 of them the same `startHubOAuthRPC` window. Token record literals are also inlined, including a second local builder at 879.

Plan: give the helper optional mutators, move both helpers to `mcp_oauth_helpers_test.go`, adopt them in both files. Replace the `os.Geteuid()` skips at 556 and 581 with `testperm.RequireUnreadablePathEnforced(t)`, as testing.md requires. About -120.

### hub-root-rest-2-14 (medium, weak-oracle): copy used as a test oracle

Sites opened: `project_delete_test.go:143` and 206 (match "local-only"; 143 is negative, so rewording makes it vacuous), `navigation_archived_list_test.go:389` (exact limit sentence), `pin_section_source_test.go:181`, `navigation_service_test.go:1740` ("capture failed"), `navigation_schema_test.go:310` and 329, `project_delete_gaps_test.go:45`, and `main_test.go:33` (help summaries), 176, 253 and 620 (which matches "§14.1").

Plan: delete 389, since the RPC tests at 153 and 242 cover both rejected limits and limit 0. Drop the text check at 181, where the wire code is already asserted. Use `errors.Is` on the injected error at 1740 and the category field in the schema file. For project deletion assert the wire code and that nothing was deleted; the two refusals share one code, so a structured reason needs a small production change. In `main_test.go` assert the path and variable names, not prose. About -30.

### hub-root-rest-2-15 (medium, flaky-risk): a retry pacing test measures wall-clock sleeps

`navigation_pacing_test.go:46` sleeps 50 ms to let the service start, then 52 sleeps 500 ms and bounds the attempt count. A loaded host changes the count. The same file has a fake timer and clock (`waitTimer`, 94) that `...RetryDeadlineWakeDoesNotStampTimeHint` (192) uses without sleeping.

Plan: drive the persistent failure test from the fake timer and assert one attempt per fired deadline plus the pending hint. About -10, and 550 ms of fixed sleep goes away.

### hub-root-rest-2-16 (low, duplicate-tests): four reach tests assert parts of one deletion

`project_delete_reach_test.go:108`, 119, 127 and 137 each build `newReachFixture`, delete project A and check one slice. Fold into one test: the exact reach set plus `metaExists` for every session. Keep 149 and 170. About -25, three fixture builds fewer.

### hub-root-rest-2-17 (low, duplicate-tests): clone-ownership tests are split one field at a time

Ten tests: `navigation_failure_test.go:152`, `navigation_question_test.go:95`, `navigation_task_progress_test.go:102`, `navigation_subagent_tally_test.go:84`, `navigation_seen_test.go:127` and 142, `navigation_projection_test.go:1001`, 1037 and 1055, `navigation_projection_bounds_test.go:465`.

Plan: one summary clone test and one inputs/live-entries clone test in `navigation_clone_test.go`, each filling every reference field, cloning, mutating and comparing. About -110. Proof: remove each field's copy from the clone functions in turn.

### hub-root-rest-2-18 (low, duplicate-tests): smaller overlaps in the projection tests

- `navigation_projection_test.go:237` and 313 both pin "list rows carry no children".
- 928 (probe errors returned) is contained in `navigation_projection_bounds_test.go:367`, which injects errors in every search loop.
- 1083 uses a hand-calibrated check limit of 690 to cancel during a merge. `navigation_projection_bounds_test.go:67` cancels at every check, with duplicate keys in its input.

Plan: fold 313 into 237 with its fork child; delete 928. Before deleting 1083, confirm the sweep notices a merge that performs no checks. If it does not, call the merge function directly with a cancelled context. About -85.

### hub-root-rest-2-19 (low, slow): pure navigation tests run serially

14 of 122 files use `t.Parallel`. `navigation_projection_bounds_test.go` and `navigation_fingerprints_test.go` do, while `navigation_projection_test.go` (40 functions, mostly pure value building) and `navigation_normalize_test.go` do not. 51 cleanup lines in the slice, 330 in the package, restore package-level hooks, which is what keeps most RPC tests serial.

Plan: add `t.Parallel()` to pure tests in the projection, normalize, delta and history files. Exclude any test that swaps a package variable or calls `t.Setenv`. Measure before and after; no timing evidence exists yet. About +45.

## Behavior observed as sound, leave alone

`main_background_test.go` (fixture plus one gate rule per test), `navigation_location_alias_test.go`, `host_diagnostics_test.go` (sentinel codes), and `pending_launch_test.go`, whose sleeps run inside `synctest` and cost no wall time. The two timestamp fixture tests (`navigation_schema_test.go:564` and `navigation_projection_test.go:334`) check different parsers and both stay.

## Recommended sequence

1. Fix the weak oracles (5) and the copy oracles (14); small and independent.
2. Delete `project_delete_gaps_test.go` leftovers (4) and the schema duplicate rows (6).
3. Project deletion: fixture (2), then the failure table (3) and reach fold (16).
4. Navigation: helpers (7), then clones (8, 17, 18), merge reference (10), pacing (15), then the file split (9), and parallel marks (19) last.
5. Kits for runMain (11), output images (12) and MCP OAuth (13), in any order.
6. Cleanup harness (1) after Jesse agrees, coordinated with the owner of the e2e and TestMain files.

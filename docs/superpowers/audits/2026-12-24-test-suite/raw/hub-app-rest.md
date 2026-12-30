# Test audit slice: hub-app-rest

All paths are under `cmd/evener-hub/` unless they say otherwise. "Slice" means the 112 files in the inventory. No tests, builds or benchmarks were run. Net line changes are estimates.

## Health

The behavior tests here are mostly good. They drive real controllers, stores and in-process daemons, and many name the exact regression they guard. The drag comes from size and repetition: one 6,103-line instances file with 147 tests, a removal-failure matrix written out as about 22 separate functions, and fixture code that is re-typed where a helper already exists. A handful of tests are fully contained in a stronger neighbor. Several lock-ordering tests rely on a 100 ms wait and can pass without exercising the lock, and one notices test spins a CPU for two seconds on every run. Only 64 of 868 tests call top-level `t.Parallel()`. No product defect was confirmed.

### What was read

- Read in full or nearly so: `app_instances_test.go`, `app_instances_{disabled,key,keymode,refresh,nilauth,lock_balance,rename_lock}_test.go`, `app_write_applied_test.go`, `app_mcp_oauth_test.go`, `app_retirement_resume_test.go`, `app_update_test.go`, `app_update_check_fields_test.go`, `app_update_{invocation,prefix}_test.go`, `app_jobs_test.go`, `app_tasks_test.go`, `app_history_content_bounded_upstream_test.go`, `app_request_ownership_cancellation_test.go`, `app_credential_probe_transitions_test.go`, `app_credentials_coverage_test.go`, `app_retained_subscription_test.go`, the image fuzz file.
- Read in large part: `app_plugins_test.go` (not 220-440), `app_archive_test.go` (first 930 of 1,300 lines).
- Sampled by section: `app_models`, `app_notices`, `app_harness_admin`, `app_harness_launch`, `app_daemons`, `app_file_input`, `app_files_search`, `app_rendezvous_starvation`, `app_search_scope`, `app_navigation`, `app_launch_commit`, `app_upgrade`, `app_update_deadline`.
- Not opened beyond scripts (grep, clone detector, function lists): every other file in the inventory. The findings make no containment claim about them.

Per-test timings for this package were not available when the measurement folder was checked, so no finding ranks tests by measured time. `testing-budget.json` allots the hub package 514.08 in `packages` and 265.97 in `wallPackages`, by far the largest hub entries.

## Findings

### 1. Remove-failure matrix is about 22 hand-written tests (medium, over-testing, about -450)

Sites in `app_instances_test.go`: 1128, 1234, 1334, 1364, 1396, 1430, 1473, 1539, 1752, 1850, 1923, 1971, 2008, 2098. In `app_write_applied_test.go`: 227, 262, 317, 369, 425, 477, 541, 582.

They vary three things: which step fails, whether the instance is authored or implicit, and whether the restore succeeds. Each pins its own branch, so this is a fold and not a deletion. The block that swaps `providers.toml` for a directory is typed five times (`app_instances_test.go:1446, 1490, 1770, 5826`; `app_write_applied_test.go:278`).

Plan: one table in `app_instances_remove_test.go` with columns for the carrier, the injected failure, the restore result, the expected outcome error (`errRemovalStands`, `errRemovalRolledBack`, `errInstanceStillConfigured`, `errRestoredConfigUnloadable` and so on, with `errors.Is`), `writeDidApply`, and the surviving layers. Add a small `blockProvidersToml(t, f)` helper. Leave 2008 (restore order), 2098 and 1473 as their own tests if their setup does not fit a row.

Proof: for each folded row, mutate the matching branch in `removal.restoreFrame` or the restore step and see that row fail.

### 2. `app_instances_test.go` holds at least eight topics (medium, organization, about 0)

6,103 lines against a soft cap of 2,500. Topics: create/list/edit fields (343-950, 3485-4145), remove and rollback (955-2181), locks and races (2207-2490, 3351, 4459-4527, 5047-5270), fingerprints (2535-3345), rename (1167-1226, 4148-4875), provider setup (4879-5040), removal remedy (5280-5445), Copilot (5692-6103). `newInstancesFixture` serves 19 files. Fingerprint tests are also spread over `app_instances_{key,key_unix,keymode}_test.go`.

Plan: after findings 1, 3 and 4 shrink it, move whole tests to `app_instances_{remove,locks,fingerprint,rename,copilot,setup}_test.go`, with fixtures in `app_instances_helpers_test.go`. Prove the move with `scripts/ops/test-inventory.sh go cmd/evener-hub` before and after.

### 3. Tests fully contained in a stronger neighbor (medium, duplicate-tests, about -330)

Both sides of every pair were read.

| Remove | Survivor | Carry over first |
|---|---|---|
| `app_instances_test.go:1364` RemoveFailsWhenTheOAuthRecordCannotBeDeleted | `:1539` RemoveRestoresTheStoredKeyWhenTheOAuthRecordCannotBeDeleted | the providers.toml entry assertion |
| `app_instances_test.go:2715` EndpointFingerprintIsOmittedWithoutAKey | `:2736` EditAndRenameNeedNoKeyWhenNothingIsAsserted (same setup and first assertion) | nothing |
| `app_instances_test.go:2887` EndpointFingerprintRotatesAKeyOthersCanRead | `app_instances_keymode_test.go:94`, which also compares fingerprints | nothing |
| `app_instances_test.go:3954` CreateRefusesALiteralStandingBesideAReference | `:463` CreateRejectsBadInput, row "a literal secret as its own word" | nothing |
| `app_instances_test.go:3535` RefusalKindsAreDistinguishable, first subtest | `:3485`, row "protocol outside the registry vocabulary" | the InvalidParams code |
| `app_write_applied_test.go:814` SetDefaultWhoseReloadFailsIsStillApplied | `:846` AppliedMarkerBelongsToTheCallThatWrote | the on-disk default assertion |
| `app_plugins_test.go:188` and `:211` unknown marketplace | `:595` subtests, which also check the wire code | nothing |
| `app_plugins_test.go:728` SurvivesAReconcileListFailure | `:808` LogsTheReconcileListFailure (same setup, every same assertion plus the log line) | nothing |
| `app_update_test.go:386` CheckReportsChannelError | `app_update_check_fields_test.go:270` KeepsLocalFieldsWhenChannelFails | nothing |
| `app_jobs_test.go:567` JobsOutputDeadSessionFallsBackToPast | `:918` output route test (same seed, same six-field check) | nothing |
| `app_jobs_test.go:586` JobsOutputPastUnknownJob | `:941` output route test | nothing |
| `app_jobs_test.go:684` JobsGetDeadSessionFallsBackToPast | `:722` get route test | the `OwnerRef` assertion |

Proof: mutate the branch each removed test names and see the survivor fail. Examples: skip the key rotation for a 0644 file; drop the `hubPluginsReconcileAfterCloneLitter` failure handling; return the first four bytes in place of the last four.

### 4. Lock tests that wait 100 ms can pass without testing the lock (medium, weak-oracle, about -20)

`app_instances_test.go:2243, 2387, 3362` sleep 100 ms and assume the other goroutine has reached the lock. If it has not, the lookup happens after the rename and the test passes even when validation runs outside the lock. `:2286, 2341, 4478, 4514, 5141, 5252` treat 100 ms of silence as proof of waiting. The same shape is at `app_archive_test.go:898` (200 ms), `app_credential_probe_transitions_test.go:514` (250 ms) and `app_models_test.go:1123` (100 ms).

`hubInstancesController.mu` (`app_instances.go:52`) and `credMu` (`app_auth.go:104`) are `sync.RWMutex`. When a test holds the read lock and a mutation asks for the write lock, `TryRLock` starts failing. That is a positive signal that the writer is queued.

Plan: one helper, `awaitWriterQueued(t, mu, done)`, built on `testwait.Until`: it fails if `done` fires first and returns once `TryRLock` fails (releasing the lock when it succeeds). Use it at 2243, 2286, 2341, 3362 and 4478; the 2243 and 3362 tests hold the read lock in place of the write lock. For 2387 use the existing `beforeCredentialLock` seam, as 2453 does; it fires just before the lock, so it narrows the gap without closing it. The cases where a reader waits (4514, 5141, 5252) have no such signal and stay as they are.

Proof: move the validation in `Remove` and `SetDefault` ahead of `c.mu.Lock()` and see 2224 and 3351 fail every time.

### 5. A notices test spins a CPU for two seconds on every run (medium, slow, about -10)

`app_notices_test.go:300-309` loops on `runtime.Gosched()` until a two-second deadline, and success always takes the full two seconds. The read joins through `singleflight.Group` (`app_notices.go:53, 137`), whose waiter blocks on a `WaitGroup`.

Plan: run the test in `synctest.Test`, start both reads, call `synctest.Wait()`, and assert one derive. The two-second receives at 315 and 320 become plain receives. Confirm that the bubble treats the singleflight wait as durably blocked before relying on it. Proof: replace `flights.Do` with a direct call and see two derives.

### 6. OAuth tests ignore their own helpers (medium, duplicate-helpers, about -400)

In `app_mcp_oauth_test.go`:

- `hubcore.WebConfig{MCPOAuthStoreRoot: ...}` is written out at 535, 626, 682, 777, 832, 916, 984, 1048, 1210, 1378, 1444, 1608, 1801, 1889, 1952, 2088 and 2203, while `newHubOAuthTestConfig` exists (`mcp_overview_test.go:370`).
- Six lines that swap HTTP clients inside the controller are repeated at 1215, 1383, 1613 and 1806. `newHubMCPAuthController` already takes the client from `cfg.MCPOAuthHTTPClient` (`app_mcp_oauth.go:55-60`).
- `mcp.json` is marshalled by hand at 1146, 1320, 1587 and 1704 beside `writeHubMCPConfig` (256). Tokens are seeded by hand at 1167, 1338, 1725, 1751 and 1775 beside `seedHubOAuthToken` (279).
- `newHubMultiTLSClient` (1857) repeats `trustHubOAuthServers` (236).

Plan: adopt the existing helpers first, then add one `startHubOAuthFixture` that returns server, client, store root, config and controller for the roughly 11 tests with the same preamble. No assertion changes.

### 7. Hub update tests repeat one stub and one shape (medium, over-testing, about -230)

- `setBuild` already installs an "update available" check (`app_update_test.go:70-79`) identical to `stubUpdateAvailable` (97-105). A call to `stubUpdateAvailable` after `setBuild` does nothing. The text `stubUpdateAvailable(t)` appears 20 times in the package.
- Eight update-check tests differ only by build, on-disk version, channel commit and expected flags: `app_update_test.go:211, 235, 259, 283` and `app_update_check_fields_test.go:111, 135, 179, 209`. Fold them to one table.
- Unknown-channel refusals at `app_update_test.go:580` and `:596` hit the same `default` branch of `validateUpdateChannel` (`app_update.go:103-111`). Make them two rows.
- `setManagedRestartProbe` (`app_update_check_fields_test.go:366`) and test 317 repeat the save-and-restore lines in `setRestartProbe` (298).

Proof: flip each flag condition in the update check and see its row fail.

### 8. Clone-litter plugin tests share about 35 lines of setup (low, duplicate-helpers, about -70)

After finding 3 removes 728, `app_plugins_test.go:652` and `:808` still repeat the sealed clone and `known_marketplaces.json` setup. Extract `seedUnremovableClone(t)`. Turn the refusals at 152, 163 and 177 and those inside 492 and 562 into tables over `requireWireError`. Test 152 currently accepts any error, so add the wire code after checking what it returns.

### 9. Windows skips are dead (low, dead-code, about -15)

`app_plugins_test.go:653, 729, 809, 931` and `app_write_applied_test.go:83` skip on Windows. The project ships for Linux and Darwin only, and Windows is a compile target. Delete the guards; `testperm` already handles the permission check.

### 10. Project-delete cancellation is tested twice from one setup (medium, duplicate-tests, about -100)

`app_request_ownership_cancellation_test.go:192` and `:295` build the same project, sessions, deletion record, blocked lock and canceled dispatch. 192 accepts any error, or a response that lists a skip. 295 requires `context.Canceled`, which is the stronger contract. 192 checks lock release, the API-log reservation and the surviving artifacts.

Plan: move the `errors.Is(got.err, context.Canceled)` check into 192, delete 295, and share the project fixture with 368. Proof: return a skipped-target response on cancellation and see 192 fail.

### 11. Bounded-window tests rebuild the same hub (medium, duplicate-helpers, about -140)

`app_history_content_bounded_upstream_test.go:143, 225, 393, 477, 592` each repeat about 25 lines for the source, registry, server, `sessionOperations` and caller. The budget and transfer-cap assertions repeat in three of them. Extract `newWindowReadHub(t, handler, sessionID, ref)` and `assertWithinBudget`. Merge the 143 and 225 bodies into a table over the window direction, keeping the "newest"/"turn-01" checks on the since row.

### 12. Harness launch refusal is staged twice (low, duplicate-tests, about -45)

`app_harness_launch_test.go:24` and `harness_launch_diagnostic_test.go:145` (outside the slice) stage the same missing-`node` launch line for line. The second also checks the diagnostic class and that no history was recorded. Move the `CodeUnavailable` and `Install` checks into it and delete the first. `app_harness_admin_test.go:241` and `:684` share a live-owner setup and can take a prober argument.

### 13. Wire errors are unpacked by hand (medium, duplicate-helpers, cross-cutting, about -150 in the slice)

66 lines in the slice call `errors.As(err, &wire)` by hand, 21 of the `errors.As`/`AsType` uses being in `app_plugins_test.go`. Two helpers do the same job: `requireWireError` (`rpc_test_helpers_test.go:61`) and `assertWireCode` (`app_host_admin_test.go:1735`, 105 matching lines in the package). Keep `requireWireError`, make `assertWireCode` callers use it, and convert hand-written checks when a file is touched.

### 14. Checks that match error prose (medium, weak-oracle, about 0)

Sites: `app_instances_test.go:320, 712, 943, 1269, 1346, 1376, 1554, 4814, 5767`; `app_jobs_test.go:423, 555, 594, 714, 951`; `app_tasks_test.go:180`; `app_update_test.go:395, 409, 522, 572, 651, 696`; `app_plugins_test.go:915, 918, 981`; `app_retained_subscription_test.go:300`; `app_retirement_resume_test.go:852`; `app_dirs_test.go:99`.

Where the test injects the error, keep it in a variable and use `errors.Is`. `hubUpdateApply` turns a failed check into `errors.New(fresh.CheckError)` (`app_update.go:328`), so 409 should assert an error and zero upgrades. For "job not found", the `InvalidParams` code is already asserted. Checks that a secret or a path is absent are legitimate and stay.

### 15. Local timers in place of `testwait` (medium, flaky-risk, about -120)

68 lines in the slice match `time.Sleep(` or `case <-time.After`; 11 files use `testwait`. The tightest limits are one second: `app_retained_subscription_test.go:100, 123, 133, 138, 243, 255` and `app_launch_commit_test.go:58`. Hand-written polls: `app_retained_subscription_test.go:157-160`, `app_rendezvous_starvation_test.go:470`, `app_retirement_resume_test.go:737-744`. `app_write_applied_test.go:146` and `app_mcp_oauth_test.go:333` have their own limits. `app_harness_admin_test.go:742` is inside a synctest bubble and is fine.

Plan: receive on the completion channel directly where the test's own timeout is enough, and use `testwait.Until` for polls.

### 16. Almost everything runs serially (medium, slow, about +200)

64 of 868 slice tests (254 of 4,613 in the package) call `t.Parallel()` at top level, and 101 slice files have none. `app_instances_test.go` has 147 tests with their own temp dirs and an injected environment, and no `t.Setenv`. The blockers there are swaps of package variables at 2930 (`endpointFingerprintKeyOwner`) and 3080 (`endpointFingerprintKeyMode`), and `endpointFingerprintKeyLink` in `app_instances_key_test.go`.

Plan: start with the instances family. Keep the three swapping tests serial: Go runs parallel tests only after the serial ones finish, so they cannot overlap. Measure before and after, because the hub suite is already split across processes by the shard runner and the gain may be small. The update tests stay serial, since `setBuild` resets package state.

### 17. Edit-refusal, alias and lock tests that are rows of one table (medium, over-testing, about -230)

- Edit refusals: `app_instances_test.go:3888, 3934, 3971, 4092`.
- Listing omits unsafe authored fields: `:3807, 3827, 3861`.
- Mutation waits for an in-flight credential write: `:2270` and `:4459` are rows of the table at `:2311`; carry over the moved or cleared key check.
- Alias and dated-variant toggles: `app_instances_disabled_test.go:108` and `:136` use the same TOML; also 165 and 209.
- Fixtures: `newInstancesFixture` and `newFlakyReloadFixture` (`app_instances_test.go:154-217`) differ only in hooks, so the second should call the first.

Proof: each row keeps its own input and expectation; mutate the matching rule and see that row fail.

### 18. Job-journal writers are copied (low, duplicate-helpers, about -35)

`app_jobs_test.go:775` `writeRawJobJournal` repeats `writePersistedActivityLog` (259), apart from creating the `jobs` directory. The latter takes a `time.Time` it ignores. Keep one. The empty-past-index setup at 372, 639 and `app_tasks_test.go:125` can share a helper.

### 19. One 721-line test function (low, organization, about -90)

`app_credential_probe_transitions_test.go:346` holds 21 `t.Run` cases. Two endings repeat: "refused with a conflict and did not publish the old verdict" and "probe still current". Extract `requireRefused(t, probe, staleStatus)` and `requireCurrent(t, probe, status)`. The cases are distinct transitions and all stay.

### 20. `app_credentials_coverage_test.go` is named for a coverage push (low, organization, about -20)

Five tests, 61 lines. They are real tests of `classifyCredentialTestError`. Fold the four classification tests into a table and move everything to `app_credentials_credentialtest_test.go`. Keep the `credentialTestResponse` check (56): the other `app_credentials*` tests in the slice do not assert the `Provider` field.

### 21. Archive fixture takes a prober that never varies (low, duplicate-helpers, about -25)

`app_archive_test.go:319, 676, 702, 737, 768, 800, 857` pass the same idle prober to `archiveTestHub`. Build it into the helper.

## Recommended sequence

1. Findings 4 and 5: fix the tests that can pass without testing anything, and the two-second spin.
2. Findings 3 and 10: remove contained tests, each with its mutation proof.
3. Findings 1 and 17: fold the instances tables.
4. Finding 2: split the instances file, as a pure move.
5. Findings 6, 7, 11: one PR per topic.
6. Finding 16, measured, once the instances family is split.
7. Findings 8, 9, 12-15 and 18-21 when those files are next touched, or as one cleanup PR.

Estimated total: about -2,300 lines.

## Inventory

"Parallel" counts top-level `t.Parallel()` calls; "Setenv" counts `t.Setenv` calls.

| File | Lines | Tests | Parallel | Setenv |
|---|---:|---:|---:|---:|
| app_instances_test.go | 6103 | 147 | 0 | 0 |
| app_mcp_oauth_test.go | 2365 | 15 | 3 | 11 |
| app_retirement_resume_test.go | 1547 | 17 | 0 | 0 |
| app_models_test.go | 1409 | 35 | 17 | 0 |
| app_archive_test.go | 1300 | 28 | 0 | 5 |
| app_daemons_test.go | 1284 | 18 | 0 | 0 |
| app_notices_test.go | 1209 | 23 | 0 | 0 |
| app_harness_admin_test.go | 1104 | 32 | 0 | 7 |
| app_credential_probe_transitions_test.go | 1066 | 1 | 0 | 0 |
| app_plugins_test.go | 1002 | 24 | 0 | 0 |
| app_jobs_test.go | 978 | 23 | 0 | 0 |
| app_instances_models_test.go | 969 | 7 | 0 | 1 |
| app_write_applied_test.go | 950 | 17 | 0 | 0 |
| app_file_input_test.go | 891 | 13 | 12 | 0 |
| app_navigation_test.go | 836 | 14 | 0 | 0 |
| app_update_test.go | 763 | 24 | 0 | 0 |
| app_search_scope_test.go | 738 | 19 | 0 | 0 |
| app_history_content_bounded_upstream_test.go | 660 | 5 | 0 | 0 |
| app_files_search_test.go | 655 | 4 | 0 | 1 |
| app_provider_reload_test.go | 598 | 12 | 10 | 1 |
| app_launch_test.go | 592 | 18 | 0 | 0 |
| app_rendezvous_starvation_test.go | 568 | 2 | 1 | 0 |
| app_delete_strict_reap_test.go | 546 | 7 | 0 | 0 |
| app_rename_test.go | 521 | 11 | 0 | 0 |
| app_project_identity_response_test.go | 508 | 8 | 0 | 0 |
| app_spawn_slashcatalog_test.go | 455 | 14 | 0 | 14 |
| app_search_toplevel_test.go | 437 | 12 | 12 | 0 |
| app_plugin_preview_test.go | 429 | 9 | 0 | 0 |
| app_harness_recovery_test.go | 412 | 5 | 0 | 0 |
| app_request_ownership_cancellation_test.go | 401 | 5 | 0 | 0 |
| app_update_check_fields_test.go | 393 | 10 | 0 | 0 |
| app_search_test.go | 386 | 13 | 0 | 0 |
| app_credential_endpoint_agreement_test.go | 376 | 4 | 0 | 0 |
| app_instances_disabled_test.go | 367 | 12 | 0 | 0 |
| app_instances_key_unix_test.go | 360 | 6 | 0 | 0 |
| app_activity_test.go | 357 | 11 | 0 | 0 |
| app_capability_parity_test.go | 326 | 2 | 0 | 0 |
| app_git_head_test.go | 313 | 11 | 1 | 0 |
| app_pin_section_test.go | 309 | 6 | 0 | 0 |
| app_command_list_test.go | 307 | 10 | 0 | 4 |
| app_retained_subscription_test.go | 306 | 4 | 0 | 0 |
| app_mobile_test.go | 295 | 13 | 0 | 0 |
| app_plugin_autoupgrade_test.go | 295 | 6 | 3 | 0 |
| app_update_invocation_test.go | 286 | 8 | 0 | 1 |
| app_harness_options_test.go | 266 | 6 | 0 | 2 |
| app_plugin_components_test.go | 258 | 1 | 1 | 0 |
| app_manager_mode_lifecycle_test.go | 256 | 1 | 0 | 0 |
| app_recovery_persistence_test.go | 252 | 1 | 0 | 0 |
| app_favorite_test.go | 251 | 7 | 0 | 0 |
| app_mutation_status_merge_test.go | 251 | 3 | 3 | 0 |
| app_tasks_test.go | 245 | 7 | 0 | 0 |
| app_credential_rejection_sessions_test.go | 244 | 10 | 0 | 0 |
| app_spawn_slashcatalog_availability_test.go | 244 | 6 | 0 | 5 |
| app_harness_probe_test.go | 236 | 3 | 0 | 2 |
| app_credential_rejection_listings_test.go | 232 | 5 | 0 | 0 |
| app_credentials_auth_none_test.go | 227 | 4 | 0 | 0 |
| app_jobs_page_test.go | 188 | 2 | 0 | 0 |
| appwire_mutation_image_validation_test.go | 176 | 1 | 0 | 0 |
| app_project_delete_cancellation_test.go | 175 | 1 | 0 | 0 |
| app_harness_launch_test.go | 170 | 5 | 0 | 1 |
| app_models_launch_push_test.go | 169 | 6 | 0 | 0 |
| app_aside_test.go | 165 | 4 | 0 | 0 |
| app_provider_onboarding_test.go | 164 | 1 | 0 | 0 |
| app_stopped_deletion_test.go | 152 | 2 | 0 | 0 |
| app_delete_stop_before_root_test.go | 151 | 2 | 0 | 0 |
| app_upgrade_test.go | 149 | 7 | 0 | 0 |
| app_update_prefix_test.go | 147 | 4 | 0 | 0 |
| app_history_content_remote_test.go | 146 | 1 | 0 | 0 |
| app_models_refresh_test.go | 145 | 1 | 0 | 1 |
| appwire_catalog_test.go | 145 | 4 | 0 | 0 |
| app_instances_keymode_test.go | 136 | 2 | 0 | 0 |
| app_instances_refresh_test.go | 135 | 3 | 0 | 0 |
| app_dirs_test.go | 133 | 1 | 0 | 1 |
| app_launch_approval_test.go | 131 | 4 | 0 | 0 |
| app_pin_root_index_test.go | 130 | 5 | 0 | 0 |
| app_instances_listkey_test.go | 128 | 2 | 0 | 0 |
| app_instances_rename_lock_test.go | 127 | 1 | 0 | 0 |
| app_sources_test.go | 127 | 3 | 0 | 0 |
| app_credentials_credentialtest_test.go | 126 | 2 | 0 | 0 |
| app_codex_live_roster_test.go | 114 | 4 | 0 | 0 |
| app_harness_login_test.go | 114 | 1 | 0 | 1 |
| app_transcripts_test.go | 112 | 3 | 0 | 0 |
| app_harness_routing_test.go | 108 | 1 | 0 | 0 |
| app_harness_availability_test.go | 102 | 3 | 0 | 0 |
| app_instances_nilauth_test.go | 102 | 2 | 0 | 0 |
| app_search_snippet_test.go | 102 | 6 | 0 | 0 |
| app_history_content_overlap_test.go | 101 | 1 | 0 | 0 |
| app_launch_preview_test.go | 101 | 2 | 0 | 0 |
| app_page_before_capability_test.go | 99 | 3 | 0 | 0 |
| app_instances_credential_required_test.go | 97 | 1 | 0 | 0 |
| app_copilot_roster_cache_test.go | 88 | 1 | 0 | 0 |
| app_instances_key_test.go | 85 | 2 | 0 | 0 |
| app_harness_concurrent_unix_test.go | 83 | 1 | 0 | 0 |
| app_subagent_preview_test.go | 83 | 3 | 0 | 0 |
| app_stopped_recovery_test.go | 81 | 1 | 0 | 0 |
| appwire_skill_input_gate_test.go | 80 | 1 | 1 | 0 |
| app_update_deadline_test.go | 78 | 3 | 0 | 0 |
| app_harness_recovery_unix_test.go | 77 | 2 | 0 | 0 |
| app_launch_commit_test.go | 71 | 1 | 0 | 0 |
| app_update_platform_test.go | 67 | 2 | 0 | 0 |
| app_instances_lock_balance_test.go | 63 | 1 | 0 | 0 |
| app_read_deletion_admission_test.go | 63 | 1 | 0 | 0 |
| app_credentials_coverage_test.go | 61 | 5 | 0 | 0 |
| app_manager_mode_test.go | 61 | 3 | 0 | 0 |
| app_recovery_initialization_test.go | 60 | 2 | 0 | 0 |
| app_delegate_stop_test.go | 58 | 2 | 0 | 0 |
| app_sources_open_linux_test.go | 56 | 1 | 0 | 0 |
| app_history_content_test.go | 55 | 1 | 0 | 0 |
| app_sources_deletion_fence_cancellation_test.go | 51 | 1 | 0 | 0 |
| appwire_validation_test.go | 36 | 3 | 0 | 0 |
| app_project_delete_test.go | 32 | 1 | 0 | 0 |
| appwire_image_validation_fuzz_test.go | 26 | 0 | 0 | 0 |

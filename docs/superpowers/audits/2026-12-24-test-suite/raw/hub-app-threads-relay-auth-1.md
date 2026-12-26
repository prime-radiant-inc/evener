# Test audit slice: hub-app-threads-relay-auth-1

48 files, 26,444 lines, 478 tests, all in package `hub` under `cmd/evener-hub/`. Read-only audit: no tests, builds or mutations were run.

## Health

The behavior coverage is strong: most tests drive a real hub over WebSocket, real stores and real rendezvous files, with fakes only at the provider or process boundary. The cost is copied setup. Relay, force-stop, fork and auth tests each rebuild the same fixtures, often beside a helper that already does it. A few checks cannot catch the bug they describe: four relay checks for "no notification" look before a leak could arrive, one logout test reads the wrong key, and one relay test asserts its own local counter. No product defect was confirmed.

## What was read

All 48 files were opened and read through. Long lines were cut at 150 to 190 columns, and `app_auth_conditional_set_test.go:650-690` was seen only in part. Production code was read only where a finding depends on it (`app_auth.go` Logout, `app_relay_fanout.go` publication, `app_relay_types.go` timeouts). Files outside the slice were searched for counts, not read.

## Inventory

| File | Lines | Tests |
|---|---:|---:|
| app_relay_test.go | 4078 | 50 |
| app_fork_capabilities_test.go | 2668 | 36 |
| app_force_stop_test.go | 2527 | 47 |
| app_item_page_fit_test.go | 2388 | 44 |
| app_auth_test.go | 2324 | 50 |
| app_auth_conditional_set_test.go | 1313 | 23 |
| app_relay_read_progress_test.go | 877 | 11 |
| app_auth_flow_endpoint_test.go | 765 | 17 |
| app_auth_instance_test.go | 743 | 20 |
| app_auth_credentials_test.go | 726 | 13 |
| app_auth_credential_rejection_test.go | 657 | 20 |
| app_relay_alias_test.go | 648 | 6 |
| app_live_prefetch_test.go | 459 | 14 |
| app_force_stop_descendant_test.go | 452 | 9 |
| app_auth_wire_fixture_test.go | 433 | 1 |
| app_relay_closed_capabilities_test.go | 400 | 8 |
| app_item_page_fit_window_cache_test.go | 358 | 4 |
| app_relay_navigation_test.go | 298 | 4 |
| app_auth_credentials_fingerprint_test.go | 280 | 5 |
| app_relay_state_test.go | 270 | 8 |
| app_force_stop_exit_faults_test.go | 261 | 5 |
| app_item_page_fit_outline_test.go | 248 | 2 |
| app_force_stop_persist_refusal_test.go | 221 | 4 |
| app_auth_device_sweep_test.go | 205 | 5 |
| app_auth_key_order_test.go | 205 | 3 |
| app_auth_none_credential_test.go | 194 | 3 |
| app_auth_flow_expiry_test.go | 188 | 3 |
| app_item_page_fit_cache_test.go | 188 | 3 |
| app_auth_modes_test.go | 175 | 4 |
| app_auth_gcpadc_test.go | 174 | 8 |
| app_auth_clear_stored_key_test.go | 166 | 5 |
| app_relay_gaps_test.go | 158 | 10 |
| app_auth_logout_atomic_test.go | 147 | 1 |
| app_force_stop_remote_test.go | 145 | 4 |
| app_relay_coverage_test.go | 145 | 10 |
| app_relay_departure_test.go | 140 | 2 |
| app_force_stop_reservation_wait_test.go | 113 | 2 |
| app_auth_credentialjson_guard_test.go | 100 | 1 |
| app_auth_device_binding_test.go | 95 | 2 |
| app_relay_status_json_test.go | 87 | 1 |
| app_relay_identity_test.go | 64 | 1 |
| app_auth_scheme_pin_test.go | 62 | 1 |
| app_relay_status_passes_test.go | 57 | 1 |
| app_fork_recovery_test.go | 56 | 1 |
| app_relay_backstop_test.go | 53 | 1 |
| app_auth_logout_result_test.go | 52 | 1 |
| app_force_stop_phases_test.go | 48 | 3 |
| app_item_page_fit_files_test.go | 33 | 1 |

## Findings

All locations are in `cmd/evener-hub/`. Net line counts are estimates. Every removal names a survivor and a seeded mutation to run at PR time; none of those mutations has been run.

### hub-app-threads-relay-auth-1-1: Negative notification checks run before a leak could arrive (weak-oracle, high)

Sites: `app_relay_test.go:311-316, 412-422, 3349-3354, 3572-3577`.

Each test waits for the delivery's `Acknowledge` callback, then does `select { case <-client.Notifications(): t.Fatalf(...); default: }`. `publishDelivery` in `app_relay_fanout.go` calls `server.Broadcast` and then `acknowledge`, and the frame still has to cross a real WebSocket to the client. A leaked frame that arrives a moment later is missed.

The follow-up at `app_relay_test.go:3366` makes one case worse: after sending a stale delta and a live delta, it checks only `got.Method == NotifyOverlayDelta`. A late stale frame satisfies the check meant for the live one. The `Delta` values "stale" and "live" are in the fixture and are never compared.

The right pattern is already in the package: `app_relay_alias_test.go:569-640` broadcasts a `test/alias-barrier` notification and counts what arrived before it.

Plan: fold the three `alias*UntilBarrier` loops into one `notificationsUntilBarrier(t, client)` that returns everything seen, with filtering at the caller. Move it to `app_rpc_relay_helpers_test.go` and use it at the four sites. Decode `Delta` at 3366.
Mutation: make `publishTarget` ignore `backgroundFenceError`; `TestHubAtomicRelayPublicationStopsAfterDeletionWins` must fail every time. Net about -20.

### hub-app-threads-relay-auth-1-2: Codex logout test checks a key it never wrote (weak-oracle, high)

Site: `app_auth_test.go:1421-1441`. The test stores `store.Set("openai-codex", ...)` and then checks `store.Get("openai")`, so "file key still present" cannot fire. `Removed` and `ActiveSource` do not cover the gap: `removed = true` is set separately from the clear (`app_auth.go:689-694`), and Codex status is "none" whether or not a stored key exists (`app_auth_test.go:1262`).

Plan: read `openai-codex`. Mutation: delete the `clearCredential` call at `app_auth.go:690` and keep `removed = true`; the corrected test must fail. No production bug was found: the code clears the right name. Net 0.

### hub-app-threads-relay-auth-1-3: Coverage-labelled relay files, with one test that cannot fail (weak-oracle, medium)

Sites: `app_relay_gaps_test.go:12-158`, `app_relay_coverage_test.go:13-145`.

- `TestHubThreadReadResultFinishIdempotent` (`app_relay_coverage_test.go:101`) increments a local `callCount` once and asserts it equals 1. It never looks at the handoff or the release count.
- Seven `TestStampClosedThreadCapabilities*` tests cite production line numbers ("line 160-161") and are named for a function that no longer exists. Missing status, null status, string status and active-without-set are rows in the byte-exact table at `app_relay_status_json_test.go:39-70`; the non-status method is covered at `app_relay_closed_capabilities_test.go:212`.
- Unique cases: nil params and malformed params JSON.
- `TestRelayRetryClockFuncWait` (`app_relay_coverage_test.go:49`) tests a function adapter.
- Four backoff tests (`gaps:123, 141, 151`, `coverage:13`) and four `finish` tests (`coverage:63-99`) are single-row variants. `fakeRelayHandoff` is another handoff fake beside `guardedRelayHandoff` and `recordingRelayHandoff`.

Plan: move nil and malformed params into one small direct stamp table; one backoff table (min, double, cap, reset); one `finish` table that calls `finish` twice and asserts one commit or abort and one release. Delete both files. This fits the settled ruling that `cov_*` files are pruned and behavior kept.
Mutation: remove the `once` guard in `finish`; the new table must fail. Net about -190.

### hub-app-threads-relay-auth-1-4: Force-stop test is a subset of the next one (duplicate-tests, medium)

Sites: `app_force_stop_test.go:2349-2429` and `:2439-2527`. Both build the same entry, the same `deletionTargetState` swap, the same controller and the same `synctest` flow, and both assert conflict, replacement Resume still live, and no kill. The second also asserts the recovery epoch and connection sequence.

Plan: delete `TestForceStopRevalidatesIdentityUnderFenceBeforeCancelingResume`, keep `TestForceStopFenceRefusalLeavesAdmissionEpochsUnchanged`, and carry over the comment about the post-fence drain window.
Mutation: remove the under-fence identity recheck; the survivor must fail. Net about -85.

### hub-app-threads-relay-auth-1-5: Force-stop variants that should be tables or use the existing fixture (duplicate-tests, medium)

- Expected-daemon refusals `app_force_stop_test.go:1710, 1739, 1768, 1845`: the first three differ only in which marker field changes. One four-row table; keep the `RecoveryState` check for every row (only 1710 has it today).
- Delegate fences `app_force_stop_descendant_test.go:74, 97, 120`: same setup, varying wait error and when the child is created. One three-row table.
- Cleanup failures `app_force_stop_test.go:2128, 2163, 2205`: shared tail.
- Exit faults `app_force_stop_exit_faults_test.go:80, 105`: two rows.
- `app_force_stop_persist_refusal_test.go:25, 122` rebuild what `newForceStopExitFixture` (`app_force_stop_exit_faults_test.go:29`) provides.

Mutations: drop each compared field from the daemon identity in turn (session, start time, protocol); each must fail its own row. Net about -170.

### hub-app-threads-relay-auth-1-6: Recovery-lock setup copied across the package (duplicate-helpers, medium, cross-cutting)

The sequence `BeginForceStop`, `PersistForceStop`, sometimes `ConfirmForceStop`, then `Finish` appears about 62 times: `app_force_stop_test.go` 16 (331, 1005, 1034, 1216, 1224, 1296, 1362, 1474, 1661, 1672, 1692, 1977, 2037, 2100, 2168, 2255), `app_resume_alias_test.go` 14, `app_fork_capabilities_test.go` 9 (253, 440, 562, 1121, 1242, 1378, 1765, 2009, 2488), `resume_lifetime_test.go` 7, `force_stop_confirmed_stopped_cancellation_test.go` 4, and one or two each in nine more files. `recordResumeRedirect` (`app_fork_capabilities_test.go:2485`) is a local version of it.

Plan: one helper in a force-stop helpers file that records a stopped session and returns its state, with confirmed and unconfirmed forms. Leave alone the tests whose subject is the order of those calls (`resume_lifetime`, `resume_lock_redirect`). Net about -250.

### hub-app-threads-relay-auth-1-7: Relay tests rebuild the same hub, lease and clients (missing-kit, medium, cross-cutting)

- The 20-line echo lease (parse `params.Ref`, answer a thread for it, allow the handoff) is pasted at `app_relay_test.go:239, 358, 441, 522, 640, 793, 878, 996, 1140, 1397` and `app_rpc_relay_stop_test.go:134, 588`.
- Two-client dial, initialize and subscribe is repeated in the tests at `app_relay_test.go:227, 351, 434, 633, 785, 865, 983, 1133, 1369`.
- `httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))` appears 18 times in `app_relay_test.go` although `newRelayTestServer` (`:27`) and `dialHubRPCInitialized` (`rpc_test_helpers_test.go:50`) exist.
- The remap setup (old lease, new lease, switchable resolver) is repeated at `:2287, 2410, 2520, 3016, 3154, 3280, 3967`.

Plan: adopt the existing helpers first. Then add `echoRelayLease(deliveries)`, a root-and-child subscribe helper and a remap fixture. Keep the per-test gates (793, 878, 996) as a hook on the lease, not as options. Put them with the fakes from `app_relay_test.go:3673-3960` in `app_rpc_relay_helpers_test.go`. Net about -450.

### hub-app-threads-relay-auth-1-8: Relay idle-interval and observer swaps repeated (duplicate-helpers, low)

`hubRelayIdleInterval` is saved, changed and restored by hand at 9 sites in `app_relay_test.go`, 2 in `app_relay_departure_test.go` and 1 in `app_relay_backstop_test.go`. `observeHubRelay` is assigned 12, 4 and 2 times in those files, 2 in `app_relay_read_progress_test.go` and 3 in `app_rpc_deletion_fence_test.go`.

Plan: `setRelayIdleInterval(t, d)` and `captureHubRelay(t)`. Fold `app_relay_backstop_test.go` (53 lines), `app_relay_departure_test.go` (140) and `app_relay_identity_test.go` (64) into one relay retirement file. Net about -70.

### hub-app-threads-relay-auth-1-9: Fork tests repeat setup and overlap (missing-kit, medium)

`app_fork_capabilities_test.go` is 2,668 lines.

- `ThreadForkParams` with the same source key and "forked input" appears 22 times; the before/after metadata count 8 times; roster refresh or list swaps 9 times; marking a session as a subagent 6 times; an in-process daemon with rendezvous at 38, 728, 1162, 2033, 2553.
- `:1808` and `:2188` run the same refresh-fails check for a direct ref and for an alias: one table with target and deleted as columns.
- `:150` overlaps `:480`; its past-index miss and wrong-session rows are unique and become rows of `:480`.
- `:88` has a `wantOK` column that is true in every row, with a dead branch.
- `:708` walks struct tags by reflection and fails on a field name containing "resume", "restart" or "recovery". It tests a naming guess, not behavior.

Plan: `forkInput(ref)`, `requireNoNewSession(t, stateDir, func())` and `swapRosterRefresh(t, fn)`; fold the pairs; delete the dead branch and the reflection test. Survivor for the recovery fence is the `restartRequired` row in `app_relay_status_json_test.go`.
Mutation: remove the durable deletion check on the resolved session; the alias row must fail. Net about -330.

### hub-app-threads-relay-auth-1-10: Status-stamp behavior is tested in five files (duplicate-tests, medium)

Sites: `app_relay_status_json_test.go:22`, `app_relay_status_passes_test.go`, `app_relay_closed_capabilities_test.go:24, 174, 212, 233`, `app_relay_gaps_test.go`, `app_fork_capabilities_test.go:320`.

The byte-exact table in `app_relay_status_json_test.go` already covers unknown-field preservation (row 1), the closed set (rows 2 and 3) and the restart fence (row 9). In `app_fork_capabilities_test.go:337-360` the loop over three raw payloads re-runs an identical `restartRequired` case each time. That table uses parallel `frames` and `want` arrays, and its name ends "AsBeforeTheOnePassStamp", which describes history.

Plan: turn it into a named-row table and rename it by behavior. Delete `closed_capabilities:174` and `:233` after adding any missing field as a row. Keep `:24`, `:75` and `:122`, which test where the answers come from. Move the restart case out of the loop. Move `TestHubRelayRelayKeyImageMetadata` (`:258`) to the image tests. Keep the allocation guard.
Mutation: replace the daemon's set with the closed set on an idle frame; a table row must fail. Net about -100.

### hub-app-threads-relay-auth-1-11: Tests that match message text (weak-oracle, medium)

These break the rule in `docs/developing-evener/testing.md` ("Copy Is Not a Test Oracle"):

- `app_auth_credential_rejection_test.go:150-151` (full sentences) and `:653-657` (one full sentence is the entire test).
- `app_auth_conditional_set_test.go:942, 972` (full `Reason`) and `:427` (`Reason` contains the layer name).
- `app_auth_credentials_test.go:405` (compares with `credentialTestConfigurationMessage`, imported from the code).
- `app_fork_capabilities_test.go:1306, 1311, 1730, 1734, 2358, 2364, 2443, 2447`.
- `app_force_stop_test.go:318-323, 1542`.

Plan: for rejection, assert `AuthTestStatusAuthRejected`, a non-empty status error and no provider text, which the test already checks; keep the 401/403 number as a value; delete `:653`. For conditional set, assert the outcome. If clients need to know which layer blocked the write, that calls for a typed field, a product decision for Jesse. In the fork tests keep code, retryability and the ref or PID values, which are data. Net about -30.

### hub-app-threads-relay-auth-1-12: Auth controller setup pasted around an existing helper (duplicate-helpers, medium)

`store, _ := credentials.LoadStore(...)`, discarding the error, appears 18 times in `app_auth_test.go`, 7 in `app_auth_gcpadc_test.go`, 4 in `app_auth_clear_stored_key_test.go` and 1 in `app_auth_device_sweep_test.go`. Most are followed by `newHubAuthControllerWithStore`, a state dir and `attachTestRegistry`, which `newTestAuthController` (`app_auth_instance_test.go:76`) already does. `authopenai.AuthRecord{` is written out 11 times in `app_auth_test.go` beside `makeOAuthRecord` (`app_auth_instance_test.go:95`).

Plan: switch to the two helpers; keep a hand-built controller only where the missing state dir or nil store is the subject (`app_auth_test.go:1537, 2258, 2300`). Net about -170.

### hub-app-threads-relay-auth-1-13: OAuth login and device stubs rewritten per test (missing-kit, medium)

`exchangeCode = func` appears 8 times (`app_auth_test.go` 3, `app_auth_flow_endpoint_test.go` 4, `app_auth_flow_expiry_test.go` 1). `requestDeviceCode` is stubbed 14 times, `pollDeviceOnce` 8 and `exchangeDevice` 7 across those files plus `app_auth_device_sweep_test.go` and `app_auth_device_binding_test.go`. The expiry file already has start and complete helpers, and `app_auth_flow_endpoint_test.go` has the callback URL helper.

Plan: `scriptCodexLogin(ctrl, duringExchange)` and `scriptCodexDevice(ctrl, duringExchange)`, where the callback does the mid-flow change under test. Keep the Copilot and Codex tests separate: they run different provider code. Net about -200.

### hub-app-threads-relay-auth-1-14: Credential-lock tests rely on fixed waits (flaky-risk, medium)

- `app_auth_test.go:1756, 1889` and `app_auth_gcpadc_test.go:158` hold `credMu`, start a goroutine, sleep 100 ms, rename and unlock. The comment says the result does not depend on the wait. That holds for passing code; a regression is caught only if the goroutine reaches the bad read within 100 ms.
- `app_auth_test.go:1962-2077` and `:2089-2199` paste the same paused-write setup (about 100 lines each) and use 100 ms negative windows at 2022, 2032 and 2158.
- `app_auth_logout_atomic_test.go` shows a deterministic signal through the `resolveEndpointFingerprintKey` seam.

Plan: one `renameWhileBlocked` helper for the three rename tests, using that seam where the call passes through it; check this for `ApiKeySet` and `CredentialJsonSet` before relying on it. One `pauseCredentialWrite` helper and a three-row table over instances list, auth list and status.
Mutation: read the scheme before taking the lock in each of the three writes; each test must fail. Net about -110.

### hub-app-threads-relay-auth-1-15: Auth tests to fold or delete (duplicate-tests, medium)

- `TestCredentialRejection_AProbeThatRacedAWriteRecordsNothing` (`app_auth_credential_rejection_test.go:291`) repeats the "stale rejection" subtest at `app_auth_credentials_test.go:540`, which also checks a fresh probe. Delete the first.
- `app_auth_test.go:1556` and `:1574`: identical setup, one assertion each. Merge.
- `app_auth_gcpadc_test.go:64, 76, 88, 100`: four rejected pastes, one table keyed on the sentinel error.
- `app_auth_credentialjson_guard_test.go` (100 lines) is an audit probe. Its removed-instance case is unique: fold it into the refusal tests in `app_auth_gcpadc_test.go` and delete the file.
- `app_auth_credentials_test.go:325, 346, 371`: one missing-credential table.
- `app_auth_test.go:1196` overlaps `app_auth_modes_test.go:111`; add "ollama" there and delete it.
- `app_auth_test.go:746` and `:791` repeat a positive-control block; two rows.
- `app_auth_device_sweep_test.go:135` overlaps the pending phase of `app_auth_test.go:384`; keep the 4 s and 5 s boundary as steps there.
- `app_auth_credentials_fingerprint_test.go:139` adds only a call count of 1 to the "success" row at `app_auth_credentials_test.go:241`.
- `app_auth_modes_test.go:22` says a new scheme is covered "with no edit", but it loops over a hand-written map. Correct the comment.

Mutation for the first item: record a rejection without checking the write generation; the "stale rejection" subtest must fail. Net about -320.

### hub-app-threads-relay-auth-1-16: Conditional-set tests repeat tables and TOML, with two detached comments (duplicate-tests, low)

`app_auth_conditional_set_test.go`: the six authored-but-unresolved layers are listed in both `:388` and `:443`; the skip tables at `:388, 916, 991` share a body; `revisionFor` and the same TOML are defined in both `:498` and `:567`. The comment for the "skips an authored credential" test sits on `RefusesCommandExpression` (from about `:360`, above `:374`), and the comment for `InstanceEntryExposesConfigRevision` (`:611`) sits above `:498`.

Plan: one shared row slice, one skip table, one `revisionFor`; move the comments. Net about -110.

### hub-app-threads-relay-auth-1-17: Page-fit fixtures written out at each use (duplicate-helpers, medium)

In `app_item_page_fit_test.go`, `TranscriptItemWindow{Candidates` is written out 21 times although `testWindowCandidateResult` (`:2100`) exists. An identity callback is passed 13 times across the page-fit files where `nil` works (`:2076`). Ten sites reassign candidate positions by hand (880, 1036, 1074, 1139, 1237, 1451, 1542, 1587, 1700, 1877). Seven capture `MintContinuationCursor` (1000, 1473, 1551, 1596, 1762, 1830, 1894). The pending-ask slice is built 8 times (418, 500, 626, 727, 796, 851, 929, 2271), and twice more in the outline file.

Plan: adopt `testWindowCandidateResult` and `nil`, then add three helpers (renumber, capture cursor, pending asks) in `app_item_page_fit_helpers_test.go` with the existing helpers from `:2100-2215`. Net about -230.

### hub-app-threads-relay-auth-1-18: Page-fit tests to fold (duplicate-tests, medium)

- `TestPackTranscriptItemPageTurnsListUsesSameRules` (`app_item_page_fit_test.go:163`) compares read and list item IDs for 45 candidates. `TestPackTranscriptItemLegacyWrappersKeepExactBytes` (`:2050`) checks exact bytes of both for the same 45. Delete the first; rename the second without "Legacy".
- Same setup, one table each: `:16` and `:57`; `:1530` and `:1575`; `:1319` and `:1346`; `:1061`, `:1127` and `:1190`.
- `:1716` and `:1803` are two tables with one body; merge with a budget column.
- `linearPackOutline` (`app_item_page_fit_outline_test.go:16-112`) keeps a retired packer as an oracle for two tests. It works. Replacing it with a check that the page fits and one more older item would not is optional.

Keep the nine stamp tests: each pins a different branch.
Mutation: change the item cap in the list wrapper only; `:2050` must fail. Net about -180.

### hub-app-threads-relay-auth-1-19: Live-prefetch setup repeated (duplicate-helpers, low)

`app_live_prefetch_test.go`: `:332` rebuilds about 30 lines that the file's `copilotListingController` provides; `:47` and `:85` share command-credential setup; `:240` and `:257` are two rows of one fallback table. Net about -65.

### hub-app-threads-relay-auth-1-20: Shared helpers live in topic test files (organization, medium, cross-cutting)

Number of test files that mention each helper, and where it is defined: `writeProvidersToml` 22 (`app_auth_instance_test.go:27`), `forceStopControllerFunc` 20 (`app_force_stop_test.go:32`), `newTestAuthController` 19 (`app_auth_instance_test.go:76`), `newTestRegistry` 19 (`:63`), `forceStopProcess` 14 (`app_force_stop_test.go:38`), `makeOAuthRecord` 11 (`app_auth_instance_test.go:95`), `clearProviderKeysFromEnvironment` 10 (`app_auth_credentials_test.go:184`), `recordingRelayHandoff` 9 (`app_relay_test.go:3874`), `attachTestRegistry` 7 (`app_auth_test.go:2239`), `relaySessionTestSource` 7 (`app_relay_test.go:3673`).

`assertWireCode` (`app_host_admin_test.go:1735`, 32 files) and `requireWireError` (`rpc_test_helpers_test.go:61`, 26 files) both check a wire error code. Keep `requireWireError`, which also returns the error.

Plan: move into `app_auth_helpers_test.go`, `app_force_stop_helpers_test.go` and `app_rpc_relay_helpers_test.go`. Moves only, then retire `assertWireCode`. Net about -10.

### hub-app-threads-relay-auth-1-21: Oversized files and scattered auth topics (organization, medium)

Over the 2,500-line guide: `app_relay_test.go` 4,078, `app_fork_capabilities_test.go` 2,668, `app_force_stop_test.go` 2,527. Close to it: `app_item_page_fit_test.go` 2,388, `app_auth_test.go` 2,324. Auth is spread over 20 `app_auth*_test.go` files (9,004 lines) for one production file, `app_auth.go`, with four naming styles (`TestAuth_`, `TestAuthTest`, `TestHubRPCAuth`, `TestCredentialRejection_`).

Plan, after the deletions, moving tests whole and checking with `scripts/ops/test-inventory.sh`:

- Relay: atomic rejoin, daemon gone, remap and routing, retirement, deletion fence.
- Force stop: move the recovery-admission tests (1002-1550) out.
- Auth: status, Codex flow, Copilot flow, API key, probe, locking, plus the wire fixture file as it is.

Net 0.

### hub-app-threads-relay-auth-1-22: Review history in test comments and names (docs, low)

18 of the 48 files have comments naming a review tool, review round, PR or issue number, or tracker ID (41 matching lines). Examples: `app_relay_test.go:509, 632`, `app_fork_capabilities_test.go:931`, `app_force_stop_test.go:1966, 2027, 2342`, `app_auth_instance_test.go:547, 549, 588`, `app_auth_conditional_set_test.go:662`, `app_auth_key_order_test.go:3`, `app_auth_modes_test.go:6, 8`, `app_force_stop_persist_refusal_test.go:22, 120, 176`, `app_force_stop_descendant_test.go:328, 399`. `AGENTS.md` puts this history in commit messages.

Plan: reduce each to the invariant in the PR that already touches the file; no separate sweep. Net about -60.

### hub-app-threads-relay-auth-1-23: Tight one-second limits and package globals (flaky-risk, low)

`app_relay_test.go` has 23 `time.After(time.Second)` failure limits (first at 87, last at 3668) on events that cross a real WebSocket, while newer tests use 10 seconds. On a loaded host these can fail without a bug. `app_relay_test.go:722` always waits 1,500 ms to prove an absence, `:515` waits for a real 3-second guard timeout (`app_relay_types.go:148`), and `app_auth_logout_atomic_test.go:122` uses a one-second window.

Only 1 of 478 tests calls `t.Parallel()` (`app_item_page_fit_files_test.go:10`). Many cannot, because they swap package variables such as `hubRelayIdleInterval`, `observeHubRelay`, `hubRosterRefresh`, `credentialWriteBetween` and `deletionTargetState`.

Plan: one shared `awaitRelay(t, ch)` helper with a 10-second limit. For 722, trigger a dial and wait for it, then use the barrier from the first finding. Do not add production seams only to enable parallel tests. Net about -40.

### hub-app-threads-relay-auth-1-24: Relay test that checks a type assertion (over-testing, low)

`app_relay_test.go:3700` asserts that a fake missing a method does not satisfy `appsource.RelaySessionSource`. No hub code runs. Delete it and `baseOnlyCanonicalRelaySource`; `TestHubTurnStartPreparesCanonicalRelaySession` (`:1760`) and `TestHubLifecycleRelaySetupUsesCanonicalRelaySession` (`:1894`) exercise the canonical path. A mutation cannot apply here because the test covers no production statement; confirm with equal coverage. Net about -22.

## Healthy, leave alone

- `app_relay_read_progress_test.go`: real daemon and source; its `stall_ms=` check reads a structured log field.
- `app_relay_alias_test.go`: barrier-based and precise.
- `app_auth_wire_fixture_test.go`: the fixture corpus is checked against the hub handler.
- `app_auth_credential_rejection_test.go` apart from the items above, `app_auth_flow_expiry_test.go`, `app_relay_navigation_test.go`, and the force-stop remote, reservation and phase files.
- The matching Codex and Copilot tests for moved endpoints, lost keys and unkeyable destinations: they run different code.

## Recommended sequence

1. Fix the tests that can miss a bug: findings 1, 2, 3, 11.
2. Delete strict duplicates, with mutation proof: 4, 24, and the first items of 15 and 18.
3. Move shared helpers to helper files, moves only: 20.
4. Fold tables and adopt fixtures, one area per PR: force stop (5, 6), relay (7, 8, 10, 23), fork (9), auth (12 to 16), page fit (17, 18), prefetch (19).
5. Split the large files last: 21. Clean comments (22) in whichever PR touches the file.

Estimated total: about -3,200 lines from 26,444. That is a sum of estimates, not a measurement.

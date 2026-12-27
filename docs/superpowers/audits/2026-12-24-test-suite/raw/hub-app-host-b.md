# hub app host tests, part B (restart, provision, pipeline, attach, credentials, live SSH)

Slice `hub-app-host-b`: 31 files, 19,371 lines, 234 top-level tests, all `cmd/evener-hub/app_host_*_test.go`. Paths below drop `cmd/evener-hub/app_host_` and `_test.go` where the file is obvious.

## Method and limits

- Read-only. No test, build, race or mutation run happened. Every deletion below is a plan that needs its seeded mutation in the PR, and nothing here is a measured timing.
- Read in full: restart_recovery, pipeline, provision_run, credentials, attach, provision_plan (except lines 1-59), operation_worker_exits, operation_worker_gate_order, crash_matrix, gate_release, probe, plan_gate, running, toml_store, compatible_connect_e2e, disposable_e2e, disposable_e2e_unit, pipeline_endpoint_e2e, teardown_attempts, preserve_unowned, row_converters, environment_probe, ssh_argv.
- Read mostly: operations (last few lines clipped), reconnect (file header not read), e2e (package header not read), provision_remote (about 186-930).
- Sampled: pipeline_container_e2e (105-560 and 1290-1536), session_e2e (215-500 and 535-635), push_credentials_e2e (70-340), provision_e2e (1-420).
- `pipeline_container_e2e` 560-1290, `session_e2e` 1-215, and `provision_e2e` 420-753 (the test body) were seen only as grep output.

## Inventory

| Area | Files (lines / tests) | State |
| --- | --- | --- |
| Restart and recovery | restart_recovery (1,819 / 16) | Good scenarios, very repetitive bodies |
| Boot pipeline, legacy stash migration | pipeline (1,813 / 36), crash_matrix (519 / 1), preserve_unowned (101 / 1), toml_store (488 / 9) | Matrix and contract tests strong; pipeline has clones |
| Provisioning | provision_run (1,747 / 19), provision_plan (1,401 / 28), provision_remote (931 / 9), provision_e2e (753 / 1) | Compact and outcome based; one group runs a stub worker |
| Credentials push | credentials (1,279 / 20) | Good behaviors, one scripted switch per test |
| Attach and reconnect | attach (708 / 16), reconnect (1,085 / 9), probe (305 / 6), teardown_attempts (117 / 1) | Reconnect strong; attach has three copies of one table |
| Operations and gates | operation_worker_exits (584 / 5), operation_worker_gate_order (234 / 3), plan_gate (385 / 8), gate_release (172 / 2), operations (346 / 6), running (545 / 11) | Healthy; one 2s spin |
| Live SSH checks | pipeline_container_e2e (1,536 / 8), session_e2e (635 / 3), pipeline_endpoint_e2e (462 / 2), push_credentials_e2e (384 / 2), e2e (318 / 2), compatible_connect_e2e (156 / 1), disposable_e2e (256 / 0) | Opt-in, manual only |
| Tests of fixtures | disposable_e2e_unit (96 / 4), environment_probe (71 / 2), ssh_argv (44 / 1), row_converters (81 / 2, tests production) | See finding 16 |

Healthy, leave alone: the crash matrix, the exits tables, `preserveContract`, `settleRemnantWithPriorTimedOutAttempt`, `TestSelectStartupReconnectHostsPolicyAndDegradedMode`, the two-hub provisioning test, and the provision_plan assert helpers.

## Findings

### 1. The provisioning shutdown test runs a stub, so production interruption is untested (high, coverage-gap, -125)

`app_host_provision_run.go:237-246` has a `testOnlyProvisionWork` branch that repeats the release, interrupted and complete steps, then returns before `executeProvisionWork`. `newProvisionRunFixture` (provision_run:36, set at :78) always installs it. `TestProvisionRun_WorkerLifetime` (:516) and `TestProvisionRun_ReleasesHostGateBeforeTerminalRecord` (:620) therefore check the copy. The production interrupted writes are at `app_host_provision_run_worker.go:163` and `:190`. In the provisioning test files `StateInterrupted` is asserted once (:560, the stub path), and `ShutdownHostOperations` is called once (:559).

Plan: drive both lifetime cases through `newProvisionWorkerStoreFixture` with a scripted reply parked on a channel. Move validation and admission tests to that fixture too. Delete `testOnlyProvisionWork`, `newProvisionRunFixture`, the test at :620 (survivor :645) and `gateReleaseProbe` (:575-618; `finishOrderProbe` in gate_order:18-83 is a superset).

Proof: change `StateInterrupted` to `StateFailed` at worker.go:163. Reading says today's tests stay green; the moved test must fail. Move `s.work.release()` after the terminal write; :645 must fail.

### 2. restart_recovery repeats one journey about a dozen times (high, duplicate-helpers, -250)

The file has 14 `plan.HostPlanPlanned == nil` checks, 24 `opsWG.Wait()` calls and 11 four-field `HostRestartParams` literals. The refused-plan block (reason, diagnostic code, zero installs) is at about :453-470, :960-985 and :1072-1085. The same 20-line runner literal appears three times in :888-1000.

Plan: replace the four-value return of `newEndpointHubForHost` (:1422) with a struct holding manager, store, host and runner, plus methods `plan`, `planRefused(reason, code)`, `deploy(token)`, `restart()`. Keep each scenario's state assertions in the test. Tests stay one for one, so no coverage is removed.

### 3. The implicit-path backing-binary test overlaps the managed-launcher test (medium, duplicate-tests, -75)

`TestCrossPlatformImplicitEvenerPathBackingBinaryUsesInPlaceRestart` (:385) and `TestCrossPlatformManagedBackingBinaryBindsVerifiedLauncher` (:872) share stamps, launcher and backing paths, Plan and Deploy. The second also sets a separate PATH binary and checks target path and install directories. The first alone covers no PATH binary, a running path that differs from the backing path, and the `RemoteInstaller` strategy assertion.

Plan: one table with columns for PATH binary, running path and launcher resolution, keeping all five rows and the strategy check. This folds setup; it drops no row.

### 4. Dead lock-trace diagnostic with 104 lines of its own tests (medium, dead-code, -160)

`pipeline_endpoint_e2e` :295-347 wraps `ssh` to capture anomalies of a product command matching `lock=.../hub.lock ... identity=$(stat -Lc ... /proc/locks`. That command came from `selectedLockRemote`, which no longer exists: a grep of all Go files finds the pattern only in this file. Its history shows a9d170eca9 (2026-11-10, fdinfo proof) and a3d7b623b2 (2026-12-02, removal of process forensics). The test at :372 feeds the wrapper a frozen copy of the old command. `TestHostPipelineLockTracePreservesSkip` (:359) has one subtest that always skips.

Plan: delete :295-347, :359-462 and the call at `pipeline_container_e2e`:159. Keep `hostPipelineLockDiagnostic` (:349) only if someone still reads its failure dump. No product behavior is covered here.

### 5. A 2-second busy loop proves a mutex (medium, slow, -15)

`TestHostRunningSerializesAdmissionAndProbe` (running:431) spins on `runtime.Gosched()` until a 2s deadline at :478-491, on every run. That is up to 2 CPU seconds in a package whose budget is counted in CPU seconds.

Plan: inside the parked probe, assert `m.cfg.runningProbeMu.TryLock()` fails, and after release assert the stored epoch is still 5 before the second call's probe. Keep the ordering check and delete the spin.

Proof: remove the lock at `app_host_running.go:107`; the TryLock check must fail. Limit: moving the lock below `admitPresentedEpoch` would pass TryLock and is caught only if the second call runs while the first is parked. If that mutation matters, keep a short sleeping window in place of the spin.

### 6. Provision timeouts are package globals, so one test waits 10 real seconds (medium, slow, 0)

`TestProvisionWorker_SkillBatchTimeoutAndDropHandling` sets `provisionRPCTimeout = 10 * time.Second` (provision_run:1417) and stalls one batch until it expires. Its comment says a tighter value fails under race load, because the same value bounds the healthy batch. `TestProvisionWorker_SlowSkillUploadDoesNotTripReplyTimeout` (:1551) and the plugin fetch case (:987) swap globals too, which blocks `t.Parallel`.

Plan: move the timeouts from `app_host_provision_run_worker.go:85-102` to a provisioner field that takes the method and an attempt, so the test can give only the stalled call a short bound.

Proof: treat a timed-out batch as a dropped channel; `skill:stall-2` must stop being Added and the test must fail.

### 7. credentials_test rebuilds one scripted host per test (medium, duplicate-tests, -300)

`case appwire.MethodEvenerInstanceList` appears 16 times. Nine tests are store, switch, Push, one result: :278, :323, :358, :396, :458, :722, :787, :832, :873.

Plan: a `credentialHost{instances, available, status, set}` value that returns the handler, and one table for join, skip and action outcomes, with expected action and expected call counts. Keep separate tests for leaks (:521, :1114), one bad entry among many (:217), RPC (:964), store identity (:1028), refusals (:905, :932).

Proof, one per row family: ignore `Implicit` in the join; use an exact-case lookup; map an empty action to Added; drop the blank-value row.

### 8. Product copy used as an oracle (medium, weak-oracle, -45)

- credentials:660 repeats the full sentence from `app_host_credentials.go:217` and compares it at :692. This breaks "Copy Is Not a Test Oracle" directly.
- credentials:258 matches wording the fixture itself supplies.
- probe:239 matches "unauthenticated", again the fixture's own message.
- e2e:202 matches "is not attached" and "is not a permitted remote admin method".
- provision_plan:1393 compares `userRootErr` to a literal.

Plan: delete the test at :659 after adding its brace-led value as a row in `NeverSendsAGoogleCredentialJSON` (:521), which already checks skip, nonempty reason and no bytes on the wire. For passthrough checks use an opaque token such as `reason-7f3`. For e2e:202 the wire code already separates the two refusals. If the rule about not claiming "this is a credential" matters to clients, give the skip a typed reason.

Proof: make `credentialPushValueIsKey` accept brace-led values; :521 and :622 must fail.

### 9. Three attach tables share one body and one identical case (medium, duplicate-tests, -100)

attach:145 (2 rows), :222 (4 rows) and :359 (9 rows) run the same steps. "deadline exceeded chain" (:145) and "genuine transport timeout" (:222) use the same input, `fmt.Errorf("attach alpha: %w", context.DeadlineExceeded)`, and expect the same result.

Plan: one table of attach error to `(code, info)`, 14 rows, one duplicate removed. A small fixture for config, source registry and host registry also serves the single-case tests.

Proof: run the source's deadline mapping before the deploy sentinel check; the "deploy wrapped with deadline chain" row must fail.

### 10. Boot-compensation tests are clones over phase and document state (medium, duplicate-tests, -170)

These cover persisted-state migration, so every behavior stays; only setup folds.

- Intent already cleared: :695 (armed) and :985 (hub.toml phase).
- Document state: :1705 (absent), :1794 (zero byte), :1736 (undecodable).
- Restored host missing from the registry: :1015 rebuilds `newPipelineRemovalFixture` by hand and is close to :627, one phase apart.
- The 14-line staged-marker capture is verbatim at :1264, :1428 and :1510.
- `pipelineToken` (:312) and `mintHostToken` (crash_matrix:197) are the same `MintRequest`.

Plan: two tables, a `stageIntent(host, token)` fixture method for the repeated `[pending_store_sync]` line, a `captureStagedRemoval` helper with three callers, one mint helper.

Proof: restore on a cleared intent; treat undecodable as absent. Each must fail its named row.

### 11. A stash test cannot fail for its stated reason (medium, weak-oracle, +5)

`TestRemovePrunesTheStashWhenTheStagedWriteFails` (pipeline:1108) checks that `hubTOMLStashPath(configPath, "test-key")` is absent. Nothing in the test creates that file, and production no longer writes stashes: `.stash` appears in non-test code only at `app_host_boot.go:237` and `app_host_toml.go:594,608`, which prune and validate. The minted token is discarded with `_ = token`. The test proves only that Remove returns an error.

Plan: rename it for the refusal, and assert the host is still live, the token is still outstanding and hub.toml still lists the host, as :1634 does for a corrupt file. Drop the "leaves no stash" halves at :738, :760 and :1626.

Proof: skip compensation after a failed directory sync; the new assertions must fail.

### 12. Fake AppWire bridge loop copied three times (medium, duplicate-helpers, -45)

probe:109-157, reconnect:484-514 and restart_recovery:1714-1819 each build two pipes, a `probeFakeStdio`, a stream transport and a receive/send loop. `probeStream` and `probeFakeStdio` live in the topical file probe_test.go and are used from the other two.

Plan: `serveFakeBridge(handle func(*appwire.Request) (reply appwire.Message, drop bool)) *probeFakeStdio` in `app_host_bridge_helpers_test.go`, three real callers. `endpointRemoteRunner` also picks a `resolvePaths` entry by ranging a map with a substring match (:1612); the current keys do not collide, but matching the longest path first removes the hazard.

### 13. No shared buildinfo stamp helper (medium, missing-kit, -45, cross-cutting)

restart_recovery saves and restores `buildinfo` globals by hand 11 times (:42, :89, :213, :319, :386, :495, :602, :800, :873, :1039, :1182). Other slices have copies in deploy, ops, app_update, app_update_check_fields, app_rpc_settings_overview, deploy_flags and web tests.

Plan: `stampBuildinfo(t, sha, channel, tag)` in one hub helpers file. It restores all four fields; eight of the 11 sites here skip `ReleaseTag`.

### 14. Gate-order table reruns the exits scenarios (low, duplicate-tests, -40)

`TestOperationWorkerReleasesHostGateBeforeTerminalRecord` (gate_order:87) builds five scenarios with the same `deployExitHub` and `restartExitHub` builders the exits tables use.

Plan: install `finishOrderProbe` in `checkExit` (operation_worker_exits:187ff) so every exit row checks the order, then delete the five-row test. Keep :144 and :182. The exits rows also pin a progress-line count (:52, checked at :212), so adding one progress message edits many rows; replace the count with the terminal line's presence where it carries meaning.

Proof: write the terminal record before the gate release; the exits rows must fail.

### 15. Fixed windows and off-goroutine Fatalf (low, flaky-risk, -5)

- 5s literals where `testwait.Budget(t)` belongs: provision_plan:1061 and :1075, gate_release:154 and :168, provision_remote:365.
- Wall-clock ceiling: probe `TimesOut`, elapsed over 5s, after the typed timeout check already passed.
- credentials:1265 waits 300ms to prove no broadcast. Send a second landed write and assert its notification is the next auth update. That test (:1224) covers the auth method and belongs with the auth tests.
- `t.Fatalf` runs on the scripted server goroutine in credentials :143, :147, :238, :740, :1134 and :1142. Use `t.Errorf`, as `decodeWorkerParams` in provision_run does.

### 16. Tests whose subject is a test script's text (low, over-testing, -75)

Delete: `TestHostPipelineContainerGate` (pipeline_container_e2e:1304), `TestHostPipelineSSHConfigPinsTheRedirect` (:1341), `TestHostPipelineBindFreePortScriptGatesOnItsTools` (:1502), `TestHostHubHealthProbeIsBounded` (disposable_e2e_unit:38). They match substrings of skip messages, config text and shell text that lives in the same package.

Keep the ones that protect a real host or check logic: the credential-path mirror against `cmdutil.CredentialsPath`, the config-override unset check, the guard hook, port parsing and picking, the ssh shim execution test, `TestSessionStopTarget`, `TestSessionModelProvenance`.

### 17. Live SSH checks run nowhere automatically (medium, never-runs, 0)

`EVENER_SSH_E2E` appears in no Makefile, script or workflow; only tests and docs name it. The live files here total 3,747 lines. The two container checks need Docker and no outside host.

Question for Jesse: should the container pipeline check run on a schedule? If yes, one opt-in lane with `EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1 EVENER_SSH_E2E_CONTAINER=1`. If no, keep it manual and cut its six endpoint cases to the ones a person would run. The lock trace in finding 4 went stale unnoticed under the manual arrangement.

### 18. Leftovers of the removed settings-UI check (low, docs, -45)

`app_host_settings_ui_e2e_test.go` was deleted in 42fa43f55f. `disposable_e2e`:3-14 still describes it, and `docs/developing-evener/testing.md`:425 and :428 still say "Push and UI". The per-target build cache (`disposable_e2e`:28-95) exists so two checks share a build; `stageHostTargetBinary` now has one caller, push.

Plan: fix the header and the doc, and have push call `buildHostTargetBinary` directly.

### 19. Provision and plan helpers sit in topical files; small repeats (low, organization, -75)

- `dialProvisionBridge`, `provisionTestConfig`, `writeRelFile`, `writeUserFileSet` live in provision_remote and `assertNoSecrets` is shared across three provision files. `writeRelFile` is also used by `app_session_delete_test.go`. Move them to `app_host_provision_helpers_test.go`.
- The "temp dir, write hub.toml from one planTestHost" stanza appears 8 times in plan_gate and 7 in ops tests. Let `planTestManager` write it when given no path, or add one helper.
- toml_store: `LeavesNoTempFile` repeats the Add-and-decode of `RewriteWritesBanner` (fold the directory check in), and the hand-edit append block appears three times.
- running: four forced-unhealthy subtests are one table.

Proof for the toml_store fold: skip the temp-file rename cleanup; the folded test must fail.

## Recommended sequence

1. Finding 1 first: it closes a real gap and removes a production seam.
2. Deletions with no product coverage: 4, 16, 18.
3. Weak oracles and waits: 8, 11, 5, 6, 15.
4. Shared helpers: 13, 12, 19.
5. Folds on top of them: 2 with 3, then 7, 9, 10, 14.
6. Finding 17 needs Jesse's answer and blocks nothing.

Estimated total: about 1,565 lines out of 19,371.

# Test audit slice: hub-internal-rest

Scope: 117 files, 42,979 lines, under `cmd/evener-hub/internal/`: sshconn, hostops, hostprovision, fspaths, hostlock, hostreg, hubedge, hubtestenv, htmlviewer, hubtest, httpsec, testperm. Paths below are relative to `cmd/evener-hub/internal/`. No tests, builds or benchmarks were run. Net line changes are estimates. Vacuity claims below come from tracing test input through production code; each needs a seeded mutation at PR time.

## Health

Sequencing and concurrency tests are strong: named park hooks, real goroutines, few real sleeps. Two groups look strong and are not. The sshconn fake remote host still models lsof, systemd, launchd and `/api/health`, which production no longer uses, so several "no restart" and "no bootstrap" checks cannot fail. In hostops, the quarantine refusal tables seed incomplete artifact sets, so most rows are refused for a second reason and would pass with the check under test deleted. Separately, 76 behavior checks (hub auth, path containment, locks) are reachable only through fuzz targets, which `make test` filters out. The rest is bulk: cloned runners, cloned setup and files named after review rounds.

### What was read

- **Read in full or nearly so:** sshconn fakes, manager (from line 150), deploy_test, deploy_help, deploy_refusal_evidence, deploy_dirty_controller, gate_test 260-689, most of operations_recovery, startup_reconnect, attach_under_gate to about 660; hostops quarantine_intent_arms, quarantine_custody_records, custody_arms, retention_load_arms, ops_test, ops_guard_arms (most); hostlock hostlock_test; httpsec; hubtest; testperm.
- **Sampled in large ranges:** sshconn remove_host 60-690, update_host 161-225, installer_defaults, installer_embedded, deploy_byte_count, deploy_own_executable, deploy_resolved_target, compatible_bootstrap, compatible_connect; hostops store_test, token_test, quarantine_test, quarantine_artifacts, quarantine_evidence_epoch, quarantine_fault_ladder, probeepoch, store_fuzz, retention_test; hostprovision_test; hostreg_test, incarnation_test; hubedge auth_token_test; fspaths app_paths_test; hostlock wait_unix_test; htmlviewer viewer_test.
- **Function index or grep only:** sshconn version, preflight, endpoint, entry_binding_recovery, under_gate_teardown, ensure_channel_tip, hostkey_accept_new, runner, path_consumer, snapshot_pin, shared_transport, ssh_argv, session_tools_peer, config_file_identity, restart_contract_recovery, deploy_contract_recovery, deploy_supersession and the smaller files; hostops operations, reconcile, relocation, intent, boundary, boot, sequence, provision_record, hostrecords, retention_operations; hostprovision subset, launch_merge, unix, fuzz; hostreg update; hostlock query_* and storage_*.

## Inventory

| Package | Files | Test lines | Tests | Fuzz | t.Parallel | Production lines |
|---|---:|---:|---:|---:|---:|---:|
| sshconn | 46 | 21,171 | 387 | 2 | 21 | 7,877 |
| hostops | 34 | 14,184 | 281 | 1 | 50 | 9,476 |
| hostprovision | 5 | 2,113 | 28 | 2 | 2 | 1,913 |
| fspaths | 6 | 1,535 | 4 | 4 | 0 | 401 |
| hostlock | 12 | 1,171 | 19 | 2 | 8 | 399 |
| hostreg | 3 | 1,132 | 35 | 0 | 0 | 898 |
| hubedge | 3 | 751 | 3 | 3 | 0 | 307 |
| hubtestenv, htmlviewer, hubtest, httpsec, testperm | 8 | 922 | | | | |

Line and test counts are raw greps over the slice list. The Tests column counts `func Test` text matches, so hubedge and fspaths, whose cases are `check*` functions, look nearly empty.

Largest files: sshconn manager_test 4,077, deploy_test 2,053, operations_recovery 1,087, attach_under_gate 948, remove_host 901.

## Findings

### High

**hub-internal-rest-1. Most quarantine refusal rows pass with their check deleted** (weak-oracle, net about -60)

`hostops/quarantine_intent_arms_test.go:27` (`runRefusalRows`) seeds one artifact in an empty directory and asserts only `errors.Is(err, tc.wantErr)`.

- Custody table (264-545): 24 rows. No row seeds an aside or an intent. `quarantine.go:433` refuses any custody that has neither when no store loads, wrapping `ErrStoreCorrupt` and `ErrQuarantineIncomplete`. A fully valid custody seeded this way is therefore refused with the same sentinel. 23 of 24 rows want one of those two; only the mode row (288) is distinguishable.
- Intent table (63-207): rows seed the intent without its custody file. `readCustodyFile` then fails its stat and is wrapped in `ErrStoreCorrupt`, the sentinel the rows want. The rows at 100, 110, 120, 130, 140, 150, 160, 170, 182 and 194 pass with the matching check in `quarantine.go:810-843` removed.
- Aside rows at 558 and 567 have the same flaw: the missing custody refuses first.
- `quarantine_artifacts_test.go:244` (symlinked intent whose target is `{}`) and `:366` (mismatched binding naming a custody file that does not exist) check only `err == nil`, and the same fallbacks refuse them.
- The epoch sidecar table (212) is sound: with a check removed the store opens.

`quarantine_custody_records_test.go:245` already shows the right shape. It seeds a complete set "so only the intent's trailing data can refuse the boot".

Plan: seed a complete valid set (custody, aside, and intent where relevant) in `runRefusalRows` before each row bends one part. Add a control row per table that opens successfully. Then fold in the now-equal tests: `TestQuarantineRefusesArtifactsWithTrailingData` (custody_records 245), `TestQuarantineRefusesIncoherentCustodyMetadata` (evidence_epoch 331), the empty and zero sidecar subtests (evidence_epoch 125, 138; add an `{}` row) and `TestQuarantineFailsStartupWhenTheCustodyFileIsMalformed` (quarantine_test 775). Proof: delete each `case` in `readQuarantineIntent` and each check in `assembleCustody`; the named row must fail.

**hub-internal-rest-2. sshconn's fake host models commands production never runs, so "no restart" checks cannot fail** (weak-oracle, net about -350)

A grep of non-test sshconn files for `lsof|systemctl|launchctl|/api/health|/proc/` finds one hit, a comment at `sshconn/manager.go:474`. The real restart is `nohup` (`opRelaunch`). `fakes_test.go:243-340` still defines and classifies the old operations, and `fakes_test.go:500-540` parses scripted health JSON back into an endpoint fixture.

Vacuous assertions:

| Site | Why it cannot fail |
|---|---|
| `deploy_test.go:1942`, `:1964` | counts `opSystemdRestart` only |
| `deploy_test.go:1907` | named "AgainstRunningHub", but sets `ep.stopped = true` |
| `gate_test.go:649` | looks for `systemctl restart`, never `nohup` |
| `deploy_dirty_controller_test.go:87` | same string check |
| `version_test.go:152` | the listed operations are all dead ones |
| `operations_recovery_test.go:530`, `:559` | dead entries in the forbidden list |
| `deploy_test.go:1394` | scripts a listener pid and argv production never asks for |
| `installer_embedded_test.go:171` | premise is a host without `lsof`, which nothing calls |

Plan: point the vacuous checks at `opRelaunch` first and prove each with a mutation that issues a relaunch. Then delete the dead operations, `noListenerMarker` and `listenerPresentMarker`, and the `health` callback of `deployRunnerForFixture`; take the running version and state from the endpoint fixture directly.

**hub-internal-rest-3. Nothing proves `AttachUnderGate(explicit=false)` leaves a stopped hub alone** (coverage-gap, net about +15)

`TestAttachUnderGateExplicitControlsTheBootstrap` (`attach_under_gate_test.go:512`) sets `opHealth: nil` to mean "nothing answers". Health is never probed and `cannedRun` reports the endpoint as running, so the branch `if a.explicit && !a.runningKnown && !a.restart` (`ensure.go:909`) is unreachable. Passing `true` in production would not fail the test. The nearest test, `compatible_bootstrap_test.go:109`, calls `ensureOnce` directly. Plan: use a stopped endpoint, run both values, expect zero relaunches for false and one for true. Proof: hardcode `explicit` to true in `AttachUnderGate`.

**hub-internal-rest-4. 76 behavior checks are hidden from `make test` inside fuzz targets** (never-runs, cross-cutting, net about -130)

`hubedge` has 31 `check*` functions, `fspaths` 40, `hostlock` 5. Each runs only as an index in a selector table: `hubedge/behavior_program_fuzz_test.go:8`, `fspaths/behavior_program_fuzz_test.go:8`, `fspaths/app_paths_program_fuzz_test.go:5`, `hostlock/behavior_program_fuzz_test.go:8`. The gate runs `-run '^(Test|Example)'` (`scripts/lib/gate-surface-lib.sh:26`), so `make test` never executes them; `make fuzz` and its CI job do. Breaking cookie auth, bearer auth or symlink-escape refusal leaves `make test` green. A failure names `seed#12`, not the check. The fuzz input only picks an index, so searching finds nothing new. `testing.md:1498` and `coverage.md:17` spend paragraphs on the resulting trap and on the misleading coverage numbers.

Plan: rename each `check*` to `Test*`, delete the four selector targets, drop their rows from `scripts/fuzz/fuzz-targets.txt` (459, 460, 462, 467), and shorten both docs. Keep the real fuzz targets (`FuzzAuthGuard`, `FuzzHandleAuth`, `FuzzResolveInRoot`, `FuzzSanitizeDirPrefix`, `FuzzAcquireLock`). `internal/launchconfig` has the same shape with 98 checks and belongs in the same change. This moves coverage from the fuzz track to the test track.

### Medium

**hub-internal-rest-5. manager_test.go repeats whole tests** (duplicate-tests, net about -330)

| Remove or fold | Survivor |
|---|---|
| `TestEnsureUnfilteredOlderProtocolReachesDeployPath` (468-526) | `TestEnsureProtocolMismatchReachesTheDeployPath` (411-464); same two subtests, the on-disk version string differs |
| `TestEnsureReplacesLinkLostChannel` (231) | `TestEnsureClosesEveryChannelItReplaces` (264) |
| `TestCloseWaitsForSupervisors` (2989) | `TestCloseCanceledBackoffSupervisorEmitsNoDisconnected` (2419); add a row whose sleep returns nil |
| `TestAttemptIsCappedEvenWithCallerDeadline` (1925) | `TestInitialPreflightIsBounded` (1368) as a two-row table |
| `TestIsTerminalClassifiesManagerClosed` (1957) | the table in `operations_recovery_test.go:319` |
| three `*IfAttached` clones (3424, 3478, 3529) | one table over the three accessors |

All three accessors have production callers (`hub_startup.go:849`, `app_host_config.go:463`, `app_host_manage.go:219`), so the methods stay.

**hub-internal-rest-6. Auth classification is written out as seven tests** (duplicate-tests, net about -200)

`manager_test.go:1168`, `:2743` and `:2809` are about 60 lines each and differ in which step returns the auth marker (preflight, attach, failed start). `:651`, `:1344`, `:2488` and `:2943` cover the "not an auth failure" side. Plan: one three-row reconnect table and one classification table. Proof: drop the marker check in each of the three steps in turn.

**hub-internal-rest-7. Identity-swap race tests are copied per swap kind** (duplicate-tests, net about -190)

`remove_host_test.go:251`, `:300`, `:380` and `update_host_test.go:161` share one park-at-the-gate body. `remove_host_test.go:451`, `:508` and `:567` share one park-in-Start body. Plan: two tables whose rows are the swap (remove, re-add changed, re-add identical, update). Keep `:615`, the reconnect path, separate. The identical re-add row must survive in both tables: it alone catches dropping the generation compare.

**hub-internal-rest-8. Supervisor and event scaffolding is hand-rolled beside an existing kit** (missing-kit, net about -450)

`startup_reconnect_test.go:47` (`startupEventLog`) and `:113` (`startupSleepRecorder`) already record events and park the backoff sleep. `manager_test.go` rebuilds the parked sleep at 1034, 2070, 2162, 2287, 2419, 2989 and 3043, and the switchable protocol-mismatch runner at 1812, 2070, 2162 and 2287. Event slices are hand-rolled at 1235, 1594, 2021 and 3683, at `attach_under_gate_test.go:108`, `:279`, `:464`, `:548`, and `ensure_publish_evidence_test.go:24`. The package has 65 `case <-time.After(` waits and 19 uses of `testwait`. `jitter:` is set by hand 27 times in manager_test. Plan: move both types to a helpers file, default the jitter in `newTestManager`, adopt file by file. No new abstraction.

**hub-internal-rest-9. The push-deploy host is re-faked for almost every deploy test** (duplicate-helpers, net about -450)

Runners answering install-dir probe, path resolve and binary install are cloned at `deploy_test.go:57, 581, 618, 665, 902, 1020, 1441, 1481, 1525, 1595`, `deploy_own_executable_test.go:78, 371, 420` and `operations_recovery_test.go:476`. There are 22 `io.ReadAll(stdin)` push fakes in 7 files. `gate_test.go:321` and `:492` are two copies of a 70-line harness that differ by kind. Plan: one `pushHost` fake recording bytes, argv and target, built on `cannedRun`; a table for target resolution; one gate harness taking the kind.

**hub-internal-rest-10. Wrong-artifact and fresh-host scenarios are each tested about five times** (duplicate-tests, net about -300)

- Wrong artifact ends in `ErrDeployUnstamped`: `deploy_test.go:1763` (two subtests; the "running host" one also sets the hub stopped, so it repeats the other), `deploy_test.go:1907`, `deploy_help_test.go:143`, `gate_test.go:471`, `deploy_own_executable_test.go:530`. Survivors: one table (stopped, really running, own executable), the `reconnectOnce` stand-down assertion, and the gate record-state test.
- Fresh host resolves its target: `deploy_test.go:1481`, `deploy_resolved_target_test.go:26`, `:65`, `deploy_byte_count_test.go:150`, `installer_embedded_test.go:171`. Survivors: `deploy_test.go:1481` and `deploy_byte_count_test.go:150`, which also counts builds across two attempts.

Proof: remove the post-deploy identity check, then the resolved-target write.

**hub-internal-rest-11. Build-source and dirty-tree refusals repeat across five files** (duplicate-tests, net about -200)

Build source: `deploy_test.go:837`, `deploy_help_test.go:18`, `deploy_refusal_evidence_test.go:17`. Web build: `deploy_test.go:974`, `:1092`, `deploy_refusal_evidence_test.go:58`. Dirty controller: `deploy_test.go:1660`, `deploy_own_executable_test.go:33`, `:51`, `:345`, `deploy_dirty_controller_test.go:19`. The git checkout fixture is written four times: `deploy_test.go:1122`, `:1169`, `:1242`, `deploy_resolved_target_test.go:211`. Plan: one `gitCheckout(t)` helper and one table per refusal.

**hub-internal-rest-12. The installer command is string-checked in two packages** (duplicate-tests, net about -110)

`deploy_test.go:385`, `deploy_byte_count_test.go:73`, `installer_defaults_test.go:26` and `:69` check text produced by `remoteinstall.Command`, as do two tests in `internal/remoteinstall/remoteinstall_test.go`. `installer_embedded_test.go:27` repeats that package's `TestEmbeddedScriptMatchesReviewedInstallers`. Plan: in remoteinstall, run the command under `sh` with a short and a full stream and with a hostile inherited `PREFIX`; delete the sshconn copies. Keep `TestInstallerFallbackStreamsTheEmbeddedScript`, which proves the wiring. Proof: drop the byte-count check from `Command`.

**hub-internal-rest-13. Refusals are identified by their English text** (weak-oracle, net about -20)

58 lines match `err.Error()` with `strings.Contains`: sshconn 45, hostops 5, hostlock 4, hubedge 4. `testing.md` bans this. Examples: `gate_test.go:645`, `deploy_test.go:1985`, `hostlock/hostlock_test.go:52, 88, 106`, `hubedge/auth_token_test.go:417, 441, 458`, `hostops/retention_test.go:858, 874`. `deploy_help_test.go:87` and `:193` exist only to pin default prose. hostlock can use `syscall.EWOULDBLOCK` (as `wait_unix_test.go:62` does) and `*fs.PathError`; hubedge can use `*fs.PathError`. The no-recorder and build-source refusals have no sentinel and need one. Checks for an injected help string, a path or a record id are fine and stay.

**hub-internal-rest-14. Quarantine crash tests repeat setup and are split over nine files** (duplicate-helpers, net about -220)

`quarantine_test.go:426, 521, 586, 628` and `:775` repeat the same 18 lines: in-memory filesystem, mkdir, write, chmod, `forgetStore`, crash fault. The three-line `forgetStore` check appears 41 times, though `reopenFresh` (`store_test.go:59`) wraps it. `quarantineArtifact` and `fsQuarantineArtifact` (`quarantine_test.go:48, 67`) differ only in filesystem, and line 775 inlines a third copy. Second-quarantine lineage is tested in `custody_arms_test.go:263, 300` and `quarantine_evidence_epoch_test.go:375`. Plan: `crashedQuarantine(t, faults)`; one artifact finder over `afero.Fs`; keep the evidence_epoch pair, which also checks the kept record.

**hub-internal-rest-15. Operation refusals are written longhand and twice** (duplicate-tests, net about -220)

- `ops_test.go:265, 294, 324, 351, 604, 627` are the same consume call with one condition bent. Make a table with one shared "token and records untouched" check, which three of the six lack in part.
- `store_test.go:430` and `ops_guard_arms_test.go:114` test the same `Create` validation. Keep the first, which also checks nothing was written, and add the boot-id row.
- `ops_test.go:548` duplicates the terminal-only subtest at `ops_guard_arms_test.go:256`.
- `ops_guard_arms_test.go:155` is contained in `ops_test.go:445`.

**hub-internal-rest-16. Build identity is swapped through package globals by hand** (missing-kit, cross-cutting, net about -80)

About 30 save-set-restore blocks on `buildinfo` variables across 13 sshconn files, for example `installer_embedded_test.go:50`, plus copies in cmd/evener-hub. This is one reason only 21 of 387 matches in sshconn are parallel. Plan: one helper that sets the fields and registers the restore. Passing build identity through `Options` would allow parallel tests, but that is a production change to discuss separately.

**hub-internal-rest-17. File names record review history, not topics** (organization, net 0)

`manager_test.go` holds 78 tests and the helpers 35 other files use (`newTestManager`, `waitForEvent`, `gateHook`). Deploy behavior is spread over 12 `deploy*` and `installer_*` files. hostops has four `_arms` files and ten `quarantine*` files (one is both). Plan, after the deletions: helpers into `helpers_test.go`; manager split into ensure, supervisor, close and classification; deploy into source, push, installer and identity; hostops arms merged into the topic they test. Prove with `scripts/ops/test-inventory.sh`.

**hub-internal-rest-22. The HTML viewer's browser policy test runs in no gate** (never-runs, net about +10)

`htmlviewer/viewer_test.go:175` checks the network allowlist and frame sizing against real browsers, using 23 sample apps. It skips unless `EVENER_HTML_VIEWER_BROWSER_TESTS=1`. A repo-wide grep finds that variable only in this test, `docs/product/html-viewer.md:25` and two old plans; no Makefile, script or workflow sets it. The header text has a unit test (`viewer_test.go:27`); browser enforcement and frame sizing do not. Plan: run it from the existing browser lane (`make test-web-browser`), which already installs Chromium. That lane has no Firefox or WebKit, so the script needs a Chromium-only mode or the extra engines. Proof: break the resize handling in the served viewer page.

### Low

**hub-internal-rest-18. `SameRegistrationAndPresence` has no production caller** (dead-code, net about -38)

A repo-wide grep finds only `hostreg/hostreg.go:737` and its test, `hostreg/incarnation_test.go:502`. Delete both. Move the last assertion (presence epoch is ignored by `SameRegistration`) into `incarnation_test.go:370`.

**hub-internal-rest-19. `currentFixtureDates` changes almost nothing and its comment is wrong** (other, net about -12)

`hostops/store_test.go:457` says raw fixtures dated 2026-09-26 age out when the store opens. Compaction runs only on commit (`store.go:599`), and most dated fixtures never use the helper. Two of its three callers (`retired_keys_test.go:41`, `store_fuzz_test.go:255`) pass 2099 dates, which it does not touch. The third (`store_fuzz_test.go:118`) rewrites fuzz input with today's date, so a saved crasher holding that date replays differently each day. Plan: date the one affected seed (`store_fuzz_test.go:73`) 2099 and delete the helper.

**hub-internal-rest-20. Comments carry review rounds and spec sections** (docs, net about -60)

84 comment lines match rounds, findings, reviewers or ticket codes (sshconn 35, hostops 29, hostreg 16, hubedge 2, hostlock 2). 126 lines across 21 hostops test files contain a section sign. AGENTS.md puts both in commit messages. Examples: `quarantine_custody_records_test.go:68`, `quarantine_evidence_epoch_test.go:329`, `hostreg/hostreg_test.go:404`. Fix while editing each file, not as a sweep.

**hub-internal-rest-21. Current protocol version is hardcoded in sshconn fixtures** (flaky-risk, net 0)

40 lines spell `evener-appwire-v7` instead of using `appwire.ProtocolVersion`, for example `deploy_test.go:1916`. `launchCheckJSON` (`deploy_own_executable_test.go:575`) explains why: a bump makes these fixtures look like old hosts. Its sibling `launchContract` (`compatible_connect_test.go:468`) already exists. Old-version literals such as v5 are intended and stay.

## Checked and left alone

- `Records`, `Tombstones`, `RemovedHosts`, `CompactSeq`, `ProbeEpoch`, `GuardEpoch` and `Path` on the hostops store have no production call site by grep, but both hostops and cmd/evener-hub tests read state through them. Removing them would push tests to private fields.
- hostprovision tests assert outcomes and disk state, and its digest tables cover distinct secrets. No finding.
- `httpsec/httpsec_test.go` pins the exact policy string. That is a security contract, not copy.
- No product defect was confirmed.

## Recommended sequence

1. Repair oracles, with a mutation proof for each: findings 1, 2 (assertions only) and 3.
2. Move the hidden checks into the default gate: finding 4, with launchconfig; also 22.
3. Delete the dead fixture (rest of 2) and the exact duplicates: 5, 6, 7, 10, 15, 18.
4. Consolidate helpers: 8, 9, 14, 16, then 11 and 12.
5. Replace text matching: 13. Clean up 19, 20 and 21 along the way.
6. Split and rename files last: 17.

Estimated total: about 3,400 lines removed.

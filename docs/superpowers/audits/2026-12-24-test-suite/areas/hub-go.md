# Area report: hub-go

Scope: `cmd/evener-hub` and its `internal/` packages, read at e07fce9ff7. This merges twelve slice reports (256 findings, of which one was refuted and 255 are kept). It was built from source reading and the verified findings. No test, build or mutation was run, so every line saving is an estimate and every proof below still has to be run in its PR.

Finding ids drop the `hub-` prefix (`app-rpc-9` is `hub-app-rpc-9`). In file lists, `i/` means `cmd/evener-hub/internal/`, bare names are in `cmd/evener-hub/`, names with another directory are repo-root paths, and the `_test.go` suffix is dropped.

## Health

**The behavior coverage is good. The bulk and a few dishonest oracles are the problem.** Most tests drive a real hub over WebSocket with real stores and files, and check wire codes, call counts and disk state. No slice confirmed a product defect.

| | Test files | Test lines | Production lines |
| --- | ---: | ---: | ---: |
| `cmd/evener-hub` root | 684 | 277,194 | 84,684 |
| `cmd/evener-hub/internal/*` | 310 | 109,136 | 52,487 |
| Total | 994 | 386,330 | 137,171 |

- **Net plan:** -27,389 lines after removing double counts, about 7% of the area's test lines. The slices sum to -27,969. Leaving out 360 speculative lines for `t.Parallel` and 940 lines of double counting gives the plan figure.
- **Trust:** four groups of tests pass with the behavior they name removed (steps 1 to 4). about 372 checks never run in `make test` (steps 7 and 8).
- **Speed:** the hub root is budgeted at 514 CPU seconds, by far the largest row in the area; `sshconn` is next at 53. Known fixed waits are a 10 s reply timeout, 2 s spins or sleeps in six or so tests, and over 3 s of idle waiting in appsource.
- **Coverage tracking:** the hidden scenarios are missing from the test-track number, so `hubcore` and `appsource` read lower than they are. Steps 7 and 8 fix that without writing a test.

## High-severity items, checked in the code

| Item | What the code shows |
| --- | --- |
| app-threads-relay-auth-1-1 | `publishDelivery` broadcasts, then acknowledges (`app_relay_fanout.go:245`). The tests at `app_relay_test.go:311`, `:412`, `:417`, `:3349` and `:3572` do a non-blocking read of the client right after the acknowledgement, so a leaked frame still on the socket is missed. `:3366` compares only the method, so a late stale delta passes as the live one. |
| app-threads-relay-auth-1-2 | `app_auth_test.go:1429` stores `openai-codex`; `:1438` reads back `openai`. `app_auth.go:690` could stop clearing the key and nothing would fail. This is a security-relevant path. |
| app-host-b-1 | `runProvisionWork` returns through `testOnlyProvisionWork` (`app_host_provision_run.go:237`) before `executeProvisionWork`. The only provisioning assertion of `StateInterrupted` in the default suite (`app_host_provision_run_test.go:560`) uses that stub, so `finish()` at `app_host_provision_run_worker.go:163` is untested on shutdown. |
| internal-rest-1 | `runRefusalRows` seeds one artifact and checks only a sentinel. A valid custody file with no aside and no intent is already refused with `ErrQuarantineIncomplete` (`quarantine.go:433`), so most of the 24 custody rows pass with their check deleted. The bidirectional test at `quarantine_custody_records_test.go:71` calls `readCustodyFile` directly and is the pattern to copy. |
| internal-hubcore-appsource-1-1 and 2-1 | One defect reported twice. `GATE_TEST_RUN='^(Test\|Example)'` skips both wrappers. `fuzzScenarioUpdateMetaConcurrentWithRebuildIsRaceFree` says the race detector is its only failure mode, and `make fuzz` has no `-race`, so nothing checks it. |

**Downgraded:** root-rest-2-2 (project-delete fixture, 20 copies) goes from high to medium. The repetition is real, but the assertions are sound and it hides nothing; the same kind of finding is medium in every other slice.

## Findings by root cause

### 1. Some tests cannot fail for the reason they name (high, 22 findings)

The check runs before the bug could show, reads the wrong key, runs a stub in place of the worker, or is masked by a second refusal with the same sentinel.

Members: app-threads-relay-auth-1-1, app-threads-relay-auth-1-2, app-host-b-1, internal-rest-1, internal-rest-2, internal-rest-3, app-host-a-1, app-host-a-3, app-host-a-4, app-host-b-11, root-rest-2-5, root-rest-3-5, root-rest-3-20, root-rest-3-24, app-rpc-9, app-rpc-18, internal-hubcore-appsource-1-4, internal-hubcore-appsource-1-15, internal-hubcore-appsource-2-2, internal-hubcore-appsource-2-5, internal-hubcore-appsource-2-15, root-rest-1-6

### 2. Ordinary checks run only as an index into a fuzz target, or nowhere (high, 7 findings)

309 hubcore and appsource scenarios (13 of them also run through thin `Test` wrappers) plus 76 hubedge, fspaths and hostlock checks sit behind `Fuzz` functions that `make test` and the race lanes skip. CI replays them in the required `make fuzz` job, without `-race`.

Members: internal-hubcore-appsource-1-1, internal-hubcore-appsource-2-1, internal-rest-4, app-rpc-15, app-host-b-17, root-rest-3-23, internal-rest-22

### 3. Fuzz targets that do not fuzz (medium, 4 findings)

They ignore the input or use it as a scenario number, and several discard results.

Members: root-rest-1-2, root-rest-3-6, root-rest-3-7, root-rest-3-8

### 4. Coverage-wave files repeat the behavior files (medium, 14 findings)

Files named `_gaps`, `_coverage`, `_covtest` or `coverage_completion` pin single statements that behavior tests already reach.

Members: root-rest-2-4, root-rest-3-3, root-rest-3-4, root-rest-3-9, app-threads-relay-auth-1-3, app-threads-relay-auth-1-24, app-threads-relay-auth-2-18, app-rest-20, app-rpc-20, internal-hubcore-appsource-1-2, internal-hubcore-appsource-1-3, internal-hubcore-appsource-1-5, internal-hubcore-appsource-1-14, internal-hubcore-appsource-1-18

### 5. Tests whose subject is test code, or dead code (medium, 16 findings)

Cleanup scripts, lock-trace wrappers, harness parsers and unused seams have their own suites.

Members: app-host-b-4, app-host-b-16, app-host-b-18, app-host-a-19, app-host-a-20, root-rest-1-7, root-rest-2-1, root-rest-2-10, app-rpc-11, root-rest-3-19, app-rest-9, app-rest-21, internal-hubcore-appsource-2-16, internal-hubcore-appsource-2-18, internal-rest-18, internal-rest-19

### 6. Setup is copied beside a kit that already exists (medium, 74 findings)

This is the largest cost. Helpers sit in topical files, so the next author does not find them and pastes the setup again.

Members: app-threads-relay-auth-1-6, app-threads-relay-auth-1-7, app-threads-relay-auth-1-8, app-threads-relay-auth-1-12, app-threads-relay-auth-1-13, app-threads-relay-auth-1-17, app-threads-relay-auth-1-19, app-threads-relay-auth-1-20, app-threads-relay-auth-2-1, app-threads-relay-auth-2-4, app-threads-relay-auth-2-5, app-threads-relay-auth-2-9, app-threads-relay-auth-2-12, app-threads-relay-auth-2-13, app-threads-relay-auth-2-14, app-threads-relay-auth-2-15, app-threads-relay-auth-2-21, root-rest-1-3, root-rest-1-8, root-rest-1-9, root-rest-1-10, root-rest-1-11, root-rest-1-12, root-rest-1-14, root-rest-1-15, root-rest-1-16, root-rest-2-2, root-rest-2-7, root-rest-2-11, root-rest-2-12, root-rest-2-13, root-rest-3-1, root-rest-3-10, root-rest-3-12, root-rest-3-13, root-rest-3-14, root-rest-3-17, root-rest-3-18, app-rpc-1, app-rpc-3, app-rpc-5, app-rpc-7, app-rpc-16, app-rpc-17, app-rest-6, app-rest-8, app-rest-11, app-rest-13, app-rest-18, app-host-a-5, app-host-a-6, app-host-a-7, app-host-a-8, app-host-a-12, app-host-a-13, app-host-a-23, app-host-b-2, app-host-b-12, app-host-b-13, app-host-b-19, internal-hubcore-appsource-1-6, internal-hubcore-appsource-1-7, internal-hubcore-appsource-1-8, internal-hubcore-appsource-1-9, internal-hubcore-appsource-1-19, internal-hubcore-appsource-2-3, internal-hubcore-appsource-2-10, internal-hubcore-appsource-2-11, internal-hubcore-appsource-2-12, internal-rest-8, internal-rest-9, internal-rest-14, internal-rest-16, internal-rest-21

### 7. One behavior is tested several times, or one table is written as many functions (medium, 65 findings)

Real duplicates have a named survivor. The rest are folds that keep every row.

Members: app-threads-relay-auth-1-4, app-threads-relay-auth-1-5, app-threads-relay-auth-1-9, app-threads-relay-auth-1-10, app-threads-relay-auth-1-15, app-threads-relay-auth-1-16, app-threads-relay-auth-1-18, app-threads-relay-auth-2-2, app-threads-relay-auth-2-6, app-threads-relay-auth-2-7, app-threads-relay-auth-2-8, app-threads-relay-auth-2-11, app-threads-relay-auth-2-19, app-threads-relay-auth-2-20, root-rest-1-4, root-rest-1-17, root-rest-2-3, root-rest-2-6, root-rest-2-8, root-rest-2-16, root-rest-2-17, root-rest-2-18, root-rest-3-2, root-rest-3-15, root-rest-3-16, root-rest-3-21, app-rpc-4, app-rpc-6, app-rpc-8, app-rpc-12, app-rpc-13, app-rpc-14, app-rest-1, app-rest-3, app-rest-7, app-rest-10, app-rest-12, app-rest-17, app-host-a-9, app-host-a-10, app-host-a-11, app-host-a-14, app-host-a-15, app-host-b-3, app-host-b-7, app-host-b-9, app-host-b-10, app-host-b-14, internal-hubcore-appsource-1-10, internal-hubcore-appsource-1-11, internal-hubcore-appsource-1-12, internal-hubcore-appsource-1-16, internal-hubcore-appsource-1-17, internal-hubcore-appsource-2-4, internal-hubcore-appsource-2-6, internal-hubcore-appsource-2-7, internal-hubcore-appsource-2-8, internal-hubcore-appsource-2-9, internal-rest-5, internal-rest-6, internal-rest-7, internal-rest-10, internal-rest-11, internal-rest-12, internal-rest-15

### 8. Human-readable text is the oracle (medium, 13 findings)

Error prose, help text and log lines stand in for codes, sentinels and effects.

Members: app-host-a-17, app-host-b-8, app-rest-14, app-threads-relay-auth-1-11, app-threads-relay-auth-2-3, app-threads-relay-auth-2-22, root-rest-1-5, root-rest-1-13, root-rest-2-14, app-rpc-19, internal-hubcore-appsource-1-21, internal-hubcore-appsource-2-13, internal-rest-13

### 9. Real time stands in for a signal (medium, 18 findings)

Fixed windows, CPU spins and one- or two-second guards. Several 2 s to 10 s waits run on every pass.

Members: app-host-b-5, app-host-b-6, app-rest-4, app-rest-5, app-rest-15, app-threads-relay-auth-2-17, root-rest-1-1, app-host-b-15, app-threads-relay-auth-1-14, app-threads-relay-auth-1-23, app-threads-relay-auth-2-16, app-rpc-10, app-host-a-2, app-host-a-21, internal-hubcore-appsource-1-13, internal-hubcore-appsource-2-14, root-rest-2-15, root-rest-3-22

### 10. Files are too large or named for history (medium, 17 findings)

Fourteen files pass the 2,500-line guide. Comments carry review rounds and issue ids.

Members: app-host-a-16, app-host-a-18, app-rpc-2, app-rest-2, app-rest-19, root-rest-2-9, root-rest-3-11, internal-hubcore-appsource-2-17, internal-hubcore-appsource-1-20, internal-rest-17, internal-rest-20, app-threads-relay-auth-1-21, app-threads-relay-auth-1-22, app-threads-relay-auth-2-10, app-threads-relay-auth-2-23, app-threads-relay-auth-2-24, root-rest-1-19

### 11. Almost everything is serial (low, 5 findings)

The gain from `t.Parallel` is unmeasured, and the budget counts CPU, which parallelism does not reduce.

Members: app-host-a-22, app-rest-16, app-rpc-21, root-rest-1-18, root-rest-2-19

## Conflicts settled

- **appsource fuzz row 217.** The slice says delete it with the wrapper. `x-fuzz-and-programs-12` says it is the package's only target and hides that the remote JSON decoders have none. Delete the row only in the PR that adds the decoder target, and run `make fuzz-gap-check`.
- **Severity of hidden checks.** internal-rest-4 is medium because CI replays them. hubcore stays high because of the race-only test.
- **Relay servers.** app-rpc-7 and app-threads-relay-auth-1-7 each propose a kit. Keep two entry points: `startHubRPCTestServer(t, cfg)` for the web handler, and `newRelayTestServer(t, cfg, sources...)` returning the server and the `*appserver.Server`, which the barrier needs. Add nothing else.
- **"Nothing arrived."** One helper in the relay helpers file: fail on any notification before a marker broadcast. The two existing alias counters call it. A barrier proves nothing until the source frame has been routed, so unsubscribe tests need the second-frame step in app-rpc-9.
- **Waits.** app-threads-relay-auth-1-23 forbids a package-local timeout helper and app-rpc-10 wants a shared receive. `testwait.Recv` from `x-determinism-2` satisfies both. Do not add a hub copy.
- **Variable swaps.** Use the generic swap from `x-determinism-8`, not a hub-only `swapForTest`.
- **`assertWireCode` against `requireWireError`.** Use `requireWireError` in new and edited code. Do not run a 104-site rename to save 13 lines; delete the old helper when its last caller goes.
- **Parallel tests.** Three slices want `t.Parallel` now; root-rest-2-19 and `x-determinism-1` want a measurement first. The measurement wins. None of the +360 lines is counted.
- **Hub package split.** `package-boundaries-hub.md` shows the condition on the no-split ruling has been met and recommends a providers package first. This plan does not depend on it. If Jesse approves it, do steps 24 and 26 before that move.

## Target organization

Rules: a topical file under about 2,500 lines, one helpers file per family, and no topical file importing from another. A new helper needs three real callers and must delete more than it adds.

| Family | Shared kit | Topic files after the split |
| --- | --- | --- |
| Hub RPC | `rpc_test_helpers_test.go`, `app_rpc_helpers_test.go` (exist) | thread_read into serving windows, older-daemon windows, remote windows, manager snapshots, routing |
| Relay | `app_rpc_relay_helpers_test.go` (exists): relay server, echo lease, subscribe helper, notification barrier | `app_relay` by routing, recovery, retirement, deletion fence |
| Stopped sessions | new `app_force_stop_helpers_test.go`: stopped-session staging, confirmed and unconfirmed | recovery admission in its own file |
| Past sessions | `past_detail_testhelpers_test.go` (exists): seedPastJournal, indexing, history requirements | `app_threadread` by skills, delegates, cost, paging, communicate |
| Project and session delete | new `project_delete_helpers_test.go` | gaps file gone |
| Auth and instances | new `app_auth_helpers_test.go`, `app_instances_helpers_test.go`, `mcp_oauth_helpers_test.go` | instances into remove, locks, fingerprint, rename, copilot, setup |
| Hosts | `crashHub` (exists in the crash-matrix file) as the one durable-host fixture; new `app_host_deploy_helpers_test.go`, `app_host_provision_helpers_test.go` | deploy into restart-attach, hub-assisted, installer |
| Spawn | new `spawn_helpers_test.go`: one fake-evener script builder | args, rendezvous wait, launch check, credential gate, ACP diagnostics |
| Live stack | new `e2e_stack_helpers_test.go`, `e2e_voice_helpers_test.go`, `daemon_retirement_helpers_test.go` | unchanged |
| Endpoint, main, schedule | new `endpoint_helpers_test.go`, `main_helpers_test.go`, `schedule_helpers_test.go` | unchanged |
| Navigation | new `navigation_helpers_test.go` | service into read budget, read delta, flight, scheduler |
| hubcore | `hubtest`, `store_fault_helpers_test.go` (exist); new `past_helpers_test.go`, `roster_helpers_test.go` | roster, past and tree by topic, only if still over the guide |
| appsource | `wireerror_helpers_test.go` (exists), one scripted-remote harness, `item_paging_helpers_test.go` | subscription into translation, replacement, teardown, backpressure |
| hostops, sshconn | `quarantine_test_helpers_test.go`, `fakes_test.go`, `startupSleepRecorder` (exist) | one topic per file; no `_arms` names |
| Across packages | `testwait`, `testperm`, `hubtestenv` (add the build-identity stamp here) | |

## PR-sized steps

About 97 PRs. Net lines are after dedup. File lists come from the findings' locations; helper files named above are added where a step creates one. Every PR carries the `test-inventory.sh` diff. Every removal also carries the `dev test-redundancy` proof.

Prerequisites from the cross-cutting reports: `testwait.Recv` and the generic swap. Without them, steps 16, 18 and 41 add local helpers that are deleted later.

Rows in `scripts/fuzz/fuzz-targets.txt`, `scripts/coverage/*` and `testing-budget.json` change in the same PR as the files they name.

### Phase A: make the oracles honest and run what is hidden (-1,310)

Small and mostly independent. These go first because later deletions name these tests as survivors.

#### 1. Relay checks that can see a leaked frame (0, 1 PR)

- **Findings:** app-threads-relay-auth-1-1, app-rpc-9
- **Test files:** app_relay, app_relay_alias, app_rpc_relay_recovery, app_rpc_agents_doc, app_rpc_keybindings, app_rpc_transcript_display
- **Production code to change, mutate or read:** app_relay_fanout.go, internal/appserver/server.go
- **Proof:** Make `publishTarget` ignore `backgroundFenceError`: `TestHubAtomicRelayPublicationStopsAfterDeletionWins` must fail on every run, not sometimes. For the retired, remapped and reconnect sites and for `app-rpc-9`, send the forbidden frame from the hub in each test; it must fail every time.

#### 2. Codex logout test reads the key it wrote (0, 1 PR)

- **Findings:** app-threads-relay-auth-1-2
- **Test files:** app_auth
- **Production code to change, mutate or read:** app_auth.go
- **Proof:** Delete the `clearCredential` call at `app_auth.go:690` and leave `removed = true`: the corrected test must fail. It passes today.

#### 3. Provisioning shutdown runs the production worker (-100, 1 PR)

- **Findings:** app-host-b-1, app-host-b-6
- **Test files:** app_host_provision_run
- **Production code to change, mutate or read:** app_host_provision_run.go, app_host_provision_run_worker.go
- **Proof:** Change `StateInterrupted` to `StateFailed` at `app_host_provision_run_worker.go:163`: no test fails today, the moved lifetime test must. Move `s.work.release()` after the terminal write: `TestProvisionWorker_ReleasesHostGateBeforeCompletionRecord` must fail. Treat a reply timeout as a dropped channel: `skill:stall-2` stops being Added.

#### 4. Quarantine refusal rows fail for their own reason (-100, 1 PR)

- **Findings:** internal-rest-1
- **Test files:** i/hostops/quarantine_intent_arms, i/hostops/quarantine_artifacts, i/hostops/quarantine_custody_records, i/hostops/quarantine_evidence_epoch
- **Production code to change, mutate or read:** i/hostops/quarantine.go
- **Proof:** Delete each `case` in `readQuarantineIntent` (`quarantine.go:810-843`) and each check in `assembleCustody` (`custody.go:197-306`) in turn; the row of that name must fail. An unmodified control row must be accepted. List rows a later check still refuses, and merge or drop them.

#### 5. sshconn restart and bootstrap refusals look for the real relaunch (-270, 1 PR)

- **Findings:** internal-rest-2, internal-rest-3, internal-rest-21
- **Test files:** i/sshconn/fakes, i/sshconn/deploy, i/sshconn/gate, i/sshconn/deploy_dirty_controller, i/sshconn/version, i/sshconn/operations_recovery, i/sshconn/installer_embedded, i/sshconn/attach_under_gate, i/sshconn/compatible_bootstrap, i/sshconn/deploy_own_executable, i/sshconn/compatible_connect
- **Production code to change, mutate or read:** i/sshconn/manager.go, i/sshconn/ensure.go
- **Proof:** Repoint assertions at the nohup relaunch first. Issue the relaunch before the no-recorder refusal (`gate_test.go:649` must fail) and before the dirty-controller refusal. Hardcode `true` at `ensure.go:365`: the rewritten `attach_under_gate_test.go:512` must fail. Only then delete the dead op kinds; BINDIR survivor is `TestInstallerPreservesSymlinkedInstallLayout`.

#### 6. Hub tests whose oracle cannot catch the named bug (-238, 3 PRs)

- **Findings:** app-host-a-3, app-host-a-4, app-host-b-11, root-rest-2-5, root-rest-3-20, root-rest-3-24, app-rpc-18, root-rest-1-6
- **Test files:** app_host_remnants, app_host_mutation_receipts, app_host_manage_update, app_host_pipeline, project_delete, navigation_service, navigation_projection, session_tools_hub_control, session_reads, app_rpc, app_rpc_thread_read, app_rpc_effort_resume, app_rpc_thread_start, e2e_manager_session
- **Production code to change, mutate or read:** app_host_teardown_ops.go, app_host_boot.go, app_host_toml.go
- **Proof:** One mutation per test: `replayArm` returns nil for updates; `dropHostDerivedState` runs for update remnants; purge the token before the staged write; broadcast on an all-skipped deletion; `NextOffset` one too high; forward a wrong ref (must fail at once, not hang); count a retained binding lease as a subscriber.

#### 7. Run the hubcore and appsource scenarios as ordinary tests (-385, 2 PRs)

- **Findings:** internal-hubcore-appsource-1-1, internal-hubcore-appsource-2-1
- **Test files:** i/appsource/appsource_program_fuzz, i/hubcore/scenarios_fuzz, i/hubcore/past, i/hubcore/roster, i/hubcore/tree, i/hubcore/prober
- **Also:** scripts/lib/gate-surface-lib.sh, scripts/gate/run-module-tests.sh, make/testing.mk, make/fuzzing.mk, scripts/fuzz/fuzz-targets.txt, docs/developing-evener/coverage.md, docs/developing-evener/conventions/go-workspace.md
- **Proof:** Two PRs, hubcore then appsource. Inventory diff maps all 265 hubcore and 46 appsource bodies to one `Test` each. Remove the copy-on-write in `PastIndex.UpdateMeta`: `TestUpdateMetaConcurrentWithRebuildIsRaceFree` must fail under `-race`. Keep `FuzzBuildTree` and `FuzzHubcorePersistFS`. Rebaseline `testing-budget.json`.

#### 8. Run the hubedge, fspaths and hostlock checks as ordinary tests (-172, 1 PR)

- **Findings:** internal-rest-4, app-rpc-15
- **Test files:** i/hubedge/behavior_program_fuzz, i/fspaths/behavior_program_fuzz, i/fspaths/app_paths_program_fuzz, i/hostlock/behavior_program_fuzz, app_rpc_thread_start, i/fspaths/app_paths
- **Also:** scripts/lib/gate-surface-lib.sh, scripts/fuzz/fuzz-targets.txt, docs/developing-evener/testing.md, docs/developing-evener/coverage.md
- **Proof:** Make `AuthGuard` accept any cookie: `make test` must fail (it passes today). Return `Valid: true` on the `os.Stat` error: the renamed `TestValidateLaunchPath` must fail before the four hub copies go.

#### 9. hubcore gaps: needs-you exclusion, clone aliasing, rebuild race (-45, 1 PR)

- **Findings:** internal-hubcore-appsource-2-2, internal-hubcore-appsource-2-5, internal-hubcore-appsource-2-15
- **Test files:** i/hubcore/tree, i/hubcore/root_index, i/hubcore/activity, i/hubcore/pending_question, i/hubcore/resting_failure, i/hubcore/roster, i/hubcore/past
- **Production code to change, mutate or read:** i/hubcore/tree.go, i/hubcore/roster.go
- **Proof:** Drop `roots.IsNested` from `tierEligible`, drop the session decision, drop the SessionID guard: each must fail its named test. Delete each clone line in `CloneLiveEntry` in turn: the exhaustive test names the field.


### Phase B: delete what tests nothing in production (-4,906)

After Phase A. Take one before/after coverage report from CI for the batch, as the coverage ruling requires.

#### 10. Fuzz targets that ignore their input (-591, 2 PRs)

- **Findings:** root-rest-1-2, root-rest-3-6, root-rest-3-7, root-rest-3-8
- **Test files:** auth_instances_fuzz, web_mutating_fuzz, rpc_threads_fuzz, thread_data_fuzz, session_live_fuzz, spawn_main_fuzz, web_appwire_fuzz, sandbox_selftest
- **Production code to change, mutate or read:** web.go, web_workspace.go
- **Also:** scripts/fuzz/fuzz-targets.txt
- **Proof:** Refresh window 5 min to 1 min: the moved status table's 3-minute row fails. Accept `compact` without the capability: the named row fails. A mutating AppWire handler that panics on its params: `FuzzAppWireDispatch` seeds fail. Remove rows 264, 535, 542, 544, 545, 547 and 548 of `fuzz-targets.txt` and fix `fuzzing.md:162`.

#### 11. Coverage-wave files at the hub root (-1,396, 3 PRs)

- **Findings:** root-rest-2-4, root-rest-3-3, root-rest-3-4, root-rest-3-5, root-rest-3-9, app-threads-relay-auth-1-3, app-threads-relay-auth-1-24, app-threads-relay-auth-2-18, app-rest-20, app-rpc-20
- **Test files:** project_delete_gaps, project_delete, spawn_daemonlog_coverage, spawn_daemonlog_gaps, spawn_daemonlog, web_covtest, web_api_delete_helpers, web_core_api, webnext, spawn_gaps, web_session_coverage, web_api_tree_gaps, web_settings_gaps, spawn, app_relay_coverage, app_relay_gaps, app_relay_status_json, app_relay_closed_capabilities, app_relay, app_threadread_gaps, app_credentials_coverage, app_rpc_gaps
- **Production code to change, mutate or read:** app_pin_section.go, web_api.go, web.go, spawn.go, app_threadread.go
- **Proof:** Split into spawn/web, project-delete/relay, and the rest. Survivors: project-delete 426, 507, 1096, 1657 and `web_api_delete_helpers_test.go:69,128`; daemon-log keep `coverage:401` (only `io.ErrUnexpectedEOF` case), drop `gaps:148`; relay backoff `TestRelayRetryBackoffCapsAtFiveSeconds`; new finish table must fail when the `once` is removed; image keys must fail when URL is preferred over SHA. Replace the `..` test with a direct handler call.

#### 12. Coverage-wave files in appsource (-870, 1 PR)

- **Findings:** internal-hubcore-appsource-1-2, internal-hubcore-appsource-1-3, internal-hubcore-appsource-1-4, internal-hubcore-appsource-1-5, internal-hubcore-appsource-1-14, internal-hubcore-appsource-1-18
- **Test files:** i/appsource/local_daemon_gaps, i/appsource/cov_rp_local_helpers, i/appsource/transport_loss, i/appsource/wire_provenance, i/appsource/local_daemon, i/appsource/coverage_completion, i/appsource/transport_seams, i/appsource/local_daemon_coverage, i/appsource/local_daemon_covtest, i/appsource/remote_hub_mutations, i/appsource/relay_session_gaps, i/appsource/relay_session, i/appsource/relay_session_dispatch_evidence, i/appsource/local_daemon_question, i/appsource/local_daemon_model, i/appsource/local_daemon_failure, i/appsource/local_daemon_subagent_tally, i/appsource/local_daemon_turn_ended, i/appsource/local_daemon_last_message, i/appsource/local_daemon_tasks, i/appsource/registry
- **Production code to change, mutate or read:** i/appsource/local_daemon.go, i/appsource/source.go
- **Proof:** After the scenario rename, so survivors run in `make test`. Drop `isTransportLoss` from `localDaemonDialError`; drop the CloseError arm; `CancelQueued` skips `entryForRef`; clear `Ref` before `InterruptTurn` forwards; drop each list-projection copy in turn.

#### 13. Tests of test-only code (-1,915, 3 PRs)

- **Findings:** app-host-b-4, app-host-b-16, app-host-b-18, app-host-a-19, app-host-a-20, root-rest-1-7, root-rest-2-1, app-rpc-11, root-rest-3-19, root-rest-2-10
- **Test files:** app_host_pipeline_endpoint_e2e, app_host_pipeline_container_e2e, app_host_disposable_e2e_unit, app_host_disposable_e2e, app_host_push_credentials_e2e, app_host_remnants, app_host_deploy_e2e, app_host_deploy_safety, daemon_retirement_e2e, e2e_manager_stop, e2e_manager_session, e2e_manager_roster, e2e_manager_completion, e2e_turn_control, doc_worktree_integration, device_pairing_e2e, endpoint_overlap, e2e_manager_gate, manager_readiness_cleanup, testmain, manager_readiness_cleanup_windows, app_rpc_descendant_discovery, app_rpc_relay_recovery, app_rpc, app_threadread_repair, navigation_projection
- **Production code to change, mutate or read:** navigation_projection.go
- **Also:** docs/developing-evener/testing.md
- **Proof:** root-rest-2-1 first adds a stubbed reap table: loosen the config comparison to a prefix match in kill and in reap; the substring rows must fail. root-rest-2-10 moves literals first: drop one of `RollupLive`, `RollupAttn`, `Worktrees` from the merge. root-rest-1-7: confirm one consumer fails if `managerToolResult` skips a newer refusal, else keep that 14-line test. Decisions 3 and 4 gate root-rest-2-1 and three of the root-rest-1-7 tests. Everything else has no product behavior; equal package coverage is the proof.

#### 14. Dead branches and unused code (-134, 1 PR)

- **Findings:** app-rest-9, internal-hubcore-appsource-2-18, internal-hubcore-appsource-2-16, internal-rest-18, internal-rest-19, app-rest-21
- **Test files:** app_plugins, app_write_applied, i/hubcore/past, i/hubcore/past_skips, i/hubcore/roster, rendezvous/rendezvous, i/hostreg/incarnation, i/hostops/store, i/hostops/retired_keys, i/hostops/store_fuzz, app_archive
- **Production code to change, mutate or read:** i/hostreg/hostreg.go, i/hostops/store.go
- **Proof:** Change the run-dir suffix in `rendezvous.DefaultDir`: `TestDefaultDir_RespectsHome` fails. Add a PresenceEpoch compare to `SameRegistration`: `TestSameRegistrationDistinguishesIncarnations` fails.


### Phase C: one kit per family, then fold (-20,226)

Families are independent of each other. Inside a family, land the helper with a no-removal diff first, then the folds.

#### 15. Move shared helpers out of topical files (-220, 2 PRs)

- **Findings:** app-threads-relay-auth-1-20, app-host-b-19, root-rest-3-18, root-rest-3-17, root-rest-1-8, app-threads-relay-auth-2-4, app-rest-18
- **Test files:** app_auth_instance, app_auth, app_auth_credentials, app_force_stop, app_relay, app_host_admin, rpc_test_helpers, app_host_provision_remote, app_host_provision_e2e, app_host_plan_gate, app_host_toml_store, app_host_running, schedule_adapter, schedule_integration, schedule_rpc, web, scripted_rpc_source, e2e_voice_correction, e2e_voice, e2e_voice_stop_recovery, app_threadread, app_threadread_failures, app_threadread_index, app_threadread_usage, app_threadstart_not_accepted, app_restart_required, app_jobs, app_tasks
- **Proof:** Pure moves; empty inventory diff. root-rest-1-8 second commit adds `playReply`, which must keep the held second execution active. Temp-file fold: leave the temp file behind, `TestHubTOMLRewriteWritesBanner` fails.

#### 16. One build-identity stamp and one package-variable swap (-438, 2 PRs)

- **Findings:** app-host-b-13, internal-rest-16, app-threads-relay-auth-2-1, app-threads-relay-auth-2-2, root-rest-3-10
- **Test files:** app_host_restart_recovery, i/sshconn/installer_embedded, i/sshconn/deploy, i/sshconn/compatible_bootstrap, i/sshconn/snapshot_pin, i/sshconn/version, app_restart, app_restart_unix, restart
- **Proof:** Setup only, apart from `TestHubRestartOnlyUsesManagedInstallLock`: skip `AcquireInstallLockForVerify` at `app_update.go:655`, and both `HoldsManagedInstallLockAcrossExec` and `AbortsWhileAnotherInstallerHoldsTheLock` fail. `hubUpdateMu` resets stay out of the swap helper.

#### 17. Project and session delete fixture (-717, 2 PRs)

- **Findings:** root-rest-2-2, root-rest-2-3, root-rest-2-16, app-threads-relay-auth-2-14, app-rest-10
- **Test files:** project_delete, project_delete_reach, app_session_delete, app_request_ownership_cancellation
- **Proof:** Fixture first with an unchanged inventory. Scrub decisions before checking each stage's error: each of the five failure rows fails. Match reach by directory only, or skip subagents: the merged reach test fails. Remove each session-delete guard: its row fails. Cancellation returns a skip: `app_request_ownership_cancellation_test.go:192` fails.

#### 18. Relay fixture and recovery tests (-1,195, 3 PRs)

- **Findings:** app-threads-relay-auth-1-7, app-threads-relay-auth-1-8, app-rpc-7, app-rpc-8, app-rpc-10, app-threads-relay-auth-1-10
- **Test files:** app_relay, rpc_test_helpers, app_relay_departure, app_relay_backstop, app_relay_identity, app_rpc_relay_recovery, app_rpc_relay_helpers, app_rpc_relay_stop, app_rpc_parity, relay_resync_race, relay_resync_norace, app_relay_status_json, app_relay_closed_capabilities, app_fork_capabilities
- **Proof:** No behavior removed except app-rpc-8 and app-threads-relay-auth-1-10 folds: suppress the recovery resync, both rows fail; substitute the closed set on an idle frame, a stamp row fails. Keep one strict and one skipping resync receive; keep the race files for `raceDetectorEnabled`.

#### 19. Force-stop and stopped-session seeding (-950, 3 PRs)

- **Findings:** app-threads-relay-auth-1-6, app-threads-relay-auth-1-4, app-threads-relay-auth-1-5, root-rest-1-3, app-threads-relay-auth-2-12, root-rest-3-12
- **Test files:** app_force_stop, app_fork_capabilities, app_relay_closed_capabilities, app_force_stop_descendant, app_force_stop_exit_faults, app_force_stop_persist_refusal, force_stop_deletion_ordering, force_stop_confirmed_stopped_cancellation, force_stop_deletion_fence_reservations, confirmed_stopped_shutdown_window, app_resume_alias, app_resume_recovery_escape, app_turn_start_resume_only, resume_lifetime
- **Proof:** Remove the under-fence identity recheck: `TestForceStopFenceRefusalLeavesAdmissionEpochsUnchanged` fails. Blank each changed field in both `OwnershipFingerprint` and `daemonIdentity`: its row fails. Drop the under-reservation deletion recheck: reservation, fallback and sibling tests fail. Release ownership before the child is reaped: `resume_lifetime` 200, 716, 828 fail.

#### 20. Resume, turn-start and RPC scenario tables (-1,955, 3 PRs)

- **Findings:** app-rpc-3, app-rpc-4, app-rpc-5, app-rpc-6, app-rpc-12, app-rpc-13, app-rpc-14, app-rpc-16, app-rpc-17
- **Test files:** app_rpc_turn_start_resume_retry, app_rpc_parity, app_rpc, app_rpc_resume, app_rpc_effort_resume, app_rpc_instance_broadcast, app_rpc_transcript_display, app_rpc_keybindings, app_rpc_agents_doc, app_rpc_thread_start, app_rpc_model_list, app_rpc_item_paging, app_rpc_deletion_fence, app_rpc_session_image, app_rpc_helpers, app_rpc_settings_overview
- **Production code to change, mutate or read:** app_rpc.go
- **Proof:** Three PRs. `correlateRetryFailure` returns its input: the uncorrelated row fails. Receipt comparison always adopts: the foreign and differing-inside rows of `TestAdoptCallerMutationResultPreservesReceipt` fail. Drop resume retry or a capability check per method: its row fails. Drop the instance commit broadcast: all four subtests of `TestHubRPCInstanceBroadcastEchoesOriginClientId` fail.

#### 21. Thread-read fixtures (-785, 2 PRs)

- **Findings:** app-rpc-1, app-threads-relay-auth-2-5, app-threads-relay-auth-2-6, app-threads-relay-auth-2-13, app-threads-relay-auth-2-15, app-threads-relay-auth-2-21, app-threads-relay-auth-2-23
- **Test files:** app_rpc_thread_read, app_threadread, app_threadread_window, app_threadread_stable_turn_id, rpc_test_helpers, app_threadread_index, app_resume_reuse_read, app_threadread_cold_replacement, app_threadread_repair, app_session_activity_relay
- **Proof:** Setup only; unchanged inventory and coverage. Legacy entries stay unstamped.

#### 22. Thread list, start and totals tables (-575, 2 PRs)

- **Findings:** app-threads-relay-auth-2-7, app-threads-relay-auth-2-8, app-threads-relay-auth-2-9, app-threads-relay-auth-2-10, app-threads-relay-auth-2-11, app-threads-relay-auth-2-19, app-threads-relay-auth-2-20
- **Test files:** app_threadread_usage, app_threadread_failures, app_threadlist_metadata, app_git_head, identifier/repository, app_threadstart_idempotency, app_restart_required, app_threadstart_source_dispatch, app_threadstart_source, app_threadstart_not_accepted, app_threadlifecycle_plugin
- **Production code to change, mutate or read:** app_threadread.go, app_threadlifecycle.go, i/hubcore/prober.go, i/hubcore/roster.go
- **Proof:** Ignore the divergence ordinal; return 0 for absent on a scan error; call the scan from the list projector: the table fails in both columns. Drop `sanitizeGitRemote` at `app_threadread.go:2160` only. Append registry plugin directories to `PluginDirs`: `explicit-local` fails. Keep `TestHubUpgradeClassifiesUncachedDaemonOwnership`.

#### 23. Fork and page-fit tests (-475, 1 PR)

- **Findings:** app-threads-relay-auth-1-9, app-threads-relay-auth-1-17, app-threads-relay-auth-1-18
- **Test files:** app_fork_capabilities, app_item_page_fit, app_item_page_fit_outline
- **Proof:** Remove the durable deletion check on the resolved session: the alias row fails. Change the item cap in the list wrapper only: `app_item_page_fit_test.go:2050` fails. Keep the reflection test at `app_fork_capabilities_test.go:708`.

#### 24. Auth and credential tests (-985, 3 PRs)

- **Findings:** app-threads-relay-auth-1-12, app-threads-relay-auth-1-13, app-threads-relay-auth-1-15, app-threads-relay-auth-1-16, app-threads-relay-auth-1-19, app-host-b-7, app-rest-19
- **Test files:** app_auth_instance, app_auth, app_auth_gcpadc, app_auth_clear_stored_key, app_auth_flow_endpoint, app_auth_credential_rejection, app_auth_credentials, app_auth_credentialjson_guard, app_auth_modes, app_auth_device_sweep, app_auth_credentials_fingerprint, app_auth_conditional_set, app_live_prefetch, app_host_credentials, app_credential_probe_transitions
- **Proof:** Record a rejection without the write-generation check: the `stale rejection` subtest fails. Implicit ignored, exact-case lookup, empty action mapped to Added, blank row dropped: each fails its push-credentials row. Every transition in the probe file keeps its case.

#### 25. MCP OAuth fixtures (-365, 1 PR)

- **Findings:** app-rest-6, root-rest-2-13
- **Test files:** app_mcp_oauth, mcp_overview
- **Production code to change, mutate or read:** app_mcp_oauth.go
- **Proof:** Setup only. Token helper callers set `Expiry` themselves.

#### 26. Instance, plugin and update tables (-1,276, 4 PRs)

- **Findings:** app-rest-3, app-rest-1, app-rest-17, app-rest-8, app-rest-7, app-rest-12, app-rest-13, app-rest-11
- **Test files:** app_instances, app_instances_keymode, app_write_applied, app_plugins, app_update, app_jobs, app_instances_disabled, app_update_check_fields, app_harness_launch, harness_launch_diagnostic, app_harness_admin, rpc_test_helpers, app_host_admin, app_archive, app_history_content_bounded_upstream
- **Production code to change, mutate or read:** app_update.go
- **Proof:** Order: containment deletes, then the matrix. Mutate `failedCleanup`, `failedWrite`, `failedReloadUnwritten`, `failedReloadWritten` one at a time. Allow several scheme words: the changed row (`Authorization=Bearer supersecret $PORTKEY_KEY`) fails; that row must land before 3954 is deleted. Flip each update-check condition. Since-walk starts at the newest turn: the since row fails.

#### 27. Host deploy and restart fixtures (-990, 3 PRs)

- **Findings:** app-host-a-7, app-host-a-8, app-host-a-9, app-host-b-2, app-host-b-3, app-host-b-14, app-host-b-12
- **Test files:** app_host_deploy, app_host_deploy_refusals, app_host_restart_recovery, app_host_operation_worker_gate_order, app_host_operation_worker_exits, app_host_probe, app_host_reconnect
- **Production code to change, mutate or read:** app_host_config.go
- **Proof:** Leave `restartHub` nil in `newHubHostManager`: hub-assisted tests fail (19 redundant assignments hide this today). Remove the running-version comparison: `app_host_deploy_test.go:615` fails. Write the terminal record before the gate release: every exits row fails. Target the PATH binary: the separate-PATH row fails.

#### 28. Host record, commit-order and boot-compensation fixtures (-640, 2 PRs)

- **Findings:** app-host-a-5, app-host-a-6, app-host-b-10, app-host-a-13, app-host-a-23
- **Test files:** app_host_record_migration, app_host_record_commit_order, app_host_pipeline, app_host_crash_matrix, app_host_remnants, app_host_deploy, app_host_manage_channel_generation, app_host_manage_update, app_host_ops
- **Proof:** Judge a staged removal by whole-file bytes: the `:961`/`:987` rows fail. Restore on a cleared intent, and treat undecodable content as absent: each fails its named row. Ignore the running launch path in the plan comparison: its row fails.

#### 29. Host manage and admin overlaps (-835, 2 PRs)

- **Findings:** app-host-a-10, app-host-a-11, app-host-a-12, app-host-a-14, app-host-a-15, app-host-b-9
- **Test files:** app_host_admin, app_host_manage, app_host_remnants, app_host_manage_update, app_host_manage_wiring, app_host_manage_readd_race, app_host_manage_addr, app_host_records, app_host_attach
- **Proof:** Add `evener/host/add` to the allow-list, or remove `evener/plugin/list`: `TestHostAdminAllowListMatchesCatalog` fails. Skip `forgetLastGoodThreads`; skip `RemoveSource`; pin the new generation in `newTeardownRemnant`; carry up only one counter; run the source mapping first. Repoint the production comments that cite deleted tests.

#### 30. Host mutation tests use the production record store (+100, 3 PRs)

- **Findings:** app-host-a-1
- **Test files:** app_host_mutation_receipts, app_host_toml_store, app_host_manage_update, app_host_remnants, app_host_mutation_lock_balance, app_host_record_migration
- **Production code to change, mutate or read:** hub_startup.go, app_host_record_boot.go
- **Proof:** One file per PR, starting with `app_host_mutation_receipts_test.go`. Break the receipt write in `hostOpsRecordStore`: those tests stay green today and must fail after conversion.

#### 31. Spawn and fake-daemon scripts (-450, 2 PRs)

- **Findings:** root-rest-1-10, root-rest-3-1, root-rest-3-2
- **Test files:** api_log_spawn, child_provider_config, config, commit_provenance_spawn, spawn, spawn_daemonlog, spawn_gaps
- **Proof:** Drop `applyHubAPILogDefault` from Resume only: the resume rows fail. Skip redaction, ignore the protocol field, drop `reasoningEffortLevels`, stop setting `timed_out`: each fails its row. Keep `:1084` as the only test of `HubSpawner.ListLaunchModels`.

#### 32. Live-stack and retirement harness (-455, 2 PRs)

- **Findings:** root-rest-1-9, root-rest-1-14, root-rest-1-16, root-rest-3-11
- **Test files:** e2e_control_without_turn_ids, e2e_queue_prompt_exited, e2e_resume_prompt, e2e_resume_prompt_midturn, e2e_model_switch, e2e_manager_stop, e2e_manager_session, e2e_turn_control, daemon_retirement_e2e, acp_archive, boot_resume, restart
- **Proof:** Treat zero as the default idle timeout: both launch rows fail. Accept a successor with another config identity: the unit row and one end-to-end row fail.

#### 33. Docs, config, endpoint and startup tests (-1,525, 4 PRs)

- **Findings:** root-rest-1-4, root-rest-1-5, root-rest-1-11, root-rest-1-12, root-rest-1-15, root-rest-1-17, root-rest-2-11, root-rest-2-12, root-rest-3-16, root-rest-3-21
- **Test files:** doc_serve, doc_scratch_serve, deploy_flags, endpoint, endpoint_overlap, attach_discovery, attach_bridge, config, api_log_spawn, rpc_test_helpers, attention_roster_question, attention_roster_waiting, attention_roster_clear_identity, attention_subscriptions, frontend_hash_gaps, frontend_hash, archive_project_use, main, main_hublock, output_images, output_images_outline, web_promote, web_cancel, web, session_image_route, web_api_tree_divergence, webnext, web_settings, tutorial_tours, tutorial_receipt
- **Proof:** Three or four PRs. Skip containment for the artifacts root only: that root's rows fail, raw and non-raw. Ignore `hubBuildDirty`: the dirty row fails. Skip the boot ID comparison: the reused-port test fails. Apply defaults after decoding: explicit-false fails. Map `apply_patch` to shell-path: its row fails. Drop `ExpectedEntryID` in either relay: its row fails.

#### 34. Session observation and remote-row fixtures (-480, 1 PR)

- **Findings:** root-rest-3-13, root-rest-3-14, root-rest-3-15
- **Test files:** remote_hub_source_rpc, session_observation, session_tools, session_reads, session_observation_rotation_gap, session_observation_rotation, session_observation_resync, session_observation_remote_admission, remote_tasks, remote_model, remote_turn_ended, remote_last_message, remote_subagent_tally, remote_failure, remote_question
- **Proof:** Drop `OlderCursor` from the subscribed read; skip the `TargetSessionToolsSupported` check; drop `CurrentModel`, `LastTurnEndedAt` or `Subagents` in `localDaemonEntriesFromRoster`. Root-side assertions land in `remote_tasks_test.go:25` before the per-field files go.

#### 35. Navigation tests (-465, 2 PRs)

- **Findings:** root-rest-2-6, root-rest-2-7, root-rest-2-8, root-rest-2-17, root-rest-2-18
- **Test files:** navigation_schema, navigation_service, navigation_pacing, navigation_refresh, app_navigation, navigation_failure, navigation_question, navigation_task_progress, navigation_subagent_tally, navigation_seen, navigation_projection, navigation_projection_bounds
- **Proof:** Remove each graph rule from `validateNavigationResourceSnapshot`: the matching `KeepsOnlyAdditiveGraphRules` row fails. Skip the invalidated-during-build check: `navigation_service_test.go:193` fails. Drop each field copy from the clone functions: the merged test names it. Remove the context checks in `navigationMergeProjectContext`: the short replacement fails before `:1083` goes.

#### 36. hubcore tables and fixtures (-1,475, 4 PRs)

- **Findings:** internal-hubcore-appsource-2-3, internal-hubcore-appsource-2-4, internal-hubcore-appsource-2-6, internal-hubcore-appsource-2-7, internal-hubcore-appsource-2-8, internal-hubcore-appsource-2-9, internal-hubcore-appsource-2-10, internal-hubcore-appsource-2-11, internal-hubcore-appsource-2-12, internal-hubcore-appsource-1-15, internal-hubcore-appsource-1-16, internal-hubcore-appsource-1-17
- **Test files:** i/hubcore/past, i/hubcore/past_search_mirror, i/hubcore/past_search_publish, i/hubcore/past_rebuild_cache, i/hubcore/past_admission_authority, i/hubcore/past_root_signal, i/hubcore/roster, i/hubcore/last_message, i/hubcore/model, i/hubcore/pending_question, i/hubcore/resting_failure, i/hubcore/subagent_tally, i/hubcore/turn_ended, i/hubcore/roster_fingerprint, i/hubcore/past_shown_fields, i/hubcore/tree, hubapi/attention, i/hubcore/past_lookup, i/hubcore/tree_live_agreement, i/hubcore/tree_live_subagents, i/hubcore/production_subagent_sidebar_regression, i/hubcore/tree_rollup_golden, i/hubcore/roster_capabilities, i/hubcore/roster_listing, i/hubcore/roster_stale_reclaim, i/hubcore/store_fault_helpers, i/hubcore/store_handle_count, i/hubcore/hub_identity, i/hubcore/registry, i/hubcore/testmain, i/hubcore/deletion_store_write, i/hubcore/state_file, i/hubcore/attention, i/hubcore/decision_store_failures, i/hubcore/external_edges
- **Production code to change, mutate or read:** i/hubcore/past.go, i/hubcore/roster.go, i/hubcore/deletion_store.go, i/hubcore/state_file.go
- **Proof:** Four PRs. Fingerprint: narrow a shown path, make `writeHashValue` skip maps, move `LastMessage` to not-shown; the exhaustive pair must catch each before any per-field test goes. Drop `AskPending` in `fieldsFor`; emit a Live row for a subagent; sort projects by last activity. SQL driver: the pin store gives up after one attempt. Writer: ignore the close error in `hostops/store_file.go`.

#### 37. appsource tables and harness (-1,105, 3 PRs)

- **Findings:** internal-hubcore-appsource-1-6, internal-hubcore-appsource-1-7, internal-hubcore-appsource-1-8, internal-hubcore-appsource-1-9, internal-hubcore-appsource-1-10, internal-hubcore-appsource-1-11, internal-hubcore-appsource-1-12, internal-hubcore-appsource-1-19
- **Test files:** i/appsource/remote_hub_source, i/appsource/remote_hub_subscription, i/appsource/remote_hub_source_paging, i/appsource/remote_hub_admin, i/appsource/remote_hub_mutations, i/appsource/remote_hub_subscription_aliased_relay, i/appsource/transport_seams, i/appsource/wireerror_helpers, i/appsource/wire_provenance, i/appsource/relay_session, i/appsource/relay_session_outline, i/appsource/session_tools_binding_negotiation, i/appsource/remote_hub_refs, i/appsource/flag_day_item_only, i/appsource/paging_corrections, i/appsource/local_daemon_item_error_paths, i/appsource/bounded_complete_corrections
- **Production code to change, mutate or read:** i/appsource/remote_hub_source.go
- **Proof:** Three PRs. Return an empty filter from `remapRemoteSourceIDs`; map `ErrSSHStart` through unchanged; remove `io.ErrClosedPipe` from the loss classifier; match any unknown field instead of exactly `before`. Harness conversions rerun each test's own mutation, subscription replacement first.

#### 38. hostops fixtures and tables (-335, 1 PR)

- **Findings:** internal-rest-14, internal-rest-15
- **Test files:** i/hostops/quarantine, i/hostops/store, i/hostops/custody_arms, i/hostops/quarantine_evidence_epoch, i/hostops/ops, i/hostops/ops_guard_arms
- **Proof:** Skip the re-run rename; drop the `priorImports` identity compare (keep the `custody_arms_test.go:300` alias row); consume the token before each refusal; drop each validation case in `Create`.

#### 39. sshconn duplicates and deploy kit (-1,635, 4 PRs)

- **Findings:** internal-rest-5, internal-rest-6, internal-rest-7, internal-rest-8, internal-rest-9, internal-rest-10, internal-rest-11, internal-rest-12
- **Test files:** i/sshconn/manager, i/sshconn/operations_recovery, i/sshconn/remove_host, i/sshconn/update_host, i/sshconn/startup_reconnect, i/sshconn/attach_under_gate, i/sshconn/ensure_publish_evidence, i/sshconn/deploy, i/sshconn/deploy_own_executable, i/sshconn/gate, i/sshconn/deploy_help, i/sshconn/deploy_resolved_target, i/sshconn/deploy_byte_count, i/sshconn/installer_embedded, i/sshconn/deploy_refusal_evidence, i/sshconn/deploy_dirty_controller, i/sshconn/installer_defaults, internal/remoteinstall/remoteinstall
- **Proof:** Four PRs. Skip deploy on protocol mismatch; drop the old-channel close; add `ErrSSHAuth` to `isTerminal`; drop generation and incarnation together from `SameRegistration` (either alone stays green); truncate the pushed stream; remove the post-deploy identity check; skip `setResolvedTarget`; return nil from each build refusal. The `remoteinstall` short-stream sh test lands before the sshconn copies go.


### Phase D: copy oracles and clocks (-842)

Copy checks mostly ride with the Phase C PR that already edits the file. Waits need `testwait.Recv` first.

#### 40. Copy used as an oracle (-130, 2 PRs)

- **Findings:** app-host-a-17, app-host-b-8, app-rest-14, app-threads-relay-auth-1-11, app-threads-relay-auth-2-22, root-rest-1-13, root-rest-2-14, app-rpc-19, internal-hubcore-appsource-1-21, internal-hubcore-appsource-2-13, internal-rest-13
- **Test files:** app_host_deploy, app_host_remnants, app_host_mutation_receipts, app_host_tombstones, app_host_records, app_host_credentials, app_host_probe, app_host_e2e, app_host_provision_plan, app_instances, app_jobs, app_tasks, app_update, app_plugins, app_retained_subscription, app_retirement_resume, app_dirs, app_auth_credential_rejection, app_auth_conditional_set, app_auth_credentials, app_fork_capabilities, app_force_stop, app_threadstart_source, app_restart_required, e2e_control_without_turn_ids, e2e_manager_roster, config, endpoint_overlap, project_delete, navigation_archived_list, pin_section_source, navigation_service, navigation_schema, main, app_rpc_resume, app_rpc_parity, i/appsource/remote_hub_subscription, i/appsource/remote_hub_attached_only, i/appsource/remote_hub_admin, i/hubcore/registry, i/hubcore/keybindings_store, i/hubcore/transcript_display_store, i/hubcore/pin_section_source, i/hubcore/pin_section, i/sshconn/gate, i/sshconn/deploy, i/sshconn/deploy_help, i/hostlock/hostlock, i/hubedge/auth_token, i/hostops/retention
- **Production code to change, mutate or read:** app_host_credentials.go, appwire/errors.go
- **Proof:** Ride with the family PR that already edits the file; one leftover PR per module directory. Swap two refusals' return sites: the `errors.Is` or code check fails. Checks on supplied values (paths, keys, IDs, secrets that must be absent) stay.

#### 41. Real-time waits (-712, 4 PRs)

- **Findings:** app-host-b-5, app-rest-5, app-threads-relay-auth-2-17, root-rest-1-1, app-host-b-15, app-threads-relay-auth-1-14, app-rest-4, app-rest-15, app-threads-relay-auth-2-16, app-threads-relay-auth-2-3, app-host-a-2, app-host-a-21, internal-hubcore-appsource-1-13, internal-hubcore-appsource-2-14, root-rest-2-15, root-rest-3-22, app-threads-relay-auth-1-23
- **Test files:** app_host_running, app_notices, app_threadread_live_retry, e2e_voice_stop_recovery, app_host_provision_plan, app_host_gate_release, app_host_provision_remote, app_host_probe, app_host_credentials, app_auth, app_auth_gcpadc, app_auth_logout_atomic, app_instances, app_archive, app_credential_probe_transitions, app_models, app_retained_subscription, app_launch_commit, app_rendezvous_starvation, app_retirement_resume, app_write_applied, app_mcp_oauth, app_files_search, app_file_input, app_threadread_repair, app_threadread_cold_replacement, app_threadstart_idempotency, app_restart, app_restart_unix, app_restart_fifo_unix, app_threadlifecycle_shield, app_update, app_host_admin, app_host_manage, app_host_manage_attach_commit, i/appsource/remote_hub_subscription, i/appsource/remote_hub_admin, i/appsource/session_tools_binding_negotiation, i/appsource/remote_hub_mutations, i/appsource/remote_hub_source_paging, i/appsource/local_daemon, i/hubcore/sqlite_dsn, i/hubcore/roster, i/hubcore/registry, i/hubcore/prober_pool, navigation_pacing, session_observation_pagination, voice_realtime, web_api_tree, app_relay, app_item_page_fit_files
- **Production code to change, mutate or read:** app_host_running.go, app_notices.go, session_tools.go, app_update.go, app_host_admin.go, app_relay_types.go
- **Proof:** Remove the lock at `app_host_running.go:107`; replace `flights.Do` with a direct call; remove the `remaining <= 0` break in `liveThreadRead`; read the scheme before the lock; remove `reloadMu`; set `busy_timeout` to 0; set the retry delay to zero. Each must fail on every run, not sometimes.


### Phase E: splits, riders and items that wait (-105)

Splits come last, so nothing is moved and then deleted.

#### 42. Topical splits (+130, 8 PRs)

- **Findings:** app-host-a-16, app-rpc-2, app-rest-2, root-rest-2-9, internal-hubcore-appsource-2-17, internal-hubcore-appsource-1-20, internal-rest-17, app-threads-relay-auth-1-21
- **Test files:** app_host_deploy, app_rpc_thread_read, app_instances, navigation_service, navigation_pacing, i/hubcore/roster, i/hubcore/past, i/hubcore/tree, i/appsource/remote_hub_subscription, i/appsource/remote_hub_admin, i/appsource/remote_hub_source_paging, i/appsource/local_daemon, i/sshconn/manager, i/sshconn/deploy_byte_count, i/sshconn/deploy_refusal_evidence, i/hostops/ops_guard_arms, i/hostops/quarantine_evidence_epoch, app_relay, app_fork_capabilities, app_force_stop, app_item_page_fit, app_auth
- **Proof:** Moves only. The diff of `scripts/ops/test-inventory.sh go <dir>` before and after is empty and goes in the PR description.

#### 43. History in comments (-260)

- **Findings:** app-host-a-18, app-threads-relay-auth-1-22, app-threads-relay-auth-2-24, root-rest-1-19, internal-rest-20
- **Test files:** app_host_manage, app_host_manage_update, app_host_deploy_e2e, app_host_mutation_receipts, app_host_remnants, app_host_ops_quarantine, app_relay, app_fork_capabilities, app_force_stop, app_auth_instance, app_auth_conditional_set, app_auth_key_order, app_auth_modes, app_force_stop_persist_refusal, app_force_stop_descendant, app_threadread_failures, app_threadread_usage, app_resume_recovery_escape, app_threadread_repair, force_stop_deletion_ordering, force_stop_confirmed_stopped_cancellation, force_stop_deletion_fence_reservations, confirmed_stopped_shutdown_window, config, effort_models, i/hostops/quarantine_custody_records, i/hostops/quarantine_evidence_epoch, i/hostreg/hostreg, i/hostreg/incarnation
- **Proof:** No separate sweep. Fix comments in files another PR already edits. The eight orphaned doc comments in app-host-a-18 can go in any host PR.

#### 44. Parallel by default, after measurement (0)

- **Findings:** app-host-a-22, app-rest-16, app-rpc-21, root-rest-1-18, root-rest-2-19
- **Test files:** app_host_deploy_refusals, app_host_manage_save_failure, app_host_deploy, app_host_record_commit_order, app_instances, app_instances_key, app_update, app_rpc, app_rpc_model_list, app_rpc_gaps, app_rpc_deletion_fence, app_rpc_turn_start_resume_retry, doc_serve, doc_scratch_serve, frontend_hash, navigation_projection, navigation_projection_bounds
- **Production code to change, mutate or read:** app_relay_types.go
- **Also:** testing-budget.json
- **Proof:** Not scheduled. Measure shard wall time against CPU on a CI-class host first, convert one file, measure again.

#### 45. Opt-in checks nothing runs (+25)

- **Findings:** app-host-b-17, root-rest-3-23, internal-rest-22
- **Test files:** app_host_pipeline_container_e2e, app_host_compatible_connect_e2e, app_host_e2e, app_host_session_e2e, app_host_push_credentials_e2e, tutorial_provider, tutorial_browser_cache, tutorial_tours, i/htmlviewer/viewer
- **Also:** docs/developing-evener/testing.md, docs-site/scripts/tours/refresh.mjs, .github/workflows/docs.yml, docs/developing-evener/tutorial-tours.md, docs/product/html-viewer.md, make/testing.mk
- **Proof:** Decisions for Jesse, below.

Not in the net: the misplaced-test moves in `package-boundaries-hub-5` (15 functions, about 570 lines) are a zero-net chore. Four of them, the `TestValidateLaunchPath*` copies, are deleted in step 8 instead of moved.

## Decisions for Jesse

1. **Should a hub without an operation store still accept host mutations?** Production never runs that way (`hub_startup.go:825`). I recommend no, after step 30 converts the tests. That would also remove the mode those tests rely on.
2. **Opt-in checks.** I recommend scheduling the HTML viewer browser test, running the first-provider tutorial in the docs job, and one scheduled container run of the SSH pipeline. The other choice is to say plainly that they are manual. The seven SSH files hold 3,747 lines; apart from some host-free unit tests in them, no lane runs them.
3. **Cleanup-helper tests (root-rest-2-1, about 1,000 lines).** I recommend deleting them after the replacement table lands. The cost is that kill timing and evidence retention are then exercised only by opt-in SSH checks.
4. **Three harness tests in root-rest-1-7.** `e2e_manager_stop_test.go:471` boots two hub stacks to prove cleanup never kills a foreign process; `daemon_retirement_e2e_test.go:1524` boots a daemon to prove the helper exits with its fixture; `e2e_manager_completion_test.go:9` tests a transcript parser. I recommend keeping the first two, since they guard this machine against stray kills and orphans, and deleting the third, since default live-stack tests already call that parser.
5. **Five fixture-isolation tests in `app_rpc_test.go`.** Keep them until the parallel question is settled.

## Leave alone

- **The crash matrix, operation-worker exits tables, reconnect boots and gate tests.** They are the model for the rest.
- **Every older-daemon, older-hub and persisted-state migration test**, including the legacy `hub.toml` section boot. Rulings protect them.
- **Fault-injection tests over `afero`** in hubcore and hostops.
- **Pairs that look alike but pin different branches:** `app_host_deploy_test.go:2857` and `:3291`; `app_host_manage_readd_race_test.go:34`; the three interleaved page-fit tests at 1061, 1127 and 1190; `TestHubUpgradeClassifiesUncachedDaemonOwnership`; `custody_arms_test.go:300`; the byte-identical re-add rows in sshconn; keybindings against transcript display; the reflection test at `app_fork_capabilities_test.go:708`.
- **`FuzzBuildTree`, `FuzzHubcorePersistFS`, `FuzzAppWireDispatch`, `FuzzWebHandler` and the `FuzzHubReplay` targets.** These are real.
- **The credential-probe transitions and tutorial oracles.** Each case is a distinct transition. Share setup only.
- **Checks on supplied values** (paths, keys, ids, and secrets that must not appear). They are not copy.
- **Tiny one-topic files.** Merge only the ones a step names.

## Double counts removed

| Finding | Slice net | Counted | Reason |
| --- | ---: | ---: | --- |
| internal-hubcore-appsource-2-1 | -330 | 0 | same change as hubcore-appsource-1-1 |
| app-host-a-22 | +45 | 0 | parallelism waits for a measurement |
| app-rpc-21 | +110 | 0 | parallelism waits for a measurement |
| app-rest-16 | +170 | 0 | parallelism waits for a measurement |
| root-rest-1-18 | +35 | 0 | parallelism waits for a measurement |
| root-rest-2-13 | -115 | -65 | app_mcp_oauth sites are in app-rest-6 |
| root-rest-3-1 | -90 | -60 | script builder is counted in root-rest-1-10 |
| app-threads-relay-auth-1-7 | -400 | -360 | relay_stop echo leases are in app-rpc-7 |
| app-rpc-11 | -150 | -125 | the relay helper tests go with app-rpc-10 |
| app-threads-relay-auth-2-12 | -200 | -140 | begin/persist/finish staging is in threads-relay-auth-1-6 |
| root-rest-3-12 | -130 | -100 | stopped-lock seeding is in threads-relay-auth-1-6 |
| app-threads-relay-auth-2-1 | -250 | -200 | restart seams overlap root-rest-3-10 |
| app-host-a-8 | -200 | -150 | about 50 lines are the Restart call from app-host-a-7 |
| app-host-b-2 | -200 | -170 | overlaps app-host-b-3 and app-host-b-13 |
| app-rest-13 | -100 | -40 | most sites are rewritten by app-rest-1, 3, 8, 17 |
| app-threads-relay-auth-1-20 | -10 | 0 | wire-code helper retirement is in app-rest-13 |
| internal-hubcore-appsource-1-7 | -120 | -80 | cited sites go with appsource-1-10 and 1-11 |
| root-rest-3-9 | -60 | -45 | splitProviderModel tests are in root-rest-3-4 |
| app-threads-relay-auth-1-12 | -115 | -95 | app_auth_test.go:1556 is merged by threads-relay-auth-1-15 |
| root-rest-1-15 | -70 | -50 | doc_serve sites also fold under root-rest-1-4 |
| internal-rest-9 | -320 | -280 | some fakes disappear with internal-rest-10 |
| internal-rest-8 | -300 | -260 | some scaffolding disappears with internal-rest-5 |

These are judgment calls from the verifiers' overlap notes, not measurements.

The cross-cutting reports count some of the same lines: app-rpc-10, app-rest-15, threads-relay-auth-2-16 and 2-1, hubcore-appsource-1-1 and internal-rest-4, -1,110 in total here. When areas are summed, count them in one place.

## Not verified

- The high-severity items above were opened in code. Medium and low findings rest on the slice verifiers' reading.
- About 60 files in root-rest-1, 60 in root-rest-2, a similar share of root-rest-3 and app-rest, and about 24 in threads-relay-auth-2 were only listed or searched, not read. Expect more of the same there, but no claim is made.
- No per-test timing for the hub existed, so runtime effects come from constants in the code.

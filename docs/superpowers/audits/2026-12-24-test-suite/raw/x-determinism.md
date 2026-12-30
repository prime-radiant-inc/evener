# x-determinism: waits, clocks, seams, process state and serial tests

Cross-cutting slice, read at e07fce9ff7 (2026-12-24). Nothing was built or run. Every count comes from a static scan or grep. Net line figures are estimates.

## Health

The rules are good and the primitives exist (`testing/synctest`, `internal/testwait`), but adoption is partial and the gaps are measurable. Half of all Go tests run serially for no reason visible in the code: 15,036 of 30,200. Process state explains only about 3,200. The Go suite hand-writes 1,253 channel hang guards because `testwait` can poll but cannot receive, and 394 guards across all Go tests allow two seconds or less. A handful of tests decide pass or fail by elapsed time. Package variables swapped by tests number 443, and 91 of them are swapped only by fuzz files. Only five flake issues are open, so this is mostly debt and latent flakes, not a burning suite.

## Method and its limits

- **Inventory scan.** A script parsed every tracked `*_test.go`, found top-level `Test` functions, and followed calls through same-package test helpers. It flags `Setenv`, `Chdir`, `...ForTest(ing)`, `slog.SetDefault`, assignments to package variables, `buildinfo` writes, `os.Stdout`/`os.Args`/`http.DefaultTransport` writes, and memory, goroutine or signal calls.
- **Errors go both ways.** The scan does not follow methods, production code, or `Set...` functions without a `ForTest` suffix (for example `shortenCloseCascadeBudget`). It matches names, so a local variable or method sharing a name with a package-level one is a false hit. "No reason" means candidate, not proof.
- **Read closely:** `internal/testwait`, `agent/deadline_audit_test.go`, `agent-test-serial-prefix.md`, both `testmain_scrub_test.go` files, `hubtestenv.go`, and the flake issues #9130 to #9134 and #9243.
- **Read around the cited line:** about 60 sleep, guard and elapsed-time sites. The full list of `time.Sleep` calls was read as grep output only.
- **Sampled or grep only:** all TypeScript. Swift was not opened. Other slices own the per-file detail there.

## Inventory

### Serial tests

| Package | Tests | Serial | Env or cwd | Swaps a package var | No visible reason |
|---|---:|---:|---:|---:|---:|
| cmd/evener-hub | 4,599 | 4,347 | 458 + 15 | 451 | 3,431 |
| agent | 9,483 | 1,866 | 209 + 9 | 107 | 1,446 |
| cmd/evener | 894 | 851 | 404 + 12 | 181 | 319 |
| hub internal/hubcore | 692 | 609 | 10 | 30 | 557 |
| agent/execenv | 936 | 601 | 38 | 170 | 376 |
| server | 634 | 592 | 0 | 37 | 553 |
| internal/plugins | 598 | 565 | 12 + 7 | 128 | 424 |
| hub internal/appsource | 550 | 476 | 0 | 0 | 475 |
| appwire | 476 | 439 | 1 + 1 | 1 | 435 |
| agent/sandbox | 525 | 375 | 9 + 3 | 23 | 340 |
| hub internal/sshconn | 384 | 367 | 5 + 2 | 0 (43 write `buildinfo`) | 321 |
| llm | 865 | 356 | 6 | 26 | 320 (302 are held by a replay fuzz target) |
| internal/transcriptindex | 271 | 244 | 0 | 34 | 207 |
| internal/appserver | 246 | 244 | 0 | 0 | 243 |
| All packages | 30,200 | 18,223 | 1,561 + 74 | 1,444 | 15,036 |

Columns overlap, because one test can have several reasons. 87 of the no-reason tests use synctest.

### Waits and clocks

| Pattern | Count | Where most sit |
|---|---:|---|
| `time.Sleep` in Go tests | 317 (250 in functions that do not use synctest) | hub 88, agent 47, cmd/evener 31 of the 250 |
| Deadline plus sleep poll loops | 108 loops, 1,121 lines | hub 41, agent 17, cmd/evener 17 |
| `select` arms on `time.After` that fail the test | 1,280 | 394 allow 2s or less, 290 allow 1s or less |
| `time.After` used as a "nothing happened" window | 159 | hub 56, agent 23, cmd/evener 15 |
| Comparisons against elapsed time | 64 grep hits | about a dozen are false or intended |
| `testing/synctest` files | 78 | hub 23, agent 13 |
| Files using `testwait` | about 160 | agent 51, hub 33, cmd/evener 32 |
| Real non-zero `setTimeout` sleeps in TS tests | 51 | web 41, native 10, client 0 |

### Open flake issues

| Issue | Cause | Covered by |
|---|---|---|
| #9130 TestRoundTimings_Emitted | Interval shorter than a clock tick | Finding 5 |
| #9243 voice answer still shows pending | One read right after an event that does not promise the state | Finding 6 |
| #9131, #9132 live seatbelt tests | Host git config and Go telemetry leak in | Finding 14 |
| #9133, #9134 vitest stalls on macOS | Host load and filesystem metadata delay | Not a suite defect to fix here |

## Findings

### x-determinism-1. Four wait-bound packages run almost fully serially (high, slow, net about +1,200)

In these packages the checked-in budget shows wall time far above CPU time, so tests are waiting, not computing. That is where `t.Parallel()` pays.

| Package | Wall budget | CPU budget | Serial tests | No visible reason |
|---|---:|---:|---:|---:|
| hub internal/sshconn | 130.62 | 53.38 | 367 of 384 | 321 |
| internal/transcriptindex | 129.97 | 66.5 | 244 of 271 | 207 |
| internal/plugins | 67.48 | 15.21 | 565 of 598 | 424 |
| hub internal/hostops | 22.93 | 9.16 | 249 of 281 | 247 |

Source: `testing-budget.json:66,68,152,228,230,320` and the hostops rows. sshconn production code declares no mutable package variable; its only process-wide input is `buildinfo` (Finding 8). transcriptindex has ten hook variables, used by 34 serial tests.

**A fact that makes this safer than it looks:** Go finishes every serial test before it releases a parallel one. A serial test that swaps a seam and restores it in `Cleanup` cannot overlap a parallel test. So seams do not have to be removed first.

**Plan.** One PR per package, sshconn first. Mark the no-reason tests, following helpers. Prove it with repeated `-race -count` runs, because `agent-test-serial-prefix.md` records a sweep that passed once and then failed 2 of 12 runs. Second tier after that: hubcore, appsource, appserver, server and apptranscript (2,089 more candidates). No test is removed.

**Do not sweep the hub or `agent` for speed.** Both already run as several processes, and the agent study found 25 well-chosen tests bought the same gain as 340.

### x-determinism-2. `testwait` has no receive, so 1,253 channel guards are written by hand (high, missing-kit, net about -5,000)

The shape is `select { case <-ch: case <-time.After(N): t.Fatal(...) }`. In the root and agent modules there are 1,253 two-arm copies totalling 8,852 lines. In 771 of them the success arm is empty. Largest: agent 370, hub 318, cmd/evener 71, appwire 68, appsource 65, sshconn 58, agent/internal/mcp 55, appserver 51.

At least eight helpers already do the same job, and they disagree:

| Helper | Bound | On timeout |
|---|---|---|
| `awaitSignal`, agent/delegate_messaging_test_helpers_test.go:236 | shared budget | `Errorf` |
| `waitForTestSignal`, agent/job_watch_test.go:87 | shared budget | `Fatalf` |
| `awaitSignal`, agent/mcpauth/oauth_helpers_test.go:160 | shared budget | `Fatalf` |
| `awaitProbeSignal`, agent/mcpprobe/mcpprobe_test.go:435 | shared budget | `Fatalf` |
| `waitForMCPSignal`, cmd/evener/mcp_test.go:197 | shared budget | `Fatalf` |
| `awaitProvisionSignal`, cmd/evener-hub/app_host_provision_run_test.go:100 | shared budget | `Fatalf` |
| `awaitClosed`, server/thread_history_queue_test.go:62 | `historyTestWait` | `Fatalf` |
| `waitNavigationSignal`, cmd/evener-hub/navigation_publisher_test.go:21 | one second | `Fatalf` |

**Plan.** Add one function to `internal/testwait`: `Recv(t, what, ch)`, generic over the element type, returning the value and bounded by `BudgetOrCeiling` so it works inside a synctest bubble. Convert package by package. Keep `awaitSignal`'s `Errorf` form for provider goroutines, where `Fatalf` is not allowed. `llm` and `auth` stay out, because testing.md says they cannot import `testwait` without a new module edge.

### x-determinism-3. 394 hang guards allow two seconds or less (high, flaky-risk, net 0 once Finding 2 lands)

testing.md sets one 30-second ceiling because a tight bound turns load into a failure. 290 guards allow one second or less. The hub has 183 of the 394, appserver 40, appwire 33, appsource 26.

Worst files by one-second guards: `app_rpc_relay_recovery_test.go` 50, `app_rpc_relay_stop_test.go` 45, `app_relay_test.go` 23, `appwire/client_test.go` 10, `navigation_service_test.go` 9.

The same file shows the cost. `expectRelayResync` (`app_rpc_relay_recovery_test.go:2312`) waits one second. Its sibling `awaitRelayResync` (:2344) had to grow a race-only floor after issue #2977, plus two tests of that floor. Closed flakes #8643, #9063 and #9064 were also deadlines expiring under load.

**Plan.** Convert these first when adopting `Recv`. Then delete `relayResyncTimeout`, its build-tagged floor and its two tests.

### x-determinism-4. Tests that decide by elapsed time (high, flaky-risk, net about -60)

testing.md: "A test also never asserts elapsed wall-clock time as its oracle." 64 comparisons exist (full list in the appendix). The ones to fix first:

| Site | Problem | Replace with |
|---|---|---|
| agent/internal/hooks/hooks_test.go:428 | Two 100 ms hooks must finish within 350 ms. The comment says serial takes about 200 ms, so **serial execution passes** | A barrier: each hook waits for a file the other writes |
| internal/schedule/cron_test.go:461 | A ten-year lookup must finish in 200 ms | Count steps, or rely on the result check beside it if a walk is shown to time out |
| internal/acpclient/launch_error_test.go:662 | Close must take under 300 ms against a 500 ms grace | A signal that the grace timer was not armed |
| hub internal/hubcore/prober_pool_test.go:188 | A probe must finish in 900 ms over a real socket | Assert the close handshake was not awaited |
| agent/session_close_warning_test.go:292 | One-second bound on a 20 ms grace | synctest |
| cmd/evener/serve_acp_delegation_lifecycle_test.go:449, :461 | Waits out a real five-second clamp and requires 4 to 8 seconds | Unit-test the clamp under synctest, keep one wiring check |
| auth/openai/device_test.go:528 | Sub-second login | Count polls |

Lower-bound checks and loose tripwires (10 seconds or more) are lower priority.

### x-determinism-5. Round timings mix two clocks, which is why #9130 flakes (medium, flaky-risk, net about +10)

`agent/session_model_call.go:194-200` starts the interval with `s.sclock().Now()` and ends it with `time.Since`. The same mix is at :169/:213, :216/:225, :228/:474 and :477/:683. With an injected clock the durations mean nothing, so no test can control them. `agent/round_timings_test.go` then requires `ToolDefs > 0` for work that only copies two cached fields, and a coarse clock tick makes that zero.

**Plan.** End each interval with `s.sclock().Now().Sub(start)`. Drive the test with a clock that advances on each read, and keep the positive-duration and phase-sum checks. Mutation: drop one phase from the subtraction; the phase-sum check must fail. `session_stream.go` (6) and `session_lifecycle.go` (8) also call `time.Since`; check them for the same mix.

### x-determinism-6. The #9243 voice test reads once after an event that does not promise the state (medium, flaky-risk, net about +5)

`cmd/evener-hub/e2e_voice_questions_test.go:105-112` waits for the next model request, reads the thread once, and requires the pending question to be cleared. It joins three conditions in one failure message, so the log cannot say which failed.

**Plan.** Settle the product question first: is the answer meant to clear the question before the request is sent? If yes, this is a client-visible race and the test is right. If no, wait with `testwait.UntilSeen` and print the three values. I did not trace the production order, so this is not reported as a defect.

### x-determinism-7. Sleeps stand in for "the goroutine has reached the wait" (medium, weak-oracle, net about -40)

These do not usually flake. They pass when the thing under test never happened.

- **Credential and instance locks:** `app_auth_test.go:1756`, `:1889`, `app_auth_gcpadc_test.go:158`, `app_instances_test.go:2243`, `:2387`, `:3362`. Each holds a lock, starts a call, sleeps 100 ms, renames, then unlocks. If the call has not started within 100 ms, a check made outside the lock also sees the rename and the bug passes.
- **Cancel before start:** `agent/session_awaiting_test.go:68` and `:236` sleep 50 ms and cancel. The adapter could signal that the request arrived.
- **Inline waits:** `agent/delegate_inline_test.go:2095`, `:2159`.
- **Others:** `appsource/remote_hub_admin_test.go:1154`, `internal/plugins/locks_test.go:202`, `internal/plugins/doctor_test.go:170`.

**Plan.** Where a fake is already in the path, close a channel from it. For the hub locks, use the pattern testing.md prescribes: one nil-in-production hook that fires when a caller is about to wait, as sshconn's `gateHook` does (`manager_test.go`). Synctest does not help here, since a goroutine blocked on a mutex is not durably blocked. Mutation: move each check outside its lock; the test must fail every time.

### x-determinism-8. Saving and restoring package variables is written out by hand, with nothing to stop a parallel test racing (medium, missing-kit, net about -1,000)

Tests make 1,618 assignments to 443 production package variables. 533 are the exact three-line save, set, restore shape on one variable; a looser match finds about 1,100. Largest: hub 221, plugins 67, agent 40, execenv 39, cmd/evener 39. `buildinfo` adds 97 write lines in sshconn (59) and the hub (38). No shared helper exists; `stubGrepRetainedBytes` (`agent/execenv/grep_truncation_test.go:100`) is a one-variable example.

Nothing prevents misuse. `TestRunRankScoreEndToEnd` (`tools/tool-fluency/cmd/evener-fluency/rank_test.go:341`) calls `t.Parallel()` and then swaps `os.Stdout` through `captureStdout` (`prose_stats_test.go:411`).

**Plan.** One generic helper, `Swap(t, &v, value)`, in a small internal package beside `testwait`. It should call `t.Setenv` on a private name first: Go panics when that is used in a parallel test, so misuse fails at once instead of racing. That gives the enforcement testing.md says no lint can provide. It has far more than three callers and deletes two lines per use.

### x-determinism-9. 91 production seams are swapped only by fuzz files (medium, dead-code, net about -120 production lines plus branches)

Of 443 seams, 91 are assigned only in files with "fuzz" in the name, and 125 only in files with a fuzz or coverage label. 153 are assigned in a single file. plugins has 21 of 50, execenv 15 of 53, agent 11 of 53, cmd/evener 10 of 33. The list is in the appendix.

The settled ruling prunes coverage-wave files. AGENTS.md says a test-only seam needs a behavior test that cannot reach the failure another way. When a pruned file was a seam's last user, the seam must go in the same PR, or it stays as indirection nobody uses.

**Plan.** Add a step to each prune PR: for every seam the deleted file assigned, grep for other writers, and inline the call when there are none. Keep a seam when a kept test drives a real fault through it. The scan sees assignments only, so check for address-taking before deleting.

### x-determinism-10. The agent deadline audit enforces a comment, not a wait (medium, over-testing, net about -1,400)

`agent/deadline_audit_test.go` is 476 lines: one scan plus 21 tests of the scan. It fails a bare duration unless a `TRIPWIRE:` comment is near it.

- **It costs prose.** The agent package carries 493 such comment blocks, 1,013 lines, mostly restating that the work is in-process.
- **It misses the real hazard.** `TestDeadlineAuditIgnoresSleep` pins that `time.Sleep(5 * time.Second)` passes. Naming the duration also passes; `hubWatchTestHangGuard` is five seconds (`job_watch_hub_outage_test.go:17`).
- **It covers one directory.** The hub, with the most short guards, is not scanned.

**Plan.** After Finding 2 converts the agent package, few bare bounds remain. Then delete the audit and the comments attached to converted guards. **This needs Jesse's yes.** Q11 says gate tooling stays. The audit is not in Q11's list, and #7420 later retired the similar sleep, copy and error-string audits, but it is close enough to ask. If the answer is no, keep the scan and drop only the comments that conversion makes redundant (about -900).

### x-determinism-11. Tests of test helpers (low, over-testing, net about -200)

testing.md: "Never test test-only helpers." Examples outside the deadline audit:

- `TestWaitForTestFileWaitsForContent`, agent/execenv/detach_test.go:420
- `TestAwaitRelayResyncWaitsPastTheRequestedBound` and `TestRelayResyncTimeout`, app_rpc_relay_recovery_test.go
- `TestWaitForTestSignalReportsBeforeTheBinaryDeadline` and `TestAwaitSignalReportsBeforeTheBinaryDeadline`, agent/job_watch_test.go. Each re-runs the test binary under a five-second limit.
- `TestGateHookHookBeforeArmFailsLoudly`, sshconn/manager_test.go

**Plan.** `internal/testwait/testwait_test.go` already proves the deadline rule once, in `TestGiveUpReportsBeforeTheTestDeadline` and `TestGiveUpStopsAtTheCeiling`. Delete the copies as their helpers move to `testwait`. Mutation: make `budgetAt` ignore the deadline; the testwait test must fail.

### x-determinism-12. Test environment isolation exists three times, and two tests read source text to police it (medium, duplicate-helpers, net about -130)

`productEvenerEnvVars` and its retired-name list are identical in `cmd/evener/testmain_test.go:22-41`, `cmd/evener/internal/launchcheck/testmain_test.go:14-33` and `cmd/evener-hub/internal/hubtestenv/hubtestenv.go:193`. The Go cache pinning and HOME/XDG redirect are also repeated. The CLI cannot import the hub's copy because it sits under the hub's `internal`.

`cmd/evener/testmain_scrub_test.go` and its launchcheck twin (35 lines each) open `testmain_test.go` and check that it contains `envvars.All()`. A comment would satisfy them.

**Plan.** Move `hubtestenv` to `internal/testenv` in the root module and use it from all three TestMains. Delete both source-reading tests. Survivor: `TestRedirectClearsRetiredHubAddr` moves with the package, and the hub keeps `TestHostEvenerEnvNeverReachesTheTestEnvironment`. Mutation: skip one product variable in the scrub; a survivor must fail. If neither does, add that row first.

### x-determinism-13. Environment variables are the largest hard blocker in the CLI and hub (medium, slow, net about -60)

1,561 serial tests reach `Setenv`, which Go forbids in parallel tests. A few helpers account for most:

| Helper | Serial tests that reach it |
|---|---:|
| `newACPMCPFixture`, cmd/evener/serve_acp_mcp_descriptor_test.go:48 (sets seven variables) | 136 |
| `liveStackBinariesBuild`, hub e2e_turn_control_test.go | 116 |
| `clearProviderKeysFromEnvironment`, hub app_auth_credentials_test.go:184 | 55 |
| `acpTestHost`, hub acp_launch_test.go:22 (sets `XDG_STATE_HOME`) | 50 |
| `hermeticInfraEnv`, agent sandbox_infra_test.go | 41 |
| `endpointTestRoot`, hub endpoint_test.go | 38 |

The hub reads the state root from the environment in the middle of request handling: `userdirs.DefaultStateRoot()` at `app_harness_admin.go:74,210,244,287`, `app_harness_options.go:33`, `app_harness_probe.go:43`, `app_models.go:766,797`, `harness_launch_diagnostic.go:22` and `spawn.go:845`. Tests must therefore change the process to choose a root.

**Plan.** Resolve that root once at startup into the hub's config and pass it down, as `UserConfigRoot` already is (`hub_startup.go:777`). A comment at `app_rpc.go:1034` says the default state root is used on purpose whatever `hub_state_root` says, so keep that value and change only where it is read. Do this for code health; the speed gain is small because the hub is sharded. Leave the CLI fixture alone, since it starts real child processes.

### x-determinism-14. Opt-in macOS sandbox tests depend on the host's git and Go state (low, flaky-risk, net about +15)

Open issues #9131 and #9132 describe `agent/sandbox/seatbelt_live_test.go`. They run only with `EVENER_SEATBELT_LIVE=1`. #9131 needs care: running against the real global git config is deliberate, by a recorded ruling.

**Plan.** For #9132, give the confined `go test` its own telemetry directory. For #9131, skip with a named reason when the host config points at a path restricted mode denies, and keep the real-config run elsewhere.

### x-determinism-15. "Nothing happened" is proved by waiting in Go tests (medium, weak-oracle, net 0)

159 `select` windows plus a set of sleeps wait 10 to 250 ms and then check for silence. testing.md, "Prove a Wait with a Signal, Not a Window", explains why this passes on a loaded host with broken code.

Clear cases: `server/notification_wake_test.go:67` and `server/pending_user_input_wake_test.go:82` (250 ms each); `app_host_admin_test.go:1105`, `:1647`, `:1709`, `:2175`, `:2219`; `agent/job_notify_test.go:723`; `cmd/evener/serve_retirement_test.go:452`; `internal/appserver/websocket_worker_cap_test.go:510`. The voice end-to-end tests are the slowest: `e2e_voice_stop_recovery_test.go` polls for silence for 0.5, 3 and 2 seconds and sleeps 3 seconds inside a hook.

**Plan.** Use synctest when everything is in-process, because `synctest.Wait` proves quiet exactly. `app_host_admin_synctest_test.go` already does this for the same subject. Its three tests are split from their bodies only to dodge the sleep audit, which #7420 deleted, so fold them back. Otherwise send a later marker event through the same channel and assert it arrives first. Convert where a slice PR already touches the file.

### x-determinism-16. 108 private poll loops remain after `testwait` landed (medium, duplicate-helpers, net about -800)

108 loops pair a deadline with `time.Sleep`, 1,121 lines in all. testing.md says not to write one. Files with the most: `scripts_merge_enqueue_unix_test.go` (5), `app_host_admin_test.go` (5), `serve_tool_result_cleanup_unix_test.go` (4), `e2e_voice_stop_recovery_test.go` (4), `e2e_control_without_turn_ids_test.go` (4), `app_host_pipeline_container_e2e_test.go` (4). File-appears and process-gone helpers are rewritten in at least seven places, for example `agent/internal/hooks/command_runtime_ownership_unix_test.go:115-148`, `cmd/evener-hub/spawn_nice_linux_test.go:135` and `scripts_merge_enqueue_unix_test.go:392,406`.

**Plan.** Replace each with `testwait.Until` or `UntilSeen`. Leave loops that run in a child process, such as `serve_acp_delegation_helpers_test.go:125,140`, which have no `testing.T`. No new helper is needed.

### x-determinism-17. The agent parallel rule has slipped, and its reference doc is stale (low, docs, net about -100)

testing.md says every agent test is parallel unless it reaches process state, and that the reason is stated when not visible. 1,446 agent tests are serial with no visible reason, and a scan of the lines around them finds a stated reason for 15. 691 existed by name when the September conversion (#2428 to #2431) finished; the rest came later. Large ones: `delegate_resource_supervision_test.go` 78, `session_attention_test.go` 64, `delegate_resource_runtime_test.go` 41.

`docs/developing-evener/agent-test-serial-prefix.md` still says 410 serial tests, and names `TestDispose_Depth2Cascade_SharedBudget`, which no longer exists.

**Plan.** Cut the doc to its three lasting lessons: the serial prefix, helper-reached state, and repeated runs before merging. Let the per-area slices mark their own files. This matters mainly for the race lane; do not promise a wall-time gain in the sharded gate.

### x-determinism-18. Web tests sleep on the real clock (medium, slow, net about -40)

41 non-zero real sleeps in web tests and 10 in native; the shared client has none. `useFindInSession.test.tsx` has 12, including 1,700 ms at :900 and 2,000 ms at :1612 and :2186, which outlast the hook's 1,500 ms settle window (`SETTLE_WINDOW_MS`, line 163 of the hook). `useTranscript.test.ts:1649` and `:1736` wait 1,500 ms.

**Plan.** Use fake timers and advance past the named window. The file already calls `useFakeTimers` five times. Mutation: make the hold release early; the "no fetch" check must fail. The web slices own the per-file work.

## Not proposed

- **A new sleep or serial-test lint.** #7420 retired the sleep ratchet on purpose, and testing.md explains why a parallel lint cannot be sound.
- **A mass `t.Parallel()` sweep of the hub or agent.** See Finding 1.
- **Rebaselining budgets to hide slow packages.** Budgets should fall after Finding 1, measured on CI.

## Already covered by area slices

- `FuzzRootScenarioReplay` holds 302 `llm` tests serial: llm-1-1 and llm-3-1.
- `llm` registrations that panic under `-count=2`: llm-1-7.
- `acpinstall` sleeps 1.1 seconds twice to outlast a one-second window: go-rest-2-17.
- A unit test signals process group 9999: go-rest-1-1.

## Recommended sequence

1. **Add `testwait.Recv` and `Swap`** (2, 8), each with one package converted to prove the shape.
2. **Fix the wrong or flaky oracles** (4, 5, 6). Small and independent.
3. **Convert short guards** (3) in the hub, appserver, appwire and appsource, with the poll loops (16) in the same files.
4. **Go parallel in the wait-bound packages** (1), sshconn first, after `buildinfo` writes use `Swap`.
5. **Share the environment kit** (12), then the state-root change (13).
6. **Prune seams with the coverage files** (9), and the helper tests (11) and serial-prefix doc (17).
7. **Ask about the deadline audit** (10) once the agent package uses `Recv`.
8. Findings 7, 14, 15 and 18 go with whichever area PR opens the file.

## Appendix A. Seams swapped only by fuzz files (Finding 9)

- `agent` (11): `atifMkdirAll`, `atifWriteFile`, `builtinAgentsFS`, `coreToolNamesHasSchema`, `coreToolNamesMkdirTemp`, `detailedStatusMCPServers`, `encodeTranscriptJSON`, `historicalJobsStat`, `newSessionStreamAccumulator`, `outlineBudgetChars`, `outlineMarkerReserve`
- `agent/doctor` (1): `doctorUserHomeDir`
- `agent/execenv` (15): `grepReadFile`, `osVersionOnce`, `osVersionOutput`, `osVersionValue`, `processExitCode`, `secureClose`, `secureOpenat2`, `secureRandRead`, `secureRenameat`, `secureWrite`, `splitEditLines`, `splitPathComponents`, `streamAfterTimer`, `venvCandidateDirs`, `wrapperWithPolicy`
- `agent/plugin` (5): `pluginDiscoverAgents`, `pluginDiscoverHooks`, `pluginDiscoverMCP`, `pluginReadDir`, `pluginStat`
- `agent/provider` (1): `profileJSONMarshal`
- `agent/sandbox` (5): `bwrapStat`, `gitWalkDir`, `probeUserHomeDir`, `resolveAbs`, `sessionScratchReadDir`
- `agent/schema` (1): `marshalSessionMeta`
- `appwire` (4): `decodeFrame`, `marshalLaunchConfig`, `readWebSocket`, `unmarshalMessageFrame`
- `auth/openai` (4): `authMarshal`, `callbackListen`, `marshalDeviceRequest`, `randomRead`
- `cmd/evener` (10): `isHeadlessLoginAction`, `openAIDeviceLoginServiceFactory`, `openAIExecCommand`, `openAILoginServiceFactory`, `openAILogoutAction`, `openAIRuntimeGOOS`, `openAIStoredAuthServiceFactory`, `parsePluginMarketplaceSource`, `runSandboxLine`, `selfUpdateUpgrade`
- `cmd/evener-hub` (4): `httpRecorderMarshal`, `hubRunMain`, `newPluginAutoUpgradeTicker`, `pluginAutoUpgradeTick`
- `internal/plugins` (21): `doctorAcquireLock`, `doctorReadDir`, `doctorRemove`, `doctorStat`, `gcReadDir`, `gcRemoveAll`, `gitStdout`, `installFetchSource`, `installLoadRegistry`, `installManifestVersion`, `installParseCatalog`, `lockNow`, `manifestMarshal`, `manifestMkdirAll`, `manifestWriteFile`, `marketplaceGitSparseClone`, `marketplaceMarshalIndent`, `marshalRegistry`, `sourceGitClone`, `sourceGitHeadSHA`, `sourceStat`
- `llm` (3): `apiLogMarshalRecord`, `streamGenerateAccumulatedResponse`, `streamGenerateObjectStart`
- `tools/tool-fluency/cmd/evener-fluency` (6): `exitProcess`, `runnerMarshalEvent`, `runnerMarshalProbeResult`, `runnerMarshalSummary`, `runnerOpenResultAppend`, `runnerReadTranscript`

## Appendix B. Elapsed-time comparisons (Finding 4)

Grep hits, including the false ones (a synctest case, poll loops and fake-time checks).

- `agent/compaction_hooks_test.go:406` `if elapsed > 5*time.Second {`
- `agent/delegate_close_drain_callerbound_test.go:80` `if elapsed := time.Since(cascadeStart); elapsed >= 30*time.Second {`
- `agent/delegate_send_finalizing_test.go:797` `if elapsed >= 2*time.Second {`
- `agent/execenv/buffered_output_drain_test.go:190` `if elapsed := time.Since(start); elapsed > 5*time.Second {`
- `agent/execenv/capped_output_port_test.go:116` `if dur > 3*time.Second {`
- `agent/execenv/cov_w2conc_streamcommand_test.go:60` `if elapsed := time.Since(start); elapsed < terminateGrace {`
- `agent/execenv/local_test.go:64` `if dur > 3*time.Second {`
- `agent/execenv/local_test.go:101` `if time.Since(start) > 3*time.Second {`
- `agent/execenv/local_test.go:1332` `if dur > 6*time.Second {`
- `agent/fuzz_wv_quiet_watchdog_tick_test.go:75` `wantClaim := elapsed >= delegateQuietWindow`
- `agent/integration_smoke_test.go:394` `if elapsed > 15*time.Second {`
- `agent/internal/codemode/bridge_test.go:981` `if time.Since(start) > 2*time.Second {`
- `agent/internal/hooks/hooks_test.go:428` `if elapsed > 350*time.Millisecond {`
- `agent/internal/mcp/cov_parallel_test.go:139` `if elapsed >= bound {`
- `agent/job_shell_test.go:783` `if time.Since(start) > 3*time.Second {`
- `agent/jobs_test.go:1523` `if time.Since(start) > 6*time.Second {`
- `agent/session_close_warning_test.go:292` `if elapsed := time.Since(start); elapsed > time.Second {`
- `agent/session_tools_codemode_test.go:1190` `if elapsed > 5*time.Second {`
- `agent/session_tools_codemode_test.go:1346` `if elapsed > 5*time.Second {`
- `agent/session_worktree_close_test.go:1178` `if bound := laneCloseReleaseBudget(context.Background()) / 4; elapsed > bound {`
- `agent/session_worktree_orphan_test.go:1383` `return testwait.Budget(t)-time.Since(start) <= time.Second`
- `agent/session_worktree_orphan_test.go:1402` `return elapsed >= delegateActivityPublishInterval, elapsed.Round(time.Millisecond).String()`
- `agent/session_worktree_swap_scratch_unix_test.go:532` `if elapsed := time.Since(started); elapsed > 5*time.Second {`
- `agent/transcript_test.go:1714` `// This Record must trigger a periodic sync (time.Since(lastSync) > 50ms).`
- `auth/openai/device_test.go:528` `if elapsed > time.Second {`
- `cmd/evener-hub/app_harness_probe_test.go:167` `if tc.mode == "hang" && time.Since(start) > 8*time.Second {`
- `cmd/evener-hub/app_host_probe_test.go:263` `if elapsed := time.Since(start); elapsed > 5*time.Second {`
- `cmd/evener-hub/app_host_remnants_test.go:1796` `if time.Since(start) > 30*time.Second {`
- `cmd/evener-hub/app_update_deadline_test.go:37` `if elapsed > 30*time.Second {`
- `cmd/evener-hub/app_update_deadline_test.go:61` `if elapsed > 30*time.Second {`
- `cmd/evener-hub/e2e_model_switch_test.go:123` `if time.Since(goneAt) > 30*time.Second {`
- `cmd/evener-hub/e2e_resume_prompt_midturn_test.go:93` `if time.Since(killedAt) > 30*time.Second {`
- `cmd/evener-hub/e2e_resume_prompt_test.go:91` `if time.Since(goneAt) > 30*time.Second {`
- `cmd/evener-hub/internal/hubcore/prober_pool_test.go:188` `if elapsed := time.Since(start); elapsed > 900*time.Millisecond {`
- `cmd/evener-hub/internal/sshconn/manager_test.go:2542` `if elapsed := time.Since(start); elapsed > 2*time.Second {`
- `cmd/evener-hub/manager_readiness_interruption_test.go:588` `if elapsed := time.Since(started); elapsed < 2*time.Second {`
- `cmd/evener-hub/spawn_test.go:344` `if elapsed := time.Since(started); elapsed >= staleSpawnBudget {`
- `cmd/evener-hub/spawn_test.go:616` `if elapsed := time.Since(started); elapsed >= spawnStopGrace {`
- `cmd/evener/run_ask_responder_timeout_test.go:36` `if elapsed > bound {`
- `cmd/evener/serve_acp_delegation_lifecycle_test.go:449` `if elapsed := time.Since(began); elapsed > 2*time.Second {`
- `cmd/evener/serve_acp_delegation_lifecycle_test.go:461` `if elapsed < 4*time.Second || elapsed > 8*time.Second {`
- `cmd/evener/serve_acp_delegation_stop_shutdown_test.go:725` `if elapsed := time.Since(started); elapsed >= 4*time.Second {`
- `cmd/evener/serve_acp_delegation_stop_shutdown_test.go:749` `if elapsed := time.Since(started); elapsed >= 4*time.Second {`
- `cmd/evener/serve_retirement_test.go:304` `} else if time.Since(settledSince) >= settleHold {`
- `cmd/evener/serve_verbose_e2e_test.go:291` `} else if time.Since(lastClimb) >= verboseE2EStallWindow {`
- `execsupport/valueexpr/timeout_hardbound_linux_test.go:119` `if elapsed := time.Since(start); elapsed > 5*time.Second {`
- `execsupport/valueexpr/timeout_hardbound_linux_test.go:160` `if elapsed := time.Since(start); elapsed > commandTimeout+drainGrace+time.Second {`
- `gatebounded_test.go:115` `if elapsed > 12 {`
- `gatebounded_test.go:168` `if elapsed >= 4 {`
- `internal/acpclient/launch_error_test.go:450` `if elapsed < 400*time.Millisecond || elapsed > 10*time.Second {`
- `internal/acpclient/launch_error_test.go:481` `if elapsed := time.Since(begin); elapsed > 10*time.Second {`
- `internal/acpclient/launch_error_test.go:662` `if elapsed := time.Since(begin); elapsed > 300*time.Millisecond {`
- `internal/acpprofile/version_test.go:40` `if elapsed := time.Since(start); elapsed > 4*time.Second {`
- `internal/devtool/procgroup/procgroup_test.go:157` `if elapsed := time.Since(start); elapsed < 200*time.Millisecond {`
- `internal/devtool/procgroup/procgroup_test.go:182` `if elapsed := time.Since(start); elapsed > 25*time.Second {`
- `internal/plugins/locks_test.go:214` `if elapsed := time.Since(start); elapsed > 2*time.Second {`
- `internal/plugins/marketplace_migration_test.go:434` `if elapsed := time.Since(start); elapsed > 2*time.Second {`
- `internal/plugins/marketplace_migration_test.go:499` `if elapsed := time.Since(start); elapsed > 2*time.Second {`
- `internal/plugins/updates_test.go:749` `if elapsed := time.Since(start); elapsed > 5*time.Second {`
- `internal/schedule/cron_test.go:461` `if elapsed := time.Since(start); elapsed > 200*time.Millisecond {`
- `internal/selfupdate/install_rollback_test.go:38` `if elapsed > 30*time.Second {`
- `internal/selfupdate/install_rollback_test.go:442` `if elapsed := time.Since(start); elapsed > 30*time.Second {`
- `llm/provider_idle_body_test.go:74` `if time.Since(start) <= 10*time.Minute {`
- `tools/tool-fluency/cmd/evener-fluency/expect_test.go:57` `if elapsed := time.Since(start); elapsed > 10*time.Second {`

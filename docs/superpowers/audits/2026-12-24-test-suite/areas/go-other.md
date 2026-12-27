# Area report: Go outside the agent module and the hub

Covers `cmd/evener`, `appwire`, `server`, `internal/*`, `llm`, `auth`, the small modules, the `cmd/*` tools, the root package's tests, `tools/*`, `docs-site` and the scripts. Read at `e07fce9ff7`.

Source: 291 verified findings from 13 slices. None was refuted: 162 were confirmed as written and 129 in part; the verifiers' revised plans and sizes are used here. I opened the code behind each high-severity item; the slice auditors and verifiers read the rest. **No tests, builds, coverage runs or mutations were run.** Every size is an estimate in lines, and every "survivor" is a prediction that its PR must prove.

Ids starting `server-` are short for `server-appwire-internalapp-`. PR labels (A1, B1 and so on) are only used to cross-reference this file.

## Health

The behavior tests are good. Typed errors, real daemons and wire peers, an independent projection to check the transcript index, golden resolves, and real git and real processes are the norm. No shipping product defect was found.

Four things drag on it:

1. **Replay and coverage-wave code.** Fuzz targets that ignore their input and call ordinary tests again. They keep production seams alive that nothing else uses, and in `llm` they keep hundreds of tests serial.
2. **Clone families.** One body copied per case, often beside a table or helper that already fits: MCP logout, ask-user outlines, quiet-yield parity, classify, install directories.
3. **Tests of test code.** mergeq's directory-trust checker, the tool-result fixture cleanup, the fakes' accessors, the scrub source scanners.
4. **A small set of tests that cannot fail for what they are named after.** This is the only part that hides bugs, so it goes first.

| Bucket | Net lines |
|---|---|
| Raw sum of the 13 slices | -40,269 |
| Counted twice across slices | +937 |
| Held for Jesse's decision | +2,490 |
| **Work that can start now** | **-36,842** |
| Decisions, if all are taken as recommended | about -2,360 more |

Read -36,842 as an upper-middle estimate. Verifiers cut many of the slice numbers, and rarely raised one.

Several items are also claimed by the cross-cutting reports. The [overlap table](#overlap-with-the-cross-cutting-reports) says who should count them.

## Conflicts between slices, and how I settled them

| Topic | Conflict | Settled as |
|---|---|---|
| llm scenario replay (llm-1-1, llm-3-1) | Same finding, rated medium and high; one says it slows the gate | One item, **medium**. The gate runs `-run '^(Test\|Example)'`, so the replay costs nothing there. The real cost is the serial rule: `FuzzRootScenarioReplay` forbids `t.Parallel()` in everything it calls. |
| Hermetic registry helper (llm-1-11, llm-2-19) | Put it in `transporttest`, or in a new package | New `llm/internal/registrytest`. `llm/registry`'s own tests import `transporttest`, so `transporttest` importing `registry` is a cycle. |
| Receive close modes (server-1-1, server-2-21) | One deletes `TestWebSocketReceiveCloseModes`, naming `appstack_seqfuzz` as survivor; the other deletes most of `appstack_seqfuzz` | **Keep `TestWebSocketReceiveCloseModes`** (`websocket_trace_test.go:397`) and move `exerciseReceiveLoops` beside it. Doing both as written would remove the behavior's only coverage. |
| `admission_uniform_test.go:462` (server-1-11, server-2-5) | Convert it to the fixture, or delete it | Delete. `websocket_worker_queue_test.go:528` covers it. |
| `ScriptedTransport` (server-1-18, x-go-test-kits-11) | Strengthen its test, or delete it | Delete the type, its test and its fuzz file. I confirmed no reference outside the package. |
| Env scrub (evener-cli-1-17, x-determinism-12, x-meta-tests-and-docs-8, x-go-test-kits-7) | `agent/sandbox/sandboxtest`, or a new `internal/testenv` | `sandboxtest`. All three `TestMain`s can import it. Moving the hub's `Redirect` wholesale would change what self-exec children inherit. |
| `testperm` reach (go-rest-1-21, go-rest-2-18, go-rest-4-10) | "Every module may import it" | Root `internal/testperm`. The agent, root and hub packages can use it. `auth`, `llm`, `execsupport` and `identifier` do not depend on the root module and keep their uid checks. |
| `timingbudget_test.go` (go-rest-4-1, package-boundaries-root) | Fold it, or "move it whole" | Fold first, then move what is left. The ruling protects the ratchet, not two copies of its tests. Also keep `TestTimingBudgetRunnerBoundMemberWarnsWhileNamedMemberFails` in shell, as x-meta-tests-and-docs-2 asks. |
| `FirstNonEmpty` test (server-2-13, go-rest-4-5) | Both move it to `envvars` | Move it once, as a small table with a two-non-empty row. |
| `window_test.go:237` (server-2-8, server-2-19) | Its survivor is also being folded | Delete it only after the relabel table keeps the inherited-communicate check. |
| Plugin seams (go-rest-3-4) | The headline can read as "all `install*` and `doctor*` seams" | Only the 32 listed seams. I re-grepped them: 30 are named only by `coverage_*` files and two by no test. `installSaveRegistry`, `installRename`, `doctorCreateTemp` and others have ordinary users and stay. |

No finding argues against a settled ruling. Deleting `cov_*` and replay files, with their registry rows and floors, is what the coverage ruling asks for.

## High-severity items, re-read

| Item | What the code shows | Severity I'd carry |
|---|---|---|
| go-rest-1-1 | `agentshards_coverage_test.go:111` calls `in.add(9999)` after an interrupt. `add` calls `procgroup.Terminate`, which runs `syscall.Kill(-pid, SIGTERM)` and only guards `pid <= 0`. The test then checks an empty slice. If group 9999 exists and belongs to the user, it gets killed. | High |
| llm-2-1 | `TestNestedAnyOfWithAnObjectBranchIsStillRefused` puts every `anyOf` at the root. `StrictExpressible` refuses a root `anyOf` before `anyOfExpressible` runs, so the branch checks could be deleted and the test would pass. | High |
| server-3-1 | `installProjectedMutationCallbacksForTest` supplies "session is closed", "no active turn to queue against" and the drain rules itself. Production accepts an idle queue and an idle drain: `TestQueueWakesAnIdleSessionToRunIt` and `TestDrainWakesAnIdleSessionToDeliverIt` prove it. **Jesse: these tests check mocked behavior.** | High |
| go-rest-4-3 | `TestInstallLockSerializesConcurrentUpgrades` checks final symlinks, which also hold with no lock. `TestUpgradeHonorsCancellationDuringInstall` cancels before calling `Upgrade`, so it never reaches the install. | High |
| go-rest-1-2 | The auth target lists 146 existing tests. The doctor, llmcall, internalcheck and cmdutil targets have the same shape. | Medium. It is waste and hides nothing. |
| go-rest-3-2 | `gh_test.go:24-650` walks ancestry and ACLs for a temp directory. A 499-line test at 1443 checks that walk. | Medium. Large, but hides nothing. |
| go-rest-3-3 | 1,281 lines, 72 tests in `main_gaps_test.go` alone. `TestRewriteRegionBeginMarkerNoLineEnding` says in a comment that validation fails first. `HasFields` and `RuleShape` are tested only here. | Medium. Port those first. |
| go-rest-3-4 | Six tagged files, 1,524 lines, each with one ignored seed. | Medium |
| go-rest-4-1 | 62 shell tests in 1,402 lines. `timingcompare_test.go` drives the same comparer in process in 426, but lacks many of the rows. | Medium, and the port must come first |

## Findings by root cause

Each finding is listed once, under its main cause.

### 1. The test cannot fail for the thing it names

go-rest-1-1, llm-2-1, llm-2-2, server-3-1, go-rest-4-3, server-1-2, server-1-4, server-2-1, server-2-3, server-2-17, server-2-26, server-3-10, server-3-21, llm-1-2, llm-1-5, llm-2-17, evener-cli-1-16, evener-cli-2-13, go-rest-1-3, go-rest-1-5, go-rest-1-23, go-rest-2-4, go-rest-3-5, scripts-docs-python-5, scripts-docs-python-9, scripts-docs-python-10.

The common patterns are an earlier guard that refuses first, a race the test never forces, "any error will do", and a wait satisfied by leftover state.

### 2. Replays, coverage waves, and the seams that serve them

llm-1-1, llm-3-1, llm-3-2, llm-1-3, llm-1-4, llm-1-22, llm-2-7, llm-3-22, server-1-1, server-1-20, evener-cli-1-7, evener-cli-2-6, go-rest-1-2, go-rest-1-4, go-rest-1-22, go-rest-2-6, go-rest-2-11, go-rest-2-12, go-rest-2-13, go-rest-3-1, go-rest-3-3, go-rest-3-4, go-rest-3-17, go-rest-4-2, go-rest-4-9.

Three of these carry real checks that `make test` never runs: 108 launchconfig checks, the installer's platform refusals, and the serve task aggregate, client closer and native cancel/drain wiring. CI's fuzz job does replay them. Convert those before deleting anything.

### 3. The subject is test-only or dead code

evener-cli-1-17, evener-cli-1-19, evener-cli-2-1, evener-cli-2-12, server-1-18, server-2-2, server-2-22, server-3-3, llm-1-18, go-rest-2-8, go-rest-2-20, go-rest-3-2, go-rest-4-7, go-rest-4-15, go-rest-4-23, scripts-docs-python-8.

### 4. One rule proved in several places

evener-cli-1-2, evener-cli-1-3, evener-cli-1-14, evener-cli-1-15, evener-cli-2-2, evener-cli-2-8, evener-cli-2-9, evener-cli-2-11, server-1-3, server-1-6, server-1-9, server-1-10, server-1-12, server-1-13, server-1-15, server-1-19, server-1-22, server-2-5, server-2-6, server-2-14, server-3-4, server-3-5, server-3-11, server-3-15, server-3-16, server-3-17, llm-1-17, llm-2-4, llm-2-12, llm-2-13, llm-2-14, llm-2-15, llm-3-9, llm-3-10, llm-3-18, go-rest-1-7, go-rest-1-10, go-rest-1-15, go-rest-1-16, go-rest-3-8, go-rest-3-15, go-rest-4-1, go-rest-4-4, scripts-docs-python-4, scripts-docs-python-6.

### 5. Clone families that want a table

evener-cli-1-1, evener-cli-1-11, evener-cli-1-22, evener-cli-2-10, server-1-7, server-1-16, server-1-21, server-2-8, server-2-11, server-2-12, server-2-13, server-2-15, server-2-16, server-2-19, server-2-23, server-3-19, llm-1-13, llm-1-14, llm-1-15, llm-1-19, llm-1-20, llm-2-3, llm-3-5, llm-3-6, llm-3-7, llm-3-11, llm-3-12, llm-3-13, llm-3-15, llm-3-16, llm-3-17, llm-3-19, llm-3-21, go-rest-1-6, go-rest-1-9, go-rest-2-3, go-rest-2-7, go-rest-2-14, go-rest-2-15, go-rest-2-16, go-rest-2-22, go-rest-3-10, go-rest-3-11, go-rest-3-14, go-rest-4-6, go-rest-4-8, go-rest-4-12, go-rest-4-21, scripts-docs-python-13.

### 6. Setup rebuilt by hand

evener-cli-1-4, evener-cli-1-8, evener-cli-1-9, evener-cli-1-10, evener-cli-1-12, evener-cli-1-21, evener-cli-2-3, evener-cli-2-4, evener-cli-2-5, evener-cli-2-17, server-1-5, server-1-11, server-1-23, server-2-9, server-2-10, server-2-18, server-2-20, server-2-21, server-3-6, server-3-7, server-3-12, server-3-13, server-3-18, server-3-20, llm-1-8, llm-1-9, llm-1-10, llm-1-11, llm-1-12, llm-1-16, llm-1-25, llm-2-6, llm-2-8, llm-2-9, llm-2-10, llm-2-11, llm-2-18, llm-2-19, llm-3-4, llm-3-20, go-rest-1-14, go-rest-1-17, go-rest-1-18, go-rest-1-19, go-rest-2-1, go-rest-2-9, go-rest-2-18, go-rest-2-19, go-rest-3-7, go-rest-4-10, go-rest-4-14, go-rest-4-16, go-rest-4-18, go-rest-4-20, go-rest-4-22.

### 7. Real clocks, fixed windows and shared host state

evener-cli-1-6, evener-cli-2-7, evener-cli-2-15, server-1-14, server-2-4, server-2-7, server-3-8, server-3-9, llm-1-6, llm-1-7, llm-1-24, llm-2-16, go-rest-1-8, go-rest-1-12, go-rest-1-21, go-rest-2-10, go-rest-2-17, go-rest-3-6, go-rest-4-13, go-rest-4-19, scripts-docs-python-7, scripts-docs-python-11, scripts-docs-python-14.

### 8. Behavior with no default-run test

evener-cli-2-14, server-3-2, go-rest-1-11, scripts-docs-python-1, scripts-docs-python-2, scripts-docs-python-3, scripts-docs-python-12, scripts-docs-python-16.

### 9. Layout, names, wording checks and history in comments

evener-cli-1-5, evener-cli-1-13, evener-cli-1-18, evener-cli-1-20, evener-cli-1-23, evener-cli-2-16, evener-cli-2-18, evener-cli-2-19, evener-cli-2-20, server-1-8, server-1-17, server-2-24, server-2-25, server-3-14, server-3-22, server-3-23, llm-1-21, llm-1-23, llm-2-5, llm-2-20, llm-3-3, llm-3-8, llm-3-14, llm-3-23, llm-3-24, go-rest-1-13, go-rest-1-20, go-rest-2-2, go-rest-2-5, go-rest-2-21, go-rest-2-23, go-rest-2-24, go-rest-3-9, go-rest-3-12, go-rest-3-13, go-rest-3-16, go-rest-3-18, go-rest-4-5, go-rest-4-11, go-rest-4-17, go-rest-4-24, go-rest-4-25, go-rest-4-26, scripts-docs-python-15.

Fix comments and wording checks only in files a PR already touches. No sweep, no new lint.

## Target organization

Rules for the whole area:

- One file per topic, named for behavior. No `cov_`, `coverage`, `gaps`, `edges`, `k3`, `flagday` or issue numbers.
- One `<area>_helpers_test.go` per package. Tests never live in it.
- A fuzz target takes real input. A finite selector is a table test.
- Splits are move-only PRs after the folds, with an empty `scripts/ops/test-inventory.sh` diff.

| Package | Target |
|---|---|
| `cmd/evener` | `mcp_helpers_test.go` plus files for login, status, logout; `daemon_helpers_test.go` (`startServeDaemon`); one ACP fixture (`acpMCPFixture`); `run_drain_helpers_test.go`; `openai_auth_test.go`. Status mapping and flag plumbing leave `serve_test.go`. |
| `appwire` | `types_test.go` becomes one exact-JSON table plus the custom decoders. Client wrappers go in the existing round-trip table. No `cov_rhub` or `gaps` files. |
| `internal/appserver` | `subscription_test_helpers_test.go` gains the capture fixture. One gated transport. Files split by capture/abort, admission, dispatch, teardown. |
| `internal/apptranscript`, `internal/transcriptindex` | Keep the split: the first pins projection rules, the second pins cold and incremental parity. Cache tests move to `cache_test.go`. |
| `server` | Shared `wireErrorOf`, `newSubscribedClient`, `parkOnce`. `appwire_server_test.go` splits into turns, subscriptions, thread read, goal/task, descendants. |
| `llm` | Topic tables for classify, errors, retry and stream commit. `llm/registry` splits into credentials, GCP ADC, fingerprint, web-search gate, Vertex, alias shape. |
| `internal/plugins` | `marketplaces_helpers_test.go`, `bundled_store_test.go`; migration and marketplaces files split by topic. |
| Root package | Fold first, then the moves in `package-boundaries-root.md`. |

### Shared kit

Adopt what exists before adding anything.

| Kit | Status | Use |
|---|---|---|
| `internal/testwait` | exists | All positive waits. `Recv` is being added by the determinism lane. `llm` and `auth` cannot import it and use `synctest`. |
| `testing/synctest` | exists | In-memory "nothing happens" and timeout tests. Not for real sockets or CPU-bound work. |
| `llm/internal/transporttest` | exists | `CaptureSink`, `RoundTripFunc`; add `ReadAPILog`. |
| `llm/providers/internal/providertest` | exists | Add the two stream-attempt runners (four adapters) and the raw-argument helpers (three). |
| `cmd/evener` `acpMCPFixture`, `bootMCPSurface`, `bootDelegationRoot`, `seedResumableSession` | exist | Adopt at the inlined sites. |
| `internal/appserver` `backpressureFixture`; `server` `dialServerAppWire`, `feedBridge` | exist | Adopt. |
| `llm/internal/registrytest` | **new** | One hermetic loader for 28 sites in 15 files. |
| `internal/testperm` | **move** from the hub | Root, agent and hub packages. |
| `sandboxtest.ScrubEvenerEnv` | **new function** | Three `TestMain`s. |
| Generic seam swap | **new**, owned by x-determinism-8 | 157 save/restore sites in `cmd/evener` alone. Take its version, which refuses parallel tests. |

Do not create: `llm/llmtest` (fold same-package doubles first; ruling Q13 sets the bar), a shared fuzz byte reader, a chat/responses budget runner (two callers), or a wide plugins error table.

## PR plan

Nets are after dedup. "Proof" lists the mutation that must fail and what catches it. Every removal PR also carries the inventory diff and before/after `go test -cover`, as `testing.md` requires. PRs marked * should land as two or more.

### A. Make the weak tests bite (first, any order; about -984)

| PR | Findings | Files | Net | Proof |
|---|---|---|---|---|
| A1 Stop signalling group 9999 | go-rest-1-1 | `cmd/evener-dev/agentshards_{coverage,gaps,edges,signals_unix}_test.go` | -20 | Drop the `Terminate` call in `add`; a new test with a real child group must fail. No test covers this today. |
| A2 Strict-schema gate | llm-2-1, then llm-2-2 | `openaichat/strict_expressible_test.go` | -65 | Skip the check on object branches; return true for nil branches; allow properties on a typeless branch. Each must fail the nested table. Then one mutation per closed row. |
| A3 Queued sends and teardown | server-1-2, server-2-1, server-2-3 | `appwire/{stream_transport,client_presend}_test.go`, `internal/appserver/websocket_worker_{queue,cap}_test.go` | -51 | Delete the `ctx.Done` arms in `Send` and `acquireSendSlot`; drop the send loop's deferred cancel; turn the stall timer into a ticker. |
| A4 Delegate stop and EINTR | evener-cli-2-13, go-rest-3-5 | `serve_acp_delegation_stop_shutdown_test.go`, `process_wait_linux_test.go` | +12 | Delay the second child's prompt; compute `remaining` once before the loop. |
| A5 selfupdate locking | go-rest-4-3, go-rest-4-5 | `internal/selfupdate/{install_lock,upgrade_bounds,update,cov_rhub_selfupdate}_test.go` | -40 | Remove the lock call at `update.go:637`; the new held-lock test must fail. Survivors for the rest: `TestInstallRollsBackWhenTheEntrypointSwapFails`, `TestInstallStopsForACallerThatLeft`. Point the three Upgrade subtests at a closed local server so none can reach GitHub. |
| A6 Delete the turn-rule fake | server-3-1 | `server/appwire_mutation_test_helpers_test.go`, `appwire_server_test.go`, `subscription_admission_resolution_test.go` | -360 | Drop the running-turn refusal in the Session accept path; `TestAcceptBehindProcessLocalTurnStillRefused` must fail. Other survivors: the two idle-wake tests, `TestInterruptIsRefusedOnASettledSession`, `TestAppWireMutationReplayTable`. |
| A7 Dead cancel function (after A6) | server-3-3, server-3-11 | `server/server.go`, `cmd/evener/serve.go`, `server/appwire_runtime_test.go` and the listed callers | -200 | Derive Steer from the Queue callback; the steer-only row must fail. |
| A8 llm oracles | llm-1-2, llm-1-5, llm-1-7 | `llm/{api_attempt_sanitize,generate_tool_calls,client_applylive,protocols}_test.go` | -160 | Return nil for the Authorization payload; treat unknown tools as read-only; run once with `-count=2`. |
| A9 Codeworker cap | go-rest-2-4 | `internal/codeworker/bootstrap_diagnostics_test.go` | -100 | Set the cap to 1, then to 17. Today 1 passes. |

### B. Delete replays and tests of test code (about -10,720)

These unblock later PRs, because the replay lists name tests that the folds delete.

| PR | Findings | Files | Net | Proof and order |
|---|---|---|---|---|
| B1 llm replays* | llm-1-1, llm-3-1, llm-3-2, llm-1-3, llm-1-22, llm-3-22 | `llm/all_tests_replay_fuzz_test.go`, `stream_generate_coverage_fuzz_test.go`, `client_config_edges`, `generate_edges`, `core_contracts`, `generate_object_residual`, `stream_retry_fuzz_test.go`; `stream_generate.go`; registry rows; the llm floor | -785 | The replay file: equal coverage and equal list of plain tests. `replayClientConfigEdges` goes with its own file. Others: move the asserted cases first, including the negative `MaxToolRounds` clamp and `StreamReadSSEOptions`. Drop the `FINISH` fallback; the moved test must fail. Add `t.Parallel()` only where no seam, env or default transport is touched. |
| B2 appwire sweeps | server-1-1, server-1-18, server-1-20 | `appwire/registered_coverage_*`, `frame_fuzz_test.go`, `appwire/appwiretest/*`, `internal/appprojector/project_fuzz_test.go`, `internal/appserver/{appstack,router}_seqfuzz_test.go`, eight seams | -574 | Skip the graceful close on an abnormal `Recv` error; `TestWebSocketReceiveCloseModes` must fail. Deleting all of `ScriptedTransport` saves about 219 more, counted in x-go-test-kits-11. **Must land before every D PR.** |
| B3 Small replay targets* | go-rest-1-2, go-rest-2-11, go-rest-4-9, go-rest-3-17, go-rest-1-22 | `auth/openai`, `cmdutil`, `cmd/{evener-doctor,llmcall,evener-internalcheck,evener-fuzz-harvest,evener-fuzzregistry}`, six `package_union_fuzz_test.go` files, `fuzz/oracle` | -830 | No Test may disappear except recorded ones; 60 scenario names appear. First move the oracle call counts, the `fieldsOf` cases and the asset roots, and add a case-folding check to credentials. |
| B4 `cmd/evener` coverage files* | evener-cli-1-7, evener-cli-2-6 | ten `evenerfuzz` files; nine seams; rows 476, 478, 496, 566-574 | -1,670 | Convert first: exit-code table, dispatch, run seams, task aggregate, client closer, native cancel and drain, failed rendezvous registration. Mutations: swap two exit codes; pick the last in-progress task; swap Cancel and Drain. Delete both slices' files together, since they share `exactServe*`. |
| B5 launchconfig checks | go-rest-3-1, go-rest-3-15 | `internal/launchconfig/*`, `gatesurface.go`, `coverage.md` | -225 | Break one merge line; `make test` must name a failing test. Remove the `LaunchConfigThreeStateRoundTrip` skip token or that test stays hidden. |
| B6 plugins coverage files | go-rest-3-4, go-rest-3-6 | six `coverage_*` files; the 32 listed seams except `lockSleep` | -1,150 | Port ten behaviors first. Remove the backoff cap, the seed recheck, the `List` sort and each error return in turn. Then use `lockSleep` as the "waiter is blocked" signal. |
| B7 maketargetsdoc | go-rest-3-3 | `internal/maketargetsdoc/main_{gaps,edges,coverage}_test.go`; port into `parse_test.go`, `render_test.go`, `main_test.go` | -1,000 | Swap two sentinels; drop `Requires` from `HasFields`; drop the non-comment detach return; drop the empty-body guard. |
| B8 mergeq fixture checker | go-rest-3-2 | `internal/devtool/mergeq/gh_test.go`, `gh_drain_unix_test.go` | -1,110 | No production code involved. Confirm each child is gone before returning, or `t.TempDir` cleanup can fail. State that a noexec `TMPDIR` is no longer supported for these tests. |
| B9 Timing comparer | go-rest-4-1 | `timingbudget_test.go`, `cmd/evener-dev/timingcompare_test.go` | -700 | Commit 1 adds the missing in-process rows. Commit 2 deletes shell twins, one mutation per group. Use a 2x CPU case; the existing 10x case would miss a loosened threshold. |
| B10 Fluency coverage target | go-rest-4-2, go-rest-4-19 | `tools/tool-fluency/cmd/evener-fluency/{coverage_program_fuzz,rank}_test.go`; six seams; row 509 | -471 | Only panic detection on `runLiveKickLoop` is lost; say so in the PR. |
| B11 Tests of fakes and fixtures* | go-rest-4-15, evener-cli-2-1, evener-cli-2-12, evener-cli-1-17 | `test/e2e/{fakellm,fake429}` coverage files; `serve_tool_result{,_cleanup_unix}_test.go`; `serve_retirement_process_test.go`; three `TestMain`s | -1,385 | Force an early fatal once in the tool-result fixture; its join deadline must report. Skip the scrub of one variable; the new `sandboxtest` test must fail. |
| B12 promoter and identifier | go-rest-2-12, go-rest-2-13, go-rest-2-14 | `fuzz/promoter`, `identifier` | -325 | Swallow each store error; remove each pointer check; give turn ids a wrong prefix. |
| B13 Installer tests* | go-rest-2-6, go-rest-2-7, go-rest-2-8 | `install_test.go`, `install_fuzz_test.go`, `agent-fleets.md` | -495 | Remove each `install.sh` refusal in turn. Adds the missing `checksums.txt` failure and relative-prefix rows. Land before the root move. |

### C. Shared kit (about -695)

| PR | Findings | Files | Net | Proof |
|---|---|---|---|---|
| C1 Move `testperm` to root `internal/` | go-rest-2-18, go-rest-1-21, go-rest-4-10 | hub imports, `testing.md:130`, root adopters | -20 | Setup only. Coordinate with x-go-test-kits-14, which owns the move. |
| C2 llm sinks, log readers, transports | llm-1-8, llm-1-9, llm-2-6, llm-2-7, llm-2-10, llm-2-16 | `llm/internal/transporttest`, `llm/providers/internal/transport/*_test.go` and the listed sites | -405 | Drop each merge of redirect or cookie material; its row must fail. For llm-2-7, remove the redundant `FinishedAt` default at `api_attempt.go:158` in the same PR. After E7's stream runners. |
| C3 `registrytest` | llm-1-11, llm-2-19 | 15 files outside `llm/registry` | -120 | Setup only. |
| C4 Seam swaps in `cmd/evener` | evener-cli-1-8 | `run_test.go` first (most sites) | -150 | Setup only. After B4 and x-determinism-8. |

### D. appwire, appserver, transcripts, server (about -7,740)

| PR | Findings | Main files | Net | Proof |
|---|---|---|---|---|
| D1 Catalog and struct pins | server-1-3, server-1-6, server-1-9 | `appwire/{protocol,types,mutation_params,daemon}_test.go` | -1,110 | Scope `evener/search` to both; unlist one notification; rename one tag and drop one `omitempty` per folded type. Move notification pairs into `TestNotificationCatalogWellFormed` before deleting pins. |
| D2 Client table, seeds, refusals | server-1-4, server-1-7, server-1-8, server-1-13, server-1-15, server-1-19, server-1-21 | `appwire/*_test.go`, fuzz goldens | -820 | Point `Client.Upgrade` at another method; drop the operation id from a busy refusal; remove the read limit. The value column lands before the single-refusal tests go. |
| D3 Capture, admission, dispatch | server-1-5, server-1-10, server-1-11, server-1-12, server-1-14, server-1-22, server-1-23, server-2-5 | `internal/appserver/*_test.go` | -562 | Abort before restoring the subscription; run concurrent methods inline; answer a notification at capacity; clear `recoveryRunning` after the send. |
| D4 Websocket kit and waits | server-2-4, server-2-21 | `websocket_{,trace_,worker_*}test.go` | -150 | Treat a normal close as an error; let slow reads occupy the serial worker. |
| D5 Projector | server-1-16, server-1-17 | `internal/appprojector` | -240 | Emit a second notification on job start; drop Intent on finish. |
| D6 Test-only projection and weak checks | server-2-2, server-2-17, server-2-22, server-2-23, server-2-26 | `internal/apptranscript`, `memory-efficiency.md` | -765 | Drop file-form stamping; split a legacy turn; pass the physical entry id to the projector; skip output promotion. |
| D7 Projection tables | server-2-10, server-2-13, server-2-14, server-2-15 | `internal/apptranscript` | -1,035 | Map a rejected call to completed; drop the ordinal from the scan key; drop the multi-select flag. Growth-value checks land before the per-scan cache tests go. |
| D8 Index parity | server-2-6, server-2-7, server-2-8, server-2-19, server-2-25 | `internal/transcriptindex` | -404 | Return a turn with its items filled; skip the projection check at `index.go:792`; flush from the last write. Every persisted-format row stays. |
| D9 Index fixtures | server-2-9, server-2-11, server-2-12, server-2-18, server-2-20 | `internal/transcriptindex` | -870 | Skip the demotion on extension only; remove the pending-entry wait in `Acquire`; treat a fold copy's call as the tail's own. |
| D10 History, wakes, waits | server-3-4, server-3-5, server-3-8, server-3-9, server-3-10, server-3-16 | `server/thread_publication_*`, `history_boundary`, `*_wake_test.go`, `appwire_mutation_recovery` | -580 | Trust the index length instead of the published cut; append past the queue bound; submit twice per arm; skip the replay lookup. |
| D11 Server helpers | server-3-6, server-3-7, server-3-12, server-3-13, server-3-18, server-3-19, server-3-20, server-3-21 | `server/*_test.go` | -840 | Skip the instance-id check in one handler; return an empty list on a source error; return InvalidParams for an unwired goal callback. Requests keep going through `HandleMessage`. |
| D12 Server tables and split | server-2-16, server-2-24, server-3-14, server-3-15, server-3-17, server-3-22, server-3-23 | `server/*_test.go`, `testing.md` | -364 | Publish an unmeasured non-zero count; map awaiting to idle. Keep the parity differ's self-tests. The split is a separate move-only PR. |

### E. llm (about -5,706)

| PR | Findings | Net | Proof |
|---|---|---|---|
| E1 Generate tests | llm-1-6, llm-1-12 | -400 | Ignore the per-step timeout, then the total. |
| E2 Classification, stamping, redirects, doubles | llm-1-10, llm-1-13, llm-1-14, llm-1-15, llm-1-16 | -710 | Make 404 retryable; map 413 elsewhere; drop the 60s cyber-policy default; skip stamping on stream errors. |
| E3 Pricing, token counts, live helpers | llm-1-17, llm-1-18, llm-1-25, llm-3-15, llm-3-16 | -675 | Price the open schema on a strict route; consult protocol before surface; bill dropped thinking. |
| E4 apilog and attempts | llm-1-4, llm-1-19, llm-1-21, llm-1-23, llm-1-24 | -545 | Drop the negative cache-write check; skip decoding of custom names; clear the sticky write error. |
| E5 Retry and streams (after B1) | llm-3-17, llm-3-18, llm-3-19, llm-3-21 | -735 | Remove the wall budget from each retry loop in turn; ignore `ContentBearing`; swap the reset headers. |
| E6 Strict-schema tables and split (after A2) | llm-2-3, llm-2-4, llm-2-5 | -370 | Remove `patternProperties` from the walk; remove the encoder and typed-slice arms. |
| E7 Google and stream attempts | llm-2-8, llm-2-9, llm-2-17, llm-2-20 | -348 | Make the pending-interaction error retryable; break stream setup in one adapter, and only that adapter's test may fail. |
| E8 Raw arguments and Anthropic errors | llm-1-20, llm-2-11 | -420 | Decode arguments through a Go string on one path; map `overloaded_error` to a permanent status. |
| E9 Chat and responses | llm-2-12, llm-2-13, llm-2-14, llm-2-15, llm-2-18, llm-3-20 | -555 | Drop each call to the shared readers; mutate each cap; ignore `arguments.done`; rewrite on refusal. |
| E10 Registry credentials | llm-3-4, llm-3-5, llm-3-6, llm-3-7, llm-3-8 | -630 | Keep a header whose variable is empty; drop one fingerprint input at a time; ignore `credential_headers`. |
| E11 Registry gates and tables | llm-3-3, llm-3-9, llm-3-10, llm-3-11, llm-3-12, llm-3-13 | -308 | Consult an alias row's disabled flag; strip to nil instead of false; report a derived host for any matching URL. Four new pinned rows first. |
| E12 Registry split and names (last) | llm-3-14, llm-3-23, llm-3-24 | -10 | Empty inventory diff. |

### F. cmd/evener (about -4,258)

| PR | Findings | Net | Proof |
|---|---|---|---|
| F1 MCP logout and status | evener-cli-1-1, evener-cli-1-2, evener-cli-1-3 | -1,050 | Fall back to the global entry when the project file fails to parse. Rows keep the token and challenge checks, since `ErrKindConfiguration` alone is too broad. Set `ApproveProject` in `resolve_test.go:425` before removing CLI rows. |
| F2 MCP kit and split | evener-cli-1-4, evener-cli-1-5, evener-cli-1-6 | -190 | Setup and moves. |
| F3 Run, resume, codemode, drain | evener-cli-1-9, evener-cli-1-10, evener-cli-1-11, evener-cli-1-20 | -750 | Drop the context-strategy assignment (passes today); remove the delegate guard from `run` only; skip `runDrainJobTree`. |
| F4 Delegation kit | evener-cli-1-12, evener-cli-1-13, evener-cli-1-14, evener-cli-1-15, evener-cli-2-17 | -410 | Drop persisted run recovery; accept a cursor from another run. |
| F5 launchcheck, auth, plugin and small CLI | evener-cli-1-16, evener-cli-1-18, evener-cli-1-21, evener-cli-1-22, evener-cli-1-23 | -460 | Make `RunLaunchCheck` swallow a load error; hide a flag from help. |
| F6 ACP MCP tests | evener-cli-2-2, evener-cli-2-5, evener-cli-2-8, evener-cli-2-9 | -475 | Remove one idle-gated tool; make the notes write a no-op; add `vision_prompt` to `memory_read`; skip the audit attempt record. |
| F7 Daemon starter and flags | evener-cli-2-3, evener-cli-2-4, evener-cli-2-10, evener-cli-2-11, evener-cli-2-14 | -773 | Make `thread/shutdown` fail; ported tests must fail. First fix the two starters that swallow that error. Write an empty `SpawnedBy`. |
| F8 Retirement and waits | evener-cli-2-7, evener-cli-2-15 | -135 | Cancel before the retire response is written. **Do not shorten the 500 ms hold** until something signals that startup leases ended. |
| F9 Split and names (last) | evener-cli-2-16, evener-cli-2-18, evener-cli-2-19, evener-cli-2-20 | -15 | Empty inventory diff. |

### G. Internal packages, tools, auth and root (about -6,623)

| PR | Findings | Net | Proof |
|---|---|---|---|
| G1 Plugins tables | go-rest-3-10, go-rest-3-11, go-rest-3-14, go-rest-4-12 | -530 | Remove the sweep guard from remove, then rename; return a raw error at each scrub site; invert each doctor check. |
| G2 Plugins helpers and split | go-rest-3-12, go-rest-3-13, go-rest-4-11 | -670 | No migration case is removed. Skip the digest check: resolve tests 1245 and 1653 must fail (1192 would not). |
| G3 selfupdate tables | go-rest-4-4, go-rest-4-6, go-rest-4-7, go-rest-4-8 | -460 | Survivors `upgrade_checksum_test.go:93` and `:110` for missing and ambiguous entries. |
| G4 mergeq clients and cases (after B8) | go-rest-3-7, go-rest-3-8, go-rest-3-9 | -700 | Rerun each mutation named in the converted comments; drop `UNPROCESSABLE`. |
| G5 Codeworker (after A9) | go-rest-2-1, go-rest-2-2, go-rest-2-3 | -450 | Drop one host response; return a ready frame with OK false; remove the settlement fence. |
| G6 auth/openai (after B3) | go-rest-1-3, go-rest-1-9, go-rest-1-10, go-rest-1-11, go-rest-1-12, go-rest-1-13 | -435 | Force the permanent-refresh check both ways; swallow each I/O error; accept any source in the login watcher. |
| G7 Command tools* | go-rest-1-4, go-rest-1-5, go-rest-1-14, go-rest-1-15, go-rest-1-16, go-rest-1-17, go-rest-1-20, go-rest-1-23 | -1,135 | Skip the backup; return moved after a failed rename; return 0 on a fuzzcov breach; raise a runbook threshold. Keep `TestUpgradeRootWithExistingBackupError`. |
| G8 evener-dev and devtool (after A1) | go-rest-1-6, go-rest-1-7, go-rest-1-8, go-rest-3-16, go-rest-3-18 | -425 | Accept a bad survey-parallel value; move the framework-line boundary; drop the prefix check. |
| G9 Generators, ACP install, small packages | go-rest-2-15, go-rest-2-16, go-rest-2-17, go-rest-2-20, go-rest-2-21, go-rest-2-22, go-rest-2-23, go-rest-2-24 | -513 | Rename a JSON tag; add an unlisted event kind, including an untyped one; put the deadline check in the changed and absent paths. |
| G10 Root script tests | go-rest-1-18, go-rest-1-19, go-rest-2-5, go-rest-2-9, go-rest-2-10, go-rest-2-19, go-rest-4-20, go-rest-4-21, go-rest-4-24, go-rest-4-25 | -495 | Drop `ios-deriveddata` from the cache filter; check install freshness before the symlink guard. |
| G11 Schedule, fakellm, fluency, relay, rendezvous* | go-rest-4-13, go-rest-4-14, go-rest-4-16, go-rest-4-17, go-rest-4-18, go-rest-4-22, go-rest-4-23, go-rest-4-26 | -810 | Require a matrix peak of exactly 2. Replace the bundled sweep's 2 s bound before removing it. Keep the short deadline at fakellm `main_test.go:788`. |

### H. docs-site and e2e scripts (about -116)

| PR | Findings | Net | Proof |
|---|---|---|---|
| H1 docs-site tests | scripts-docs-python-5, scripts-docs-python-6, scripts-docs-python-7, scripts-docs-python-8, scripts-docs-python-9, scripts-docs-python-10, scripts-docs-python-11, scripts-docs-python-13, scripts-docs-python-14, scripts-docs-python-16 | -117 | Failure codes land first (scripts-docs-python-9), then the validator dedup. Remove `env` from the git helper at `review.mjs:58`; drop the `last > lineCount` check. Both pass today. Skip the fixture-template work (scripts-docs-python-7) unless timing shows it matters. |
| H2 Disposable hub without network | scripts-docs-python-12, scripts-docs-python-15 | +1 | Remove the `hub.toml` write; the recipe test must fail. Write the file only when absent, because a shared run directory can hold a live hub's config. |

### Order

1. A1 to A9, and H2.
2. B, in parallel by package. B2 gates D, B1 gates E5, B3 gates G6, and B13 and B9 gate the root move.
3. C and x-determinism's `Recv` and swap helpers.
4. D, E, F, G in parallel, one PR at a time per package.
5. Move-only splits, then the root package moves.

## Coverage tracking

- Take one CI before/after coverage report around group B, as the ruling says. Lower the affected floor by hand in the same PR.
- Fuzz-track numbers will fall. Union numbers should not, except for lines nobody asserted. List those lines in the PR.
- After B4 and B5, checks that only the fuzz track counted will show up in `make test`'s own number, so that number gets closer to the truth.
- docs-site gets a printed coverage table with no floor (scripts-docs-python-16).

## Defects found on the way

- **Test harness (scripts-docs-python-12):** the "no network" disposable hub has `plugin_auto_upgrade` on by default, so it clones two GitHub marketplaces at startup. `ios/scripts/test-live.sh` has the same gap. Read from code, not run.
- **docs-site (scripts-docs-python-10):** a malformed percent escape in a link fragment throws a bare `URIError` from `check.mjs` and never names the file. Fix it in H1.
- **Open question (server-3-2):** `acceptClientMutation` has no closed-session check, and the tests that appear to cover it call wrappers that exist only in tests. Nobody has shown a client can reach a closed Session, so this is not a defect yet.

## Decisions for Jesse

| Question | Recommendation | Net |
|---|---|---|
| Retire the prompt-arm harness? 18 of 31 arms abort against today's system prompt and its tests stay green (scripts-docs-python-2). The "no gate tooling is deleted" ruling covers `lint-prompt-eval` by its letter. | Retire it. If it stays, re-anchor the arms and do scripts-docs-python-3 and scripts-docs-python-4 (-170). | -2,200 |
| The hub deploy harness has 134 cases, runs in no gate and fakes its toolchain (scripts-docs-python-1). Port it or delete it? | Port the decisions to a Go command, then delete the shell harness. | -100 |
| `cmd/evener`'s opt-in memory harness carries its own always-run tests (evener-cli-1-19). Move it to a tool package, or trim? | Move it. That saves nothing; trimming saves 60. | 0 to -60 |
| What should start, queue and drain do on a closed session (server-3-2)? | First find out whether a client can get there. Ask only if so. | up to +40 |
| Should `commit-provenance` keep a test that watches git's own rebase behavior (go-rest-4-23, line 55)? | Keep it. The README says the pin is deliberate. Delete only the test at 153. | in G11 |

## Leave alone

- Migration coverage in `marketplace_migration_test.go`, the persisted projection rows in `transcriptindex`, and the unsupported-version cases.
- `FuzzSchemaGeneration`, `FuzzFaultSequence`, `FuzzRegistrySemanticRoundTrip`, `FuzzHarvestProgram`, `FuzzRegistryProgram`, `FuzzRegistrationLifecycle`: real inputs or real oracles.
- The exhaustive window sweep at `window_test.go:141` and the rebuild-past-the-buffer test.
- Wire tests for grants, helper framing, resume and pre-binding refusal, plus one wire test per MCP family.
- Both arms of the Retry and RetryStream suites. Production has two loops.
- The two inkling model tests, the chat and responses budget twins, and the four schedule retry tests. They look alike and pin different branches.
- The transcript parity differ's self-tests. Every divergence table is empty, so they are what would catch a broken differ.
- `auth/githubcopilot`, `evener-cilanes`, and the root CI tests that run real scripts.
- The timing ratchet, `maketargetsdoc`, `gatesurface` and mergeq themselves.
- `settlement_test.go:733` in the Google adapter: it bounds CPU work, so `synctest` would remove its oracle.

## Overlap with the cross-cutting reports

Count each of these once.

| Cross-cutting finding | Counted here in |
|---|---|
| x-fuzz-and-programs-1, x-layout-naming-3, x-never-run-3 (launchconfig part) | B5 |
| x-fuzz-and-programs-3, x-fuzz-and-programs-19 | B1, B2, B3, B4 |
| x-fuzz-and-programs-5 (fluency part) | B10 |
| x-meta-tests-and-docs-1, x-meta-tests-and-docs-2, x-meta-tests-and-docs-3, x-meta-tests-and-docs-5 | B8, B9, B7, G4 |
| x-meta-tests-and-docs-8, x-go-test-kits-7, x-determinism-12 | B11 |
| x-oracles-8 | B11 |
| x-runtime-11 | D8 |
| x-determinism-9 (plugin, CLI and appwire seams) | B2, B4, B6 |
| x-go-test-kits-11 | -112 in B2; the other -219 there |
| x-go-test-kits-14 | there; -20 here in C1 |
| x-determinism-2, x-go-test-kits-4 (`Recv`) | there, except named waits in F8, D4, D10 |
| x-determinism-8 (swap) | `cmd/evener` sites in C4; the rest there |
| x-go-test-kits-1 (scripted provider) | there; the server conversions are in D11 |

## Limits

- Auditors sampled. In every slice some files were seen only as function names or grep hits, and a few packages were not opened at all (`repoaudit`, `gatesurface`, `shardrun`, `commitprovenance` and others in go-rest-3). This report's silence about a file is not a clean bill; the coverage notes in each raw report list what was skipped.
- Runtime effects are unmeasured, apart from the root-package CI timings in `package-boundaries-root.md`.

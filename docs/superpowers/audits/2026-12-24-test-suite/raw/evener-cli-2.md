# evener-cli-2: `cmd/evener` serve tests (native daemon and ACP root)

Scope: 93 files, 32,941 lines, 422 top-level tests, all `cmd/evener/*_test.go`. Paths are relative to `cmd/evener/` unless they start with another top-level directory. Line numbers are at commit e07fce9ff7.

## Health

The tests are mostly behavior-driven: typed codes, journals, rendezvous files and real AppWire clients rather than mocks. The drag is setup. Twenty-one functions hand-build a daemon start, dial and initialize sequence, and the ACP side has several parallel copies of one fixture. Many ACP MCP tests boot a daemon, a wire peer and a helper process to check one handler rule that an in-process `acpMCPService` can answer. One 788-line file tests the cleanup of another test's fixture. A few real behavior checks run only under the `evenerfuzz` tag.

**Read in full:** serve_test, serve_state, serve_model_switch, serve_retirement, serve_retirement_rollback, serve_retirement_process, serve_tool_result, serve_tool_result_cleanup_unix, serve_ask, serve_workspace_identity, serve_shutdown_identity, serve_verbose_e2e, serve_verbose_shutdown, serve_gaps, serve_live_session, the three fuzz-tagged files, serve_acp_integration, serve_acp_delegation_reconcile_restart, serve_acp_full, serve_acp_full_parity, serve_acp_observation, the serve_acp_worker_* files, serve_acp_input_contract, serve_acp_recovery_outcome, serve_acp_launch_config_root, serve_acp_root_activity, testmain_scrub, and the serve_acp_mcp_* files descriptor, helper, schemas, tasks, registration, task_steering, tools, resume_seed and memory (bar a small overlap).
**Read in part:** serve_acp_delegation_stop_shutdown (not 142-260, 757-860, 1520-1544), serve_acp_input_integration (harness only), serve_acp_mcp_gates (to about 270), serve_acp_full_claude_pi (to about 560), serve_delegate_send_interrupt (1-300), serve_shutdown_budget (most), serve_shutdown_session_close, serve_stop_parks_queued_message, serve_sigterm_unix.
**Function list and grep only:** every other file, including serve_goal, serve_auth, serve_acp_updates, serve_acp_mcp_grant, serve_clear_lane, serve_diagnostic_spool, serve_event_tee and the live-gated files. No finding claims a duplicate in them.

No tests, builds or benchmarks were run. Runtime effects are structural (daemon boots, fixed waits), not measured. Line changes are estimates. No product defect was found.

## Inventory

| Group | Files | Lines | Topic |
|---|---|---:|---|
| Native serve core | serve_test, serve_state, serve_model_switch, serve_ask, serve_goal | 5,627 | launch flags, status bridge, clear, model switch, ask |
| Retirement | serve_retirement, _rollback, _process, serve_live_session | 2,589 | idle timer, retire RPC, hub subprocess fixture |
| ACP root and worker | serve_acp_integration, _input_integration, _input_contract, _worker*, _updates, _observation, _recovery_outcome, _root_*, _launch_config_root | 3,842 | wire conversation, journal, receipts |
| ACP MCP surface | serve_acp_mcp_* | 7,265 | tools, memory, tasks, schemas, gates, grants |
| ACP delegation | serve_acp_delegation_stop_shutdown, _reconcile_restart | 2,828 | stop, interrupt, restart |
| ACP full mode | serve_acp_full* | 2,208 | Antigravity, Claude and Pi adapters, host, compaction |
| Foreground shell | serve_tool_result, _cleanup_unix | 1,212 | tool result persistence, fixture cleanup |
| Fuzz-tagged | serve_residual_fuzz, serve_coverage_fuzz, upgrade_seed_coverage_fuzz | 682 | coverage-wave seeds |
| Rest | everything else | 6,688 | shutdown, verbose tee, identity, auth, upgrade, TestMain |

Counts over all `cmd/evener/*_test.go` (this slice and evener-cli-1):

| Pattern | Sites | Files |
|---|---:|---:|
| `ensureConfigDirs = func() error { return nil }` | 42 | 22 |
| functions that both start serve and dial with `NewClient(transport)` | 22 (21 here) | 14 (13 here) |
| `time.After(5, 10, 15, 20 or 30 * time.Second)` | 71 | 24 |
| `Complete(` fake adapters | 12 | 11 |
| literal session id `02wMz5Txv1C3Hut0M8GCeB` | 29 | 13 |

## Findings

### 1. A 788-line file tests a test fixture's cleanup (over-testing, high)
- `serve_tool_result_cleanup_unix_test.go:60-122` re-executes the test binary to drive `runServeForegroundShellPersistenceCaseWithCheckpoint` (`serve_tool_result_test.go:179`), then checks that the fixture joined serve and left no process. Its subject is the fixture.
- A second layer tests that layer's helpers: `:514` (sentinel liveness), `:553` (kill needs identity), `:590` (zombie counts as survivor), `:620` and `:702` (termination helpers). The last two repeat the same shell script and PID capture.
- Grep finds none of the process helpers used outside this file.
- `docs/developing-evener/testing.md:51`: "Never test test-only helpers". Line 1910 lists "a test whose subject is test-only code" as a deletion candidate.
- Plan: delete the file and the `checkpoint` parameter. Keep the fixture's own `t.Cleanup` (gate release, context cancel, bounded join) and the shell's bounded loop at `serve_tool_result_test.go:206-213`.
- Survivor: `TestRunServeForegroundShellPersistsToolResults` (`:414`), whose cleanup still fails with `t.Errorf` if serve does not join. Mutation: drop `cancelFixture()` and force an early `t.Fatal`; the join deadline must report.
- What goes away: proof that the fixture's shell and its child are gone after an early failure. Net about -815.

### 2. Daemon boots for single handler rules (slow, high)
- `bootMCPSurface` (`serve_acp_mcp_memory_test.go:154`) starts serve, a wire peer, a completed turn and a helper process. Boot-helper call lines: memory 17, resume_seed 13, tasks 10, tools 9, registration 9.
- The handlers already run in-process on `&acpMCPService{}` in `serve_acp_full_parity_test.go:352` and `:519`, `serve_acp_mcp_gates_test.go:365`, `serve_acp_mcp_tasks_test.go:661` and `serve_acp_mcp_task_steering_test.go:41`.
- Plan: keep one wire test per tool family (notes, URLs, tasks, memory). Move retry, stamping, refusal and audit cases to a table over an in-process service.
- Risk: grant checks, helper framing and binding stay on the wire tests. Net about -150; the gain is fewer processes.

### 3. Native daemon start and dial is hand-written 21 times (missing-kit, high)
- Sites: `serve_test.go:717`; `serve_state_test.go:268`, `:530`; `serve_model_switch_test.go:62`, `:227`, `:310`, `:486`, `:699`, `:830`; `serve_ask_test.go:144`, `:261`, `:376`; `serve_goal_test.go:40`; `serve_stop_parks_queued_message_test.go:74`; `serve_session_activity_test.go:99`; `serve_failed_turn_test.go:19`; `serve_delegate_stop_test.go:16`; `serve_delegate_send_interrupt_test.go:181`. The ACP three are finding 4.
- `serveSwitchSession` (`serve_model_switch_test.go:699`) already does this and has one caller; five tests in the same file inline it.
- Several cleanups discard a failed shutdown, so a stuck daemon stays silent: `serve_state_test.go:353` (also skips `cancel()`), `serve_stop_parks_queued_message_test.go:133`, `serve_model_switch_test.go:249`, `:353`, `:527`, `:868`.
- Exit budgets differ for the same wait: 5s, 10s, 30s and 60s.
- Plan: move `serveSwitchSession` to a helpers file as `startServeDaemon(t, deps, args...)` returning client, entry, ref and a stop that always reports shutdown and exit errors. Add `stubServeDeps()` for the config and marketplace stubs. Net about -500.

### 4. The ACP serve harness exists in parallel copies (duplicate-helpers, high)
- `serve_acp_integration_test.go`: `isolateServeEnv:299`, `serveTestDeps:335`, `acpStartRun:933-1060`, plus inline versions at `:364-440`, `:811`, `:904` and `:1587-1669`.
- Others: `serve_acp_mcp_descriptor_test.go:48-236`, `serve_acp_input_integration_test.go:40-106`, `serve_acp_launch_config_root_test.go:21`.
- Plan: make `acpMCPFixture` the one fixture with start, connect and expect-exit; port the rest. Net about -260.

### 5. Tests inline boot helpers that already exist (duplicate-helpers, medium)
- `bootMCPSurface` inlined at `serve_acp_mcp_tools_test.go:164`, `:306`, `:392`, `:446`, `:511`, `:589`, `:672`, `:768`, `:876`, `serve_acp_mcp_gates_test.go:143` and `serve_acp_mcp_helper_test.go:468`.
- `bootDelegationRoot` inlined at `serve_acp_delegation_stop_shutdown_test.go:890`, `:1022`, `:1138`, `:1223`, `:1319`.
- Twenty-four functions in three files build the `[mcp.fixture] children = [...]` registry text by hand.
- Plan: use the helpers and add `f.writeDelegationHarnesses(peer, children...)`. Net about -230.

### 6. Real behavior checks run only under the fuzz tag (never-runs, high)
- `TestLiveThreadEnvelopeTaskAggregateProjectsTaskSummary` (`serve_residual_fuzz_test.go:270`) is the only `TaskAggregate` test in this package; the file is `//go:build evenerfuzz`.
- `testServeLLMClientErrors` (`serve_coverage_fuzz_test.go:16`) holds the only check that the client closer runs when `attachAPILogger` fails, and the only bad-state-dir attach check I found.
- The rest is coverage-wave work. `FuzzServeSeedCoverage` re-runs 23 ordinary tests under an ignored `uint8`. The 13-row table at `serve_residual_fuzz_test.go:316` accepts any error. The clear-failure cases at `:487` discard the clear error; `serve_state_test.go:1057`, `:1076` and `:1123` assert most of the same failures.
- Plan: move the two real tests, the wrong-ref jobs refusal (`:478`) and the clear-time sandbox provision failure into untagged files with real assertions. Delete the three files and `fuzz-targets.txt:572-574`. `exactServeDeps` stays; evener-cli-1 owns it. Net about -590.

### 7. The retirement suite waits by the clock (slow, medium)
- `awaitRetirementSettled` (`serve_retirement_test.go:282`) needs 500ms of continuous quiet. It is called from 23 sites, and `clearDuringWindow` (5 more) ends in it.
- Fixed negative windows add 200ms at `:452` and `:1183`, 2s in the tests at `:1334` and `:1595`, and 500ms at `serve_retirement_rollback_test.go:57`.
- `TestServeIdleTimeoutSetRefusesBadIdentityAndNegativeDeadline` (`:560`) boots three daemons for three refusals that change nothing.
- Plan: wait for the startup leases through an existing beat (`retirementObserve` is already a seam) or the controller's idle signal; run the three refusals on one daemon; use `newRetirementServeEnv` where it is bypassed. Net about -120.
- `TestServeManualRetirementResponseSurvivesServeCancel` (`:842`) looks covered by `TestServeManualRetirementResponsePrecedesExitCancellation` (`:1428`). Delete it only after a mutation (cancel before the response is written) fails the second test.

### 8. Tool schemas are checked by four booted tests (duplicate-tests, medium)
- `TestServeACPMCPToolsAdvertiseTypedArgumentSchemas` (`serve_acp_mcp_schemas_test.go:104`) checks forbidden names at the top level and in properties: `reasoning_effort` for `task_list` (`:63`), `vision_prompt` and `pages` for `memory_read` (`:69`).
- `serve_acp_mcp_tasks_test.go:536` and `serve_acp_mcp_memory_test.go:1076` check exactly those names at those levels.
- `serve_acp_mcp_schemas_test.go:216` adds the nested `add` and `update` items; keep that as a subtest on the same listing.
- Mutation: add each forbidden property to the schema; the typed-schema test must fail. Net about -125.

### 9. Smaller subsumed tests on the MCP surface (duplicate-tests, medium)
- `TestServeACPMCPLiveParentNotesAgentSetSucceeds` (`serve_acp_mcp_tools_test.go:392`) repeats step (b) of `TestServeACPMCPNotesToolsAnswer` (`:164`).
- `TestServeACPMCPMemoryIndexSliceReportsContinuationOffset` (`serve_acp_mcp_memory_test.go:1307`) repeats the window in `:501`, except for "a full read carries no offset footer". Move that line over.
- `TestServeACPMCPToolsNotImplementedAfterBinding` (`serve_acp_mcp_helper_test.go:468`) and `TestServeACPMCPLivePromptRefusedOnIdleParent` (`serve_acp_mcp_gates_test.go:143`) both drive the same six mutators to the idle refusal. The first name is stale. Keep the gates test and add any non-mutator check it lacks.
- `serve_acp_mcp_helper_test.go:427` and `:449` boot twice to read one peer report.
- Net about -170.

### 10. Flag-to-config tests are written one by one (duplicate-tests, medium)
- `serve_test.go:120`, `:146`, `:1693`, `:1720`, `:1758`, `:1802`, `:1855` each capture a config through a replaced session constructor and stop.
- Plan: one table with a flag, fresh or resume, and a check on the captured config. Stop with a sentinel error. Net about -170.

### 11. The delegate status bridge is checked twice (duplicate-tests, medium)
- `server.DelegateStatusInfo` is an alias of the agent type (`server/server.go:109`). The struct has no `json:"-"` field (`agent/status.go:125-177`).
- `TestAgentToServerDetailedStatus_DelegatesCarryEveryAgentField` (`serve_test.go:2201`) fills every field and compares JSON. `_DelegatesLossless` (`:224`) lists the fields by hand.
- Plan: move the turn-slots assertion to `_Partial` (`:1095`) and delete `_DelegatesLossless`. Add a `default` failure to the hook-event switch at `:1153`, where an unknown event passes silently today.
- Remove the row in `serve_coverage_fuzz_test.go:80` if finding 6 has not landed. Net about -38.

### 12. More tests of test-only code (over-testing, low)
- `serve_retirement_process_test.go:224`, `:246`, `:278`, `:308` test the hub fixture's helper process and its fake clock. The hub's daemon retirement test exercises that helper.
- `testmain_scrub_test.go:19` greps the text of `testmain_test.go`; `internal/launchcheck/testmain_scrub_test.go` is its twin in evener-cli-1.
- Plan: delete both groups and keep the invariants as comments on `releaseProvider`, `arm` and `advance`, where they mostly are already.
- `serveRetireClock` (`serve_retirement_test.go:31`) and `daemonRetirementProcessClock` speak different protocols; do not merge them. Net about -150.

### 13. A wait that is already satisfied (weak-oracle, medium)
- `TestServeACPDelegationDelegateStopSettlesCancelled` starts a second child with the first child's harness and record directory, then waits for `prompt-seen.json` (`serve_acp_delegation_stop_shutdown_test.go:455-465`). The first child wrote that file at `:385`.
- The wire stop can therefore land before the second child's prompt, so the "running child" case is not guaranteed.
- Plan: give the second child its own harness id and directory, as `:1138` and `:1319` do. Net about +4.

### 14. The rendezvous test needs a live model (never-runs, medium)
- `TestServe_WritesAndRemovesRendezvousFile` (`serve_test.go:519`) needs `EVENER_LIVE_TESTS=1`, a provider key and two more variables. Its subject has no model behavior.
- Removal is covered at `:1900` and `serve_retirement_test.go:390`. `SpawnedBy == "user"` is the only assertion I did not find elsewhere.
- Plan: assert `SpawnedBy` in a scripted test and delete this one. Net about -60.

### 15. Fixed windows and hand-written polls (flaky-risk, medium)
- `TestServeAsk_NoFlickerOnJobCompletion` (`serve_ask_test.go:333-353`) always polls for 2s and fails if a 0.3s background job misses that window. Wait for the job's completion, then check the state.
- `waitDelegationCancelledPeer` (`serve_acp_delegation_stop_shutdown_test.go:1120`) duplicates `waitDelegationChildRecord(…, "cancel-seen.json")` with a 5s cap.
- Other loops: `serve_ask_test.go:98`, `:116`; `serve_acp_delegation_reconcile_restart_test.go:1036`; `serve_tool_result_test.go:30`; `serve_acp_delegation_stop_shutdown_test.go:485`, `:1283`.
- Hard 5s exit waits: `serve_test.go:588`, `:669`, `:717`; `serve_state_test.go:648`; `serve_model_switch_test.go:160`, `:298`, `:481`.
- Plan: move them to `testwait.Until` and `testwait.Budget`. Net about -60.

### 16. `testServeACPWireConversation` is five tests in one function (organization, medium)
- `serve_acp_integration_test.go:355` is 447 lines with four integer modes; the failure modes return early.
- Plan: after finding 4, split it into one function per mode over the shared fixture. Net about -40.

### 17. Copied setup inside the restart and identity files (duplicate-helpers, low)
- `serve_acp_delegation_reconcile_restart_test.go:934-951` is a copy of `retireDelegationChild` (`:794`).
- `:144` and `:174` repeat the tombstone and remove steps. `:1050`, `:1116` and `:1149` hand-register a resident child.
- `serve_workspace_identity_test.go:105` and `:150` are the same resume-then-clear test for two config fields; make them a table. Net about -90.

### 18. Tests match message text (weak-oracle, low)
- Exact or partial copy: `serve_test.go:479`, `:491`, `:462`; `serve_acp_integration_test.go:904`; `serve_profile_live_test.go:137`; `serve_retirement_rollback_test.go:206`; `serve_gaps_test.go:36`, `:50`.
- The test's own "stop after config" error is matched as text at `serve_test.go:138` and `:213`; use a sentinel.
- Checks that an error names a model or flag the test supplied (`serve_model_hint_test.go`, `serve_profile_live_test.go:134`) are fine.
- `TestRunServe_MissingModel` changes the environment with `os.Unsetenv` instead of `t.Setenv`. Net about 0.

### 19. Comments narrate history (docs, low)
- `serve_acp_mcp_memory_test.go:1071`, `:1122`, `:1154`; `serve_acp_mcp_helper_test.go:612`; `serve_acp_mcp_resume_seed_test.go:115`; `serve_retirement_test.go:917`, `:1259`, `:1331`; `serve_retirement_rollback_test.go:20`, `:73`; `serve_test.go:1301`; `testmain_scrub_test.go:9`.
- Spec section numbers: `serve_ask_test.go:19`, `:96`, `:134`, `:205`, `:210`, `:251`, `:324`, `:367`; `serve_state_test.go:655`.
- `serve_state_test.go:131` documents `observeProcessing` but sits on `SetState`. Net about -15.

### 20. File layout follows PRs, not topics (organization, low)
- `serve_test.go` is 2,481 lines against a 2,500 ceiling and mixes status mapping, launch profile, plugins, flags, rendezvous, session lifetime and the API log.
- The ACP worker's unit tests are spread over `serve_acp_worker_test`, `_receipts`, `_replay`, `_srv`, `_input_contract` and `_recovery_outcome` (748 lines).
- Plan: after the deletions, move status mapping and flag plumbing out of `serve_test.go` and join the worker files. Net 0.

## Recommended sequence

1. Fix the already-satisfied wait (13) and rescue the fuzz-only behavior checks (6). These restore coverage.
2. Delete tests of test-only code (1, 12) and the rest of the fuzz-tagged files (6).
3. Fold the clear duplicates (8, 9, 11, 14), each with its mutation proof.
4. Build the native daemon helper (3) and the single ACP fixture (4), then use them (5, 10, 16, 17).
5. Move handler rules in-process (2), then deal with retirement waits and polls (7, 15).
6. Clean up copy matching, comments and layout (18, 19, 20).

Every deletion needs a before and after `scripts/ops/test-inventory.sh` diff and the seeded mutation named above.

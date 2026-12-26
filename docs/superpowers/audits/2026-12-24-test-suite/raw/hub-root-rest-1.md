# hub-root-rest-1: test audit

Scope: the 113 `cmd/evener-hub/*_test.go` files in slice hub-root-rest-1. 113 files, 37120 lines, 549 test and fuzz functions. Read in full or nearly: 35. Read in part: 18. Function inventory and pattern greps only: 60. No tests, builds or benchmarks were run. All paths are under `cmd/evener-hub/` unless stated. Line savings are estimates.

## Health

Behavior coverage is strong: most tests drive real hub code over a real websocket or a real child process and assert structured fields. The cost is in scaffolding. The same setup is hand-written again and again next to a kit function that already does it, and shared kits live inside topical test files. Four things need attention first: a coverage-era replay that discards about 80 results while being the only test caller of several auth helpers, fixed sleep windows in the voice stop-recovery tests, a 2-second sleep that a live-stack test depends on, and help-text copy used as an oracle in the deploy-flag tests. No product defect was found.

## Findings

### 1. Voice stop-recovery tests wait on fixed windows (high, flaky-risk)

`e2e_voice_stop_recovery_test.go`: poll loop 62-66, 500 ms negative window 70-76, 3 s negative window 127-133, 3 s sleep inside the read hook 169, nine 200 ms sleeps 195, 2 s negative window 197-203. About 10 s of these tests is fixed waiting. A negative window can only fail to notice a late interruption. Each test already ends with a barrier: the following `renewed` event (77-81, 134-138, 205-209) can only come from a surviving bridge, and `waitDelivery` on the played count (220-227) proves the receipts were processed. `RenewQueuedReadStaysSingleFlight` (235-319) already uses explicit entered/release channels.

Plan: signal from the hook when the read fails or its context ends, send the next renew, read `renewed`, then check `Interrupted` once. In the backlog test hold the first read on a release channel, send all nine receipts and the second renew, wait for the bridge to have read them, then release. Keep all four tests: each has a different hook failure. Seeded mutation: make the renewal handler return the budget's DeadlineExceeded, and separately shrink the control queue handling so overflow cancels the bridge; both must still fail.

Caution: the backlog test needs evidence that the ninth receipt overflowed while the read was held. If no such signal exists, keep one bounded wait there and say why in a comment.

### 2. FuzzAuthInstancesFactories is a coverage replay (high, weak-oracle)

`auth_instances_fuzz_test.go:27-432`. The fuzz argument is unused (`func(t *testing.T, _ byte)`, line 29), so every fuzz execution runs the same script. About 80 statements (83 grep hits for `_ =`) throw results away. The comment at 60-62 cites the `cov_*` driver family and the test data still says `COV_AUTH` (64) and `cov-sentinel-client-id` (125). It is registered at `scripts/fuzz/fuzz-targets.txt:535`, so fuzz budget is spent on a constant. Line 154 compares an exact error string.

This file is also the only test file naming `openAIStatusFromRecord`, `openAIRecordNeedsRefresh`, `authRecordFromTokens`, `effectiveHubAuthEnv` and `requiresCodex` (package grep), so deleting it whole would lose real assertions.

Plan: move the asserted parts (status table 73-106, token record 108-118, config 120-128, instanceIsCodex 144-152, env override 64-67, malformed and old-schema providers.toml 131-137 and 423) into ordinary tests beside `app_auth_test.go`. Replace the string check at 154 with a check that a non-Codex instance is refused. Delete the discarded calls and the fuzz-targets row. Before deletion run `test-redundancy unique` on this target; add a real assertion for any error arm the `app_auth_*` tests do not reach. This fits the settled cov_* ruling.

### 3. Sixteen force-stop fence tests repeat one scaffold (medium, duplicate-helpers)

`force_stop_deletion_ordering_test.go` tests at 25, 98, 171, 243, 317, 380, 465, 539; `force_stop_confirmed_stopped_cancellation_test.go` at 48, 91, 165, 210, 275, 330, 455; also `force_stop_deletion_fence_reservations_test.go:56`, `confirmed_stopped_shutdown_window_test.go:33`. Repeated: swap and restore the `deletionTargetState` global, build a deletion store, a WebConfig with a `forceStopControllerFunc`, a goroutine calling `forceStopThread`, `synctest.Wait`, then the same refusal checks.

These are not duplicates of each other. They pin different branches: reservation held, fallback, sibling alias, deferred entry drain, launch-held reservation, epoch rollback. One fold is safe: 91 (RechecksIdentity) into 330 (RefusalKeepsResumeCompletionValid), which repeats its setup and assertions, after moving 91's `HasActiveResume` check across.

Plan: `force_stop_helpers_test.go` with `stubDeletionState(t, fn)`, `startForceStop(t, cfg, ref)` returning a result channel, and `requireRefusedWithoutCancel(t, err, active, events)`. Use the existing `confirmedStoppedResumeFixture` (confirmed_stopped_cancellation:24) in 210, 330 and 455, which hand-build it. Gather the four small sibling files into the two larger ones. Risk: 275 and 455 depend on how many times `deletionTargetState` has been called (`calls > 2`, `calls > 4`); key those on held reservations instead, as `reservations_test` does with TryLock. Mutation: drop the under-reservation recheck in `forceStopThread`; the named table rows must fail.

### 4. doc_serve and doc_scratch tests: near copies and hand-made roots (medium, duplicate-tests)

- `doc_serve_test.go:265,279,293`: three format=400 tests with the same body. One table. 311 stays and proves no file read happens first. Drop the "format=raw" text check.
- `412`, `431` are contained in `552`, `571`, which issue both the raw and non-raw request and compare them. `446` and `586` differ only by format. One path-kind by format table; add the non-raw half to the symlink row.
- `467`/`605` unknown session, `627`/`651`/`672` truncation boundary, `492`/`511`/`534` verbatim bytes: three small tables. `511` also asserts absence of a removed HTML wrapper.
- `doc_scratch_serve_test.go:221` and `275` differ by which default base competes with the recorded one; `386` and `426` differ by scratch owner. Two two-row tables. Dead `_ = cwd` in 369-381.
- Artifact tests 710, 730, 753, 780, 992, 1024 and scratch tests 96, 113, 154, 185, 466, 207 are the same six checks on two different roots. Fold into one table with a root column; both roots keep every check.
- `901` accepts 404 or 503 though its name says NotFound. Decide the contract and pin one.

Mutation: drop containment for one root only; the row for that root must fail.

### 5. deploy_flags_test.go asserts help copy, four tests build Go programs (medium, weak-oracle)

Equality with production text constants: 803, 843, 873, 932-933, 1200, 1375-1378, 1525. Phrase checks: 812 ("clean checkout", "host's platform"), 846, 876, 892, 1225-1231, 1394, 469 ("execut"). testing.md forbids both. The same options-to-remedy selection is covered by 765, 791, 820, 835, 860, 926, 1175, 1277, 1328, 1368.

`nonEvenerGoBinary` (534) runs `go build` at each of 288, 341, 1328 and 1368.

Plan: one table over parseHubOptions and deployWiring asserting deployBinary, buildSource, deployDefault, ownExecutable and which remedy was chosen. The last one needs a small typed remedy kind on the wiring value in production; without it, assert only the structured fields and drop the text. Keep one wiring test through runMain (926). Drop 905 (contained in 926's no-flag row) and 1175 (contained in 1328's test-binary row plus the 1368 cause row). Fold rejections 247/262/362/460 and seam refusals 341/415/441 into tables using a sentinel error. Build the foreign binary once with sync.Once.

### 6. Unwatched-relay e2e sleeps 2 s for a relay tick (medium, flaky-risk)

`e2e_manager_session_test.go:447-451`: `time.Sleep(2 * time.Second)` waits for the relay idle tick (250 ms) and the withdrawal. On a loaded host the subscriber may still be attached, the approval card is raised and the test fails for no product reason. The assertion direction is safe: it cannot pass falsely.

Plan: wait on a fact. I did not find a wire field that exposes the subscriber count, so either cover the retained-relay decision in process with a scripted tick and shorten this e2e, or expose the withdrawal through a hub log line that the stack helper already reads. Do not lengthen the sleep.

### 7. Tests whose only subject is test code (medium, over-testing)

testing.md says never to test test-only helpers.

Delete: `daemon_retirement_e2e_test.go:428, 478, 513` (the harness watchdog, about 100 lines with the `testOnly*` fields and a 3 s sleep at 519); `e2e_manager_stop_test.go:440` (PID file reader); `e2e_manager_session_test.go:679`; `e2e_manager_roster_test.go:367`; `e2e_turn_control_test.go:552`; `doc_worktree_integration_test.go:482` (fixture images decode); `device_pairing_e2e_test.go:61, 154`; `endpoint_overlap_test.go:110`.

Keep, because they guard a safety rule that no product test would notice breaking: `e2e_manager_gate_test.go:11` (no SSH without both opt-ins) and `e2e_turn_control_test.go:936` (auth URLs redacted in failure logs).

Ask Jesse: `e2e_manager_stop_test.go:471-541` boots two full hub stacks to prove cleanup never kills a foreign PID. Holding the owned process handle in the helper gives that by construction. `e2e_manager_completion_test.go:9` checks the evidence parser of the opt-in SSH acceptance test, and is that parser's only default run.

### 8. Voice e2e kit sits in a topical file and the speech prologue is copied (medium, organization)

The kit (`voiceCorrectionStack`, `e2e_voice_correction_test.go:200-543`) is used across the `e2e_voice_*` files (15 package files name it); more helpers are at `e2e_voice_test.go:477-592` and in the stop files. The 13 voice files total 4,658 lines. The prologue "admit, continue, next, speech_start, openSpeaker, speechRequest, audio" is copied at `e2e_voice_stop_recovery_test.go:49-59, 108-118, 176-186, 271-278, 335-352`. Dead `gap, _ := ...; _ = gap` at 43/50, 91/109, 149/173, 242/268.

Plan: move the kit unchanged to `e2e_voice_helpers_test.go`, then add `f.playReply(t, input, reply, response, item)`. The dead variable goes by having `voiceStopRecoveryHub`'s callers discard with `_, _ =`. Do the move in its own commit.

### 9. Live-stack e2e: kit exists, callers inline it (medium, duplicate-helpers)

- 24 inline `thread/start` calls in 13 e2e files while `startLiveThread` exists (`e2e_control_without_turn_ids_test.go:607`): turn_control 58, 193, 307; control_invariant 174, 265, 348, 507; manager_acceptance 301, 317, 448; manager_stop 35, 200, 487; manager_roster 20, 74; model_switch 78, 214; manager_session 424; voice 78; voice_live 74; manager_remote 115; resume_prompt 39; midturn 41; startup_context 44. Some need LaunchOverrides, which the helper lacks.
- Shutdown errors are discarded in resume_prompt, midturn and model_switch; the helper reports them.
- Roster-gone poll copied at resume_prompt 80-96, midturn 81-97, model_switch 113-127 while `awaitDaemonGone` exists (`e2e_queue_prompt_exited_test.go:102`).
- Four transcript polls are one function with different predicates: `e2e_control_without_turn_ids_test.go:656, 693, 726, 754`.
- Alias-addressable poll copied at `e2e_manager_stop_test.go:87-98` and `258-269`.
- `e2e_manager_session_test.go:399-411` inlines `startE2EHubStack`.

Plan: `e2e_stack_helpers_test.go` holds the hub stack kit now at `e2e_turn_control_test.go:411-975` plus those helpers. Give `startLiveThread` one optional params editor, add `awaitTranscript(ctx, t, client, ref, what, pred)`, convert callers.

### 10. Fake evener daemon scripts are pasted per test (medium, missing-kit, cross-cutting)

24 hub test files contain a `launch-check` shell script and 25 lines hard-code `"protocol":"evener-appwire-v7"`, nine of them here: `child_provider_config_test.go:36, 437, 471, 617, 884`, `config_test.go:704`, `api_log_spawn_test.go:87, 156, 212`. A protocol bump edits all of them. `registeringFakeEvener` (`spawn_daemonlog_test.go:26`) and `writeFakeEvener` (`spawn_test.go:47`) are partial kits. In child_provider the three daemon scripts differ only in which environment keys they dump, and the capture of `spawnRemoveAll` plus the spawn-or-resume branch is repeated at 171, 333, 432, 467. `api_log_spawn_test.go:67` and `136` are the same four rows and script for Spawn and Resume. `provenanceArgValue` (`commit_provenance_spawn_test.go:11`) duplicates `argValue` (`spawn_test.go:1075`), except that it also reports presence.

Plan: `spawn_helpers_test.go` with `fakeEvenerScript(opts)` that formats `appwire.ProtocolVersion`, optional serve body, args file and env keys; `launchRetained(t, h, mode, req)` for the child_provider modes. Fold the api_log pair into one table with a mode column.

### 11. Published fake hub is hand-built (medium, duplicate-helpers, cross-cutting)

Listener, `/api/health` handler, record and publish are repeated at `endpoint_test.go:175-226, 245-292, 293-346, 508-541`; `attach_discovery_test.go:78-100` builds and publishes the record by hand around a real web server. `attachTestRecord` and `attachTestHealth` (`attach_bridge_test.go:344, 369`) already cover the record and health half. `restart_test.go` has nine more `/api/health` handlers (other slice). runMain dependency stubs repeat at endpoint_test 381-398, 452-466 and endpoint_overlap 28-45. Fixed 10 s deadline at `endpoint_test.go:589` where siblings use `testwait.Budget`.

Plan: `endpoint_helpers_test.go` with `publishFakeHub(t, stateRoot, opts)` built on the attach helpers.

### 12. config_test.go repeats write-and-load (medium, duplicate-helpers)

About 20 sites write hub.toml and call LoadConfig: 274, 293, 308, 332, 363, 381, 397, 441, 498, 572, 631, 644, 662, 819, 887, 925, 968 and `api_log_spawn_test.go:236-277`. Add `loadHubConfig(t, body) (Config, error)`. Fold the scalar overrides (274, 293, 308, 381) and api_log cases into one table; daemon_idle rejections 631, 644, 662 into one table; 229 into 239. 498 checks removal phrases: keep the refusal and the no-secret-leak check, drop the phrases. Move 696 (spawn argv) beside the spawn tests.

### 13. Error text used as the oracle (medium, weak-oracle, cross-cutting)

A regex found 29 sites; four in `endpoint_config_test.go` (96, 214, 254, 289) check that secrets are absent and are correct. The rest: deploy_flags (10, finding 5), config 684, 798, 878, config_refusal 35, 60, 83 (path naming; keep the path, it is data), harness_launch_diagnostic 83, 124, attached_only_lazy 496, attach_discovery 217, acp_discovery 43, endpoint_overlap 78, auth fuzz 154.

Two helpers matter most because callers trust them to identify a specific refusal: `requireConflict` (`e2e_control_without_turn_ids_test.go:815`, callers 447 "revision", 479 "no longer matches") and `threadBusyRefusal` (`e2e_manager_roster_test.go:390`, "thread has unresolved "). `appwire.Conflict` carries only the generic `ErrorConflict` (`appwire/errors.go:1027`), so there is no structured field to assert. Plan: assert the code and the unchanged state after refusal, or add an ErrorInfo value per precondition if a client also needs it. That is a wire change and needs Jesse's agreement.

### 14. daemon_retirement_e2e_test.go mixes a large harness and tests (medium, organization)

2,297 lines, of which roughly the first 1,480 are harness. DirectZero (1486) and HubZero (1553) share their body after launch: one table with a launch function. Helpers return errors that every caller turns into `t.Fatal`; taking `t` shrinks each call by two lines. The await-evaluation, await-settled, advance, wait-exit sequence becomes `f.retire(t)`. Move the harness to `daemon_retirement_helpers_test.go`.

### 15. seedPastProjectState is barely used (medium, missing-kit, cross-cutting)

`rpc_test_helpers_test.go:89` seeds a project directory, meta and past index. Seven files call it. `SaveSessionMeta(` appears 166 times in 74 hub test files. Slice sites that hand-roll the same steps: `doc_serve_test.go:32-50, 849-896, 918-954, 1080-1111, 1170-1206`; `doc_scratch_serve_test.go:34-60, 73-94, 221-268, 275-321, 329-363, 540-592`. Others named by grep and not checked for fit: answer_continuation_read 34, 221; endpoint_journey 61; acp_mcp_advertisement 38, 120; boot_resume_startup_unix 44; doc_worktree_integration 553. Convert the doc files first. Not every SaveSessionMeta site is a candidate; many re-save meta on purpose.

### 16. In-process upstream daemons are assembled inline (low, duplicate-helpers)

`acp_archive_test.go:411-450` and `451-490` build the same owner daemon (appserver, two handlers, httptest server, rendezvous record). `boot_resume_test.go:48` `answeringReplacementDaemon` is the same shape. `admission_resolution_test.go` has eleven ServeWebSocket servers by grep. Plan: extend `answeringReplacementDaemon` to take the thread it serves, and use it in both acp_archive tests; then look at admission_resolution, which I did not open.

### 17. One topic over many small files (low, organization)

- `attention_roster_question` (47), `_waiting` (44), `_clear_identity` (61) all test `attentionBroker` like `attention_subscriptions_test.go` (385). Merge into it, and add `requireNoRosterUpdate(t, sub)` for the select/default block repeated there. `_archive` and `_reconnect` test other layers and can stay.
- `frontend_hash_gaps_test.go` belongs in `frontend_hash_test.go`. "gaps" is a coverage label and its comments cite production line numbers (12, 27).
- `archive_project_use_test.go:165, 189, 212, 237` are four live-entry cases of the same rule: one table.

### 18. Few tests run in parallel (low, slow)

61 `t.Parallel()` calls in 16 of 113 files; 549 test and fuzz functions. Many cannot, since they swap package globals or use Setenv. Good candidates that do neither, from reading: most of `doc_serve_test.go` (its sibling doc_scratch already does it 13 times; 311 swaps `docOpen` and must stay serial), `acp_archive_test.go` tests without `acpTestHost`, `frontend_hash_test.go`. Do this after the folds and confirm with the race lane in CI.

### 19. Review history in comments (low, docs)

AGENTS.md puts review rounds and spec sections in commit messages. Sites: `force_stop_deletion_ordering_test.go:310, 370`; `force_stop_confirmed_stopped_cancellation_test.go:321, 444`; `force_stop_deletion_fence_reservations_test.go:43-45` (names a PR and commit); `confirmed_stopped_shutdown_window_test.go:15-16`; `config_test.go:767-770, 815`; `attached_only_lazy_test.go:50, 126, 156`; `effort_models_test.go:5`. Keep the invariant, delete the history.

### 20. The pairing-vector generator is a skipped test (low, never-runs)

`device_pairing_vectors_test.go:66` skips unless `EVENER_PAIRING_VECTORS_OUT` is set, then writes the iOS fixture. Nothing on the Go side notices when the committed `ios/Packages/EvenerKit/Tests/HubPairingTests/Fixtures/pairing-vectors.json` no longer matches the hub. Sealed envelopes and invitations are random, so a byte comparison is impossible. Plan: add a small default test that loads the committed file and checks that the hub's comparison code and invitation parsing accept each case, sharing the case table. This adds lines.

## Healthy, leave alone

`acp_archive_test.go` (structured refusals, real journals), `attention_subscriptions_test.go` (synchronous publish as barrier), `config_refusal_test.go`, `diagnostic_keyword_parity_test.go` (catches real drift between Go and TypeScript), `device_pairing_test.go`, `boot_resume_test.go`, `history_outline_rpc_test.go` (only 106 and 165 should call `seedFullViewTurns`, 549), and `e2e_control_invariant_test.go`, whose sampler waits on measured samples.

## Recommended sequence

1. Finding 1 and finding 2 (flakes and false confidence).
2. Finding 7 deletions and finding 5 (pure shrink, plus the remedy-kind decision).
3. Helper moves with no behavior change: 8, 9, 14. Then convert callers.
4. Folds: 3, 4, 10, 11, 12.
5. Finding 15 in the doc files, then package-wide with the owners of the other hub slices.
6. Findings 6 and 13, which need a design choice.
7. 16 to 20 as riders on the PRs that touch those files.

Each deletion needs the testing.md proof: a seeded mutation caught by the named survivor, unchanged coverage, and a `scripts/ops/test-inventory.sh` diff.

## Inventory

"read" means in full or nearly; "part" means the cited regions; "inventory" means function list and greps only.

| File | Lines | Tests | t.Parallel | Coverage of this audit |
|---|---|---|---|---|
| daemon_retirement_e2e_test.go | 2296 | 16 | 0 | part |
| deploy_flags_test.go | 1586 | 37 | 0 | part |
| doc_serve_test.go | 1289 | 45 | 0 | read |
| child_provider_config_test.go | 1210 | 16 | 0 | read |
| history_outline_rpc_test.go | 1166 | 19 | 0 | part |
| config_test.go | 984 | 26 | 3 | read |
| e2e_turn_control_test.go | 974 | 5 | 1 | part |
| e2e_control_without_turn_ids_test.go | 830 | 7 | 0 | part |
| e2e_manager_acceptance_test.go | 826 | 1 | 0 | inventory |
| e2e_control_invariant_test.go | 742 | 4 | 0 | part |
| doc_worktree_integration_test.go | 735 | 4 | 1 | part |
| e2e_manager_session_test.go | 729 | 5 | 0 | part |
| acp_archive_test.go | 671 | 16 | 0 | read |
| e2e_voice_stop_recovery_test.go | 656 | 8 | 0 | read |
| endpoint_test.go | 628 | 13 | 0 | read |
| force_stop_deletion_ordering_test.go | 603 | 8 | 0 | read |
| doc_scratch_serve_test.go | 592 | 16 | 13 | read |
| e2e_voice_test.go | 591 | 2 | 0 | inventory |
| e2e_voice_correction_test.go | 543 | 2 | 0 | read |
| e2e_manager_stop_test.go | 541 | 4 | 0 | read |
| attached_only_lazy_test.go | 524 | 12 | 0 | inventory |
| e2e_voice_live_test.go | 519 | 1 | 0 | inventory |
| e2e_voice_stop_test.go | 518 | 6 | 0 | part |
| force_stop_confirmed_stopped_cancellation_test.go | 510 | 7 | 0 | read |
| e2e_manager_descendant_watch_test.go | 497 | 1 | 0 | inventory |
| device_pairing_test.go | 453 | 12 | 6 | part |
| auth_instances_fuzz_test.go | 432 | 1 | 0 | read |
| acp_hub_restart_test.go | 420 | 2 | 0 | inventory |
| e2e_manager_roster_test.go | 412 | 3 | 0 | part |
| endpoint_config_test.go | 394 | 11 | 0 | inventory |
| boot_resume_test.go | 393 | 6 | 0 | part |
| attention_subscriptions_test.go | 385 | 11 | 11 | read |
| attach_bridge_test.go | 377 | 10 | 0 | part |
| admission_resolution_test.go | 371 | 9 | 0 | inventory |
| e2e_voice_recovery_test.go | 371 | 9 | 0 | part |
| acp_mcp_human_surfaces_test.go | 368 | 3 | 0 | inventory |
| discovery_paging_test.go | 354 | 9 | 8 | inventory |
| attention_roster_reconnect_test.go | 352 | 1 | 1 | read |
| acp_launch_test.go | 351 | 10 | 0 | inventory |
| api_log_spawn_test.go | 336 | 6 | 0 | read |
| archive_project_use_test.go | 336 | 10 | 0 | part |
| e2e_model_switch_test.go | 317 | 2 | 0 | part |
| endpoint_public_url_test.go | 314 | 6 | 0 | inventory |
| e2e_test.go | 308 | 3 | 0 | inventory |
| answer_continuation_read_test.go | 296 | 2 | 0 | inventory |
| endpoint_overlap_test.go | 295 | 3 | 0 | read |
| endpoint_journey_test.go | 291 | 3 | 0 | inventory |
| attach_discovery_test.go | 279 | 5 | 0 | inventory |
| doc_download_test.go | 271 | 12 | 0 | inventory |
| e2e_voice_question_order_test.go | 269 | 2 | 0 | inventory |
| doc_serve_revision_test.go | 246 | 9 | 0 | inventory |
| acp_child_archive_gates_test.go | 227 | 5 | 0 | inventory |
| e2e_manager_remote_test.go | 221 | 2 | 0 | inventory |
| harness_launch_diagnostic_test.go | 210 | 7 | 0 | inventory |
| e2e_voice_intent_recovery_test.go | 208 | 2 | 0 | inventory |
| acp_mcp_advertisement_test.go | 202 | 5 | 0 | inventory |
| device_pairing_vectors_test.go | 201 | 1 | 0 | read |
| e2e_manager_question_continuation_test.go | 198 | 1 | 0 | inventory |
| e2e_voice_barge_test.go | 198 | 2 | 0 | inventory |
| e2e_retire_overlap_test.go | 196 | 1 | 0 | inventory |
| e2e_voice_presentation_test.go | 195 | 2 | 0 | inventory |
| e2e_voice_arm_provenance_test.go | 192 | 3 | 0 | inventory |
| acp_child_delete_ownership_test.go | 190 | 4 | 0 | inventory |
| acp_queue_control_test.go | 186 | 1 | 0 | inventory |
| device_pairing_e2e_test.go | 186 | 3 | 0 | read |
| e2e_queue_prompt_exited_test.go | 173 | 1 | 0 | part |
| e2e_resume_prompt_midturn_test.go | 173 | 1 | 0 | read |
| doc_child_worktree_integration_test.go | 171 | 1 | 0 | inventory |
| e2e_voice_history_test.go | 163 | 2 | 0 | inventory |
| e2e_host_temp_bases_test.go | 161 | 1 | 0 | inventory |
| force_stop_deletion_fence_reservations_test.go | 146 | 1 | 0 | read |
| e2e_manager_ask_fence_test.go | 141 | 1 | 0 | inventory |
| context_alias_wait_cancellation_test.go | 139 | 2 | 0 | inventory |
| e2e_voice_questions_test.go | 138 | 1 | 0 | inventory |
| e2e_resume_prompt_test.go | 134 | 1 | 0 | read |
| e2e_manager_queue_control_test.go | 132 | 0 | 0 | inventory |
| e2e_startup_context_test.go | 130 | 1 | 0 | inventory |
| ask_fence_input_test.go | 122 | 2 | 0 | inventory |
| acp_child_cold_read_test.go | 121 | 2 | 0 | inventory |
| discovery_degraded_row_test.go | 121 | 3 | 3 | inventory |
| cli_flags_test.go | 116 | 2 | 4 | inventory |
| boot_resume_startup_unix_test.go | 109 | 1 | 0 | inventory |
| confirmed_stopped_shutdown_window_test.go | 109 | 1 | 0 | read |
| ask_identity_carrier_test.go | 106 | 4 | 4 | inventory |
| attention_roster_archive_test.go | 99 | 1 | 0 | read |
| diagnostic_keyword_parity_test.go | 97 | 2 | 0 | read |
| e2e_voice_audio_recovery_test.go | 97 | 1 | 0 | inventory |
| frontend_hash_test.go | 96 | 5 | 0 | read |
| attention_remote_notify_test.go | 95 | 1 | 0 | inventory |
| e2e_manager_watch_replacement_test.go | 91 | 1 | 0 | inventory |
| config_refusal_test.go | 89 | 3 | 0 | read |
| diagnostic_capture_test.go | 88 | 0 | 0 | inventory |
| e2e_queued_input_under_ask_test.go | 86 | 1 | 0 | inventory |
| effort_models_test.go | 86 | 1 | 0 | part |
| deploy_default_e2e_test.go | 84 | 1 | 0 | inventory |
| commit_provenance_spawn_test.go | 81 | 5 | 0 | read |
| attention_ask_remote_test.go | 78 | 1 | 0 | inventory |
| daemon_token_e2e_test.go | 72 | 1 | 0 | inventory |
| acp_discovery_test.go | 65 | 1 | 0 | inventory |
| ask_page_relay_test.go | 62 | 1 | 0 | inventory |
| attention_roster_clear_identity_test.go | 61 | 1 | 1 | read |
| endpoint_state_root_test.go | 56 | 1 | 0 | inventory |
| discovery_cursor_test.go | 54 | 2 | 2 | inventory |
| force_stop_alias_deletion_test.go | 53 | 1 | 0 | read |
| frontend_hash_gaps_test.go | 49 | 2 | 0 | read |
| doc_serve_confinement_test.go | 48 | 2 | 0 | inventory |
| attention_roster_question_test.go | 47 | 1 | 1 | read |
| attention_roster_waiting_test.go | 44 | 1 | 1 | read |
| acp_permission_test.go | 41 | 1 | 0 | inventory |
| e2e_manager_gate_test.go | 41 | 1 | 0 | read |
| e2e_manager_completion_test.go | 36 | 1 | 1 | read |
| e2e_concurrent_cases_test.go | 34 | 0 | 0 | read |
| doc_serve_fifo_unix_test.go | 24 | 1 | 0 | inventory |

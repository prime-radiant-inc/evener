# hub-root-rest-3: test audit

Scope: 127 files, 35,878 lines, 604 top-level Test/Fuzz/Benchmark functions, all `cmd/evener-hub/*_test.go`.
Paths below are relative to `cmd/evener-hub/` unless they start elsewhere.
Method: reading, grep and git log only. No test, build or mutation was run, so every "duplicate" below still needs its seeded-mutation proof at PR time. Line deltas are estimates.

## Health

The behavior tests (resume/stop ownership, Manager watch, remote document reads, voice, schedules) are strong: real servers, typed errors, few sleeps. The weight comes from three places:

1. Statement-coverage files added by "improve statement coverage across all Go modules (#371)" and its follow-up. They hold one-assertion clones, tests that cannot fail, and one permanent skip.
2. Fixtures copied by hand: fake `evener` scripts, the hub-restart seam preamble, the Manager-watch stack, the scripted remote hub, scripted resume children.
3. Fuzz targets that do not fuzz: selector-driven tables, and one target whose 14 routes all no longer exist.

No product defect was found. Two production functions have only test callers.

## Read coverage

- **Read closely:** spawn_test, spawn_daemonlog{,_coverage,_gaps}, spawn_gaps, spawn_main_fuzz, web_covtest, web_session_coverage, web_settings{,_gaps}, web_api_tree_{gaps,divergence}, web_api_delete_helpers, web_core_api, webnext, rpc_threads_fuzz, thread_data_fuzz, session_live_fuzz, web_appwire_fuzz, web_fuzz, web_mutating_fuzz, sandbox_selftest, resume_lifetime, restart, remote_hub_source_rpc, rpc_test_helpers, scripted_rpc_source, web_promote, web_cancel, session_reads, the seven small remote_* row files, session_observation_{shared,resync,rotation,rotation_gap,admission,remote_admission,reconnect,answer,threadread_support}.
- **Partly read:** schedule_{adapter,rpc,integration}, testmain, session_image_route, session_document_route, web_api_tree, web_test, session_tools, session_tools_hub_control, session_observation, session_observation_pagination, thread_metadata_read, skill_input, voice_{http,realtime,delete,bridge_input_abort}, scratch_*, tutorial_{tours,extensions,receipt,daily,driver,recovery_provider}.
- **Function list or grep only:** transcript_window_continuation, transcript_canonical_store, speech, replay_fuzz, web_api_navigation*, spawn_nice*, spawn_detach*, spawn_launchcheck_orphan, session_delete_cancellation, session_input, session_creation, session_file_resolve, session_tools_hub_{payload,job_stop}, session_tools_remote_input, session_controls*, update_e2e, remaining voice_* and tutorial_*, and the other small files. No finding claims anything about the inside of these beyond what grep shows.

## Findings

### 1. The fake `evener` binary is hand-written in many tests (medium, missing-kit, cross-cutting)
The launch-check + serve + rendezvous shell script is repeated at spawn_test.go:175 (twice), :850, :899, :1001, :1819, :1866 and :2118. Half-helpers exist: `writeResumeFakeEvener` spawn_test.go:269 and `registeringFakeEvener` spawn_daemonlog_test.go:26. The literal `evener-appwire-v7` is on 30 lines in 8 files (spawn 14, child_provider_config 5, resume_lifetime 3, api_log_spawn 3, app_rendezvous_starvation 2, and 1 each in provider_availability, config, app_rpc_model_list), so a protocol bump edits all of them. `writeFakeEvener` lives in topical spawn_test.go:47 and is used from 10 files.
**Fix:** `spawn_helpers_test.go` with `writeFakeEvener`, one script builder (launch-check JSON, serve body, `appwire.ProtocolVersion`), and the shared env/arg helpers. Then split spawn_test.go (2,667 lines, over the 2,500-line guide) into args, rendezvous wait, launch check, credential gate and ACP diagnostics. Net about -150.

### 2. spawn_test.go has clone families that belong in tables (medium, duplicate-tests)
- Launch-check refusals :1268, :1406, :1418, :1426 repeat the matrix at :2074 (both entry points by secret / not JSON / wrong protocol / missing binary) and :1307. Only the positive `[redacted]` check in :1426 is new; move it into the secret row.
- Model-contract clones :1084, :1113, :1148, :1182, :1232 become one table.
- ACP pairs run the same worker twice: :2364/:2627 and :2446/:2640. The second pair waits out a real 500 ms timeout each.
- Argument builders :56/:104 and :129 with spawn_gaps_test.go:17/:26/:35 fold into two tables. :374 only checks by reflection that a field name is absent.
Net about -225. Survivors: :2074, :1307, :1443, the merged tables.

### 3. Daemon-log coverage files repeat the behavior file (high, duplicate-tests)
spawn_daemonlog_coverage_test.go (432) and spawn_daemonlog_gaps_test.go (199) against spawn_daemonlog_test.go (714):

| Coverage test | Survivor in spawn_daemonlog_test.go |
|---|---|
| coverage:142 name sanitizes | :497 |
| coverage:261, :278 removeIfPending | :456 |
| coverage:374, gaps:48 large source | :582 |
| coverage:201 adopt renames | :45 |
| coverage:413 resume with existing log | :162, :201 |
| coverage:401 empty reader | gaps:148 short read |

- gaps:108 is an unconditional `t.Skip`. It never runs.
- gaps:48 is named `StatError`; its comment says it tests something else.
- coverage:124 and gaps:86 assert only that no error came back.
- gaps:171-199 reimplements `bytes.Contains` and `min`; gaps:48 matches the copy "[hub] earlier output dropped".
**Fix:** keep the unique error branches (empty run dir, mkdir failure, CreateTemp failure for each opener, directory source, negative size, copy error, missing tail file, close, cleanup) as a table in spawn_daemonlog_test.go; delete both files. Net about -430.
**Mutations to prove it:** drop the name sanitizer; drop the `pending` guard; raise the retained-bytes cap; skip the rename in adopt; accept a short copy.

### 4. web_covtest_test.go is a statement-coverage file (medium, over-testing)
588 lines, `TestCov*` names, which the naming rule forbids. Eleven `favoriteSessionSourceQuality` tests (:148-:285), four `mergeFavoriteAuthorityQuality` (:64-:111) and smaller families are one-row clones. :583 is the same call and assertion as web_api_delete_helpers_test.go:165. :570 repeats the escape check in webnext_test.go:169. :28 repeats web_core_api_test.go:23.
**Fix:** two or three tables in the topical files; rehome the real behavior tests :462, :501, :521. Delete the file. Net about -260.

### 5. Coverage-era tests with oracles that cannot catch the bug they name (high, weak-oracle)
- spawn_gaps_test.go:135: the guarded branch's body is `_ = err`, so the check cannot fail.
- web_session_coverage_test.go:13 "ByRef" passes two equal strings, so `app_pin_section.go:220` returns before the ref comparison at :224. Bare `abc` against `local:abc` in the requested position is untested here.
- web_api_delete_helpers_test.go:180 "ArchiveError" asserts there are no errors.
- web_api_tree_gaps_test.go:111 says it covers a same-ref conflict across sources but uses two different refs. :99 and :161 check only `len`.
- web_settings_gaps_test.go:43 `Contains(got, "B")` also passes for KB and MB.
- web_core_api_test.go:64-:83 discards the results of nine routes and both `writeAPIWireError` calls.
- spawn_test.go:517 and :549 accept any error instead of `errRendezvousTimeout`.
**Fix:** correct the oracle or delete the row; fold uniqueStrings (4), favoriteRemoteThreadRef (3) and favoriteRemoteOwnerships (6) into tables. Net about -170.

### 6. FuzzWebMutatingHandler reaches no mutating route (high, over-testing)
web_mutating_fuzz_test.go:30-47 lists 14 routes. Eight are `/__retired__/` tombstones. `/api/spawn` and `/api/models` have no mux entry (web.go:321-368), so they fall through to `handleIndex`, which serves the SPA shell (web.go:408). The four "Active form-action routes" `/s/{id}/steer|queue|drain-as-steer|promote-queued` hit the `default: http.NotFound` arm of `handleSession` (web_workspace.go:26-34). The target reports safety for handlers that are gone. It is registered at scripts/fuzz/fuzz-targets.txt:264 with 9 corpus files.
**Fix:** delete the target, its registry line and its corpus; keep `installDenyTransportTB` where finding 8 puts it. Mutations go through AppWire, which `FuzzAppWireDispatch` covers. This removes a dead target, not gate tooling. Net about -155, plus corpus files.
**Mutation:** make a mutating AppWire handler panic on its params; `FuzzAppWireDispatch` seeds must fail.

### 7. Four fuzz targets are selector-driven unit tests (medium, organization)
- rpc_threads_fuzz_test.go:17 has 14 selectors and barely uses its bytes. :176 takes `selector % 11` but defines only cases 5 to 8, so 7 of 11 seeds do nothing; case 8 asserts nothing.
- thread_data_fuzz_test.go:61: 6 fixed variants; case 1 asserts nothing.
- session_live_fuzz_test.go:16: 3 variants; case 2 discards every result.
- spawn_main_fuzz_test.go:23: 6 variants, one for Windows. `TestSpawnMainFaultSeams` :169 bundles checks repeated at spawn_test.go:380 and :534.
They are registered at fuzz-targets.txt:542, :544, :545, :547, :548 and have no corpus under testdata/fuzz.
**Fix:** named table tests for the cases that assert something, delete the rest, remove the five registry lines. Net about -150.

### 8. Two copies of the deny-network transport installer (low, duplicate-helpers)
web_appwire_fuzz_test.go:35 `installDenyTransportTB` and sandbox_selftest_test.go:44 `installDenyTransport` have the same body. Keep one that takes `testing.TB`, beside sandbox_test.go. Net about -20.

### 9. Production functions with only test callers (medium, dead-code)
`writeAPIWireError` web_api.go:23 and `splitProviderModel` web.go:473 are called only from web_core_api_test.go:64-:66 and web_covtest_test.go:395-:403. `envLookup` spawn.go:1444 has no production caller either, but child_provider_config_test.go uses it heavily.
**Fix:** delete the first two with their tests; move `envLookup` to the spawn helpers and drop spawn_gaps_test.go:171-:194. Keep `statusForWireError`, which image_proxy.go:87 uses. Net about -60.

### 10. Hub-restart seam preamble copied (medium, missing-kit, cross-cutting)
Saving and restoring `hubRestartSupported`, `hubLaunchEntrypoint`, `errHubLaunchEntrypoint`, `hubProcessStartedAt`, `scheduleHubRestartOnly` and `hubUpdateMu` is written out at restart_test.go:33, :108, :226, :596, :796. `previousSupported` also appears on 23 lines of app_restart_test.go, 8 of app_update_check_fields_test.go, 4 of app_restart_unix_test.go and 2 of app_host_running_test.go. The predecessor hub (mux, `/rpc`, `/api/health`, AuthGuard) is rebuilt four times.
**Fix:** `stubHubRestart(t, opts)` plus one `predecessorHub(t, ...)`. Net about -160 across the package.

### 11. TestHubRestartCommandRediscoversSuccessor is a 370-line string-switched case list (medium, organization)
restart_test.go:176-545. 21 cases are bare names, and behavior is picked with prefix, suffix and equality tests on the name. Two cases wait out `--timeout 1s`; :104 and :835 wait 300 ms.
**Fix:** a struct table with hooks, split by topic: config identity, successor discovery, metadata pruning. Fold identity rows into the unit tests at :685 and :718 only where a mutation proves the overlap. Net about -60.

### 12. Scripted resume child and confirmed-stop seeding copied (medium, missing-kit)
`startResumeChild = func` is scripted at resume_lifetime_test.go:122, :205, :430, :523, :641, :678, :747, :842, :1225, and in child_provider_config_test.go:488 and acp_archive_test.go:281. The force-stop seeding sequence repeats at resume_lifetime_test.go:241, :291, :336, :597, :732, :937, :990, :1097 and in 13 other files. Comments at :820, :977, :1024, :1081, :1209 name a review tool instead of the invariant.
**Fix:** one scripted child (waiting, killed, allowExit, kill error) and `confirmedStoppedLocks(t, aliases, current)`. Keep :415 and :510 separate: :510 adds a disconnected caller. Net about -180.

### 13. Remote-hub RPC tests ignore their own helpers (medium, duplicate-helpers)
Twelve tests in remote_hub_source_rpc_test.go (:262, :304, :349, :421, :482, :585, :652, :716, :788, :887, :954, :1015) repeat handler, source, server and dial. `scriptedRemoteHubReplying` :51 and `scriptedRemoteHubParams` :66 are in the same file, yet :304, :349 and :421 decode by hand. `newScriptedRemoteClient` :182 rewrites the responder loop of :86.
**Fix:** `remoteHubRPC(t, handle)` returning client and recorded calls, in a remote-hub helpers file. Merge :349 into :421, keeping its OlderCursor continuation. Net about -250.

### 14. The Manager-watch stack is rebuilt in every test (medium, missing-kit)
`&boundSessionOperations{` appears in 14 files. The block of daemon, identity, upstream, rendezvous entry, source, registry, server, operations and binding is written out at session_observation_test.go:34, :106, :189, :519, :637, session_tools_test.go:95 and session_reads_test.go:901. The lighter relay form already has a kit, `newObservationRotationHarness` session_observation_rotation_gap_test.go:23, but the sibling session_observation_rotation_test.go:21 writes it out again, as does session_observation_resync_test.go:19.
**Fix:** move the existing harness to `session_observation_helpers_test.go` and adopt it in rotation and resync; add one real-daemon sibling for the seven sites above. Fold remote admission: session_observation_test.go:106 becomes a "peer does not advertise session tools" row in session_observation_remote_admission_test.go:16. Net about -300.

### 15. Seven files hold one remote-row table (low, organization)
remote_{tasks,model,turn_ended,last_message,subagent_tally,failure,question}_test.go: 323 lines. remote_model:30 and remote_last_message:16 share the whole online/offline fixture. The alias halves (remote_model:15, remote_turn_ended:16, remote_subagent_tally:14) are covered for the alias by the whole-entry comparison at remote_tasks_test.go:25, whose comment says no per-field test is needed.
**Fix:** one `remote_row_projection_test.go` with a table. Before dropping the three per-field tests, add their root-side assertions to remote_tasks:25, which does not yet check root model, turn end or tally. Net about -110.

### 16. web_promote and web_cancel are near-clones (low, duplicate-tests)
web_promote_test.go:67 and web_cancel_test.go:79 differ by method and echo field. File comments describe a REST route that does not exist. Harnesses build a `WebServer` the test discards.
**Fix:** one queued-row relay table on `dispatchAppwire`; keep the `Send: false` capability case and the removed-text echo. Net about -110.

### 17. Three general scripted sources and an unadopted handshake helper (medium, missing-kit, cross-cutting)
`scriptedAppSource` (web_test.go:334), `exactRPCSource` (scripted_rpc_source_test.go:13) and `scriptedSource` (schedule_adapter_test.go:675) do the same job, and 26 files embed the first in one-off structs. `exactDispatch` (scripted_rpc_source_test.go:93) overlaps `dispatchAppwire` (rpc_test_helpers_test.go). The raw `Initialize(ctx, appwire.InitializeParams...)` call appears about 110 times in 47 files, although `mustInitializeHubClient` exists.
**Fix:** move `scriptedAppSource` out of web_test.go into a helpers file and give it function fields; retire `exactDispatch`; adopt the handshake helper as files are touched. No sweep PR. Net about -100.

### 18. Schedule fixtures live in a topical file (low, organization)
schedule_adapter_test.go:36-760 is the provider, daemon, spawner and web fixture used by schedule_rpc_test.go and schedule_integration_test.go. Move it unchanged to `schedule_helpers_test.go`; the adapter file drops to about 850 lines. Net 0.

### 19. testmain_test.go tests test infrastructure (medium, over-testing)
1,001 lines: a call-graph classifier (:548-:704) decides whether to pre-build binaries, and :91-:400 and :722-:790 test that decision by re-executing the binary. :315/:340 and :367/:389 are near-identical helper/parent pairs. testing.md says not to test test-only helpers. The comments justify the classifier with past CI ceiling breaches, so I would not delete it on this evidence.
**Fix:** merge the two pairs into one parametrized probe and move the live-stack machinery and its tests to `live_stack_warm_test.go`. Whether a naming rule could replace the classifier is a question for Jesse. Net about -50.

### 20. TestManagerHumanControlsParity checks its own list (medium, weak-oracle)
session_tools_hub_control_test.go:20. The closing check says "schema-advertised action ... has no real-owner behavior case", but compares the case table with a second hand-written list of the same 20 names and a literal `20`. A new action cannot fail it. `names` is filled inside `t.Run`, so running one subtest with `-run` fails the parent. A 20-arm switch restates each payload.
**Fix:** put the payload in each row, delete the count and list, or derive the actions from the control-request type if that is a one-liner. Net about -55.

### 21. Small folds (low, duplicate-tests)
- web_test.go:161, :216, :280, :297: four session-image tests, one saved-session fixture. About -80.
- session_image_route_test.go:90 sends the request :47 already sent; move the header checks there. About -25.
- web_api_tree_divergence_test.go:16, :52, :80, :105: table with web_api_tree_test.go:408-573. About -50.
- webnext_test.go:144 pins an env var that no production code reads. Survivors :123 and :218. About -25.
- web_settings_test.go has 53 lines and no tests; its helpers serve app_rpc_settings_overview_test.go. Move them there.
- tutorial_tours_test.go:22, tutorial_receipt_test.go:279 and :509 all test that `captureCheckpoint` refuses failed evidence; make one table. About -20.
Net about -200.

### 22. Wall-clock waits that slow or destabilize tests (low, flaky-risk)
session_observation_pagination_test.go:158 waits 500 ms to show that nothing arrives, and :184 gives recovery 2 s of wall time inside a 10 s context, which a loaded runner could exceed. voice_realtime_test.go uses 10 to 30 ms negative waits, which can miss a late event but cannot fail falsely. web_api_tree_test.go:34 compares a process-wide malloc count, which background goroutines can move. None of these was observed failing.
**Fix:** drop the 2 s timer and rely on the context; replace the 500 ms wait with an ordered marker event, as session_observation_shared_test.go does. Net about -8.

### 23. Two opt-in tutorial tests run nowhere (low, never-runs)
CI runs only `^TestTutorialTours$` (docs-site/scripts/tours/refresh.mjs:65, from .github/workflows/docs.yml:48). `TestTutorialFirstProviderWeb` tutorial_provider_test.go:30 and `TestTutorialBrowserCacheEnvironment` tutorial_browser_cache_test.go:12 need the same variable and are not in that pattern. The first is the only browser journey from an empty configuration; it is documented as a manual command.
**Fix:** widen the pattern in one full-matrix docs CI step, or delete the cache test and record the first as manual. Net about +5.

### 24. Task-page test keeps the old algorithm as its oracle (low, weak-oracle)
session_reads_test.go:215 reimplements the previous paging loop and compares error strings. Assert properties instead: encoded size under the cap, `NextOffset` correct, no task clipped or skipped. `TestManagerReadTaskPageRespectsSerializedCap` in the same file already does this for one shape. Net about -40.

## Recommended sequence

1. **Tell the truth first:** 6 (dead fuzz routes), 5 (broken oracles), 3's permanent skip, 20.
2. **Coverage-wave pruning:** rest of 3, then 4, 9 and 7. One PR per topic, each with its mutation table and equal `go test -cover`.
3. **Move-only PRs:** 18, 8, 19's file move, the helpers part of 1.
4. **Kits, one per PR, adopted at every listed site:** 10, 12, 13, 14, then the rest of 1.
5. **Table folds:** 2, 15, 16, 21, 24, 11.
6. **As files are touched:** 17, 22, 23.

Estimated total: about -3,200 lines gross. Part of that is outside this slice (findings 1, 10, 12, 17), and findings 4 and 9 overlap slightly.

## Rulings

Nothing here argues against a settled ruling. Findings 3 to 5 apply the coverage-wave ruling to files that kept `coverage`, `gaps` or `TestCov` names after the cov_* prune. Findings 6 and 7 remove fuzz targets and registry lines, not gate tooling.

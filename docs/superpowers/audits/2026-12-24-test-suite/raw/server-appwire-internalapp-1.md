# Audit slice: server-appwire-internalapp-1

147 files, 32,011 lines: `appwire/*_test.go`, `appwire/appwiretest/*`, `internal/appserver/*_test.go`, `internal/appprojector/*_test.go`.
Read-only audit. No test, build or lint was run, so every "survivor" claim below comes from reading and still needs its seeded mutation. Line counts come from a function-length script; net LOC figures are estimates.

## Coverage of this audit

- **Read in full:** about 55 files. appwire: the cov_rhub, client, stream_transport, types, protocol, client_presend, client_history, client_keepalive(+log), ws_transport_observer, fuzz, golden, host_*, mutation_params, jsonrpc*, refs, search, pinning, daemon, transcript_display, keybindings files, and all of appwiretest. appserver: server, force_stop_enqueue_barrier, admission_uniform, websocket_recovery_response, websocket_keepalive(+cancel), upgrade_required, router_seqfuzz, dispatch, handlemessage_fuzz, session_tools_bind_*. appprojector: appwire_projection*, project_fuzz.
- **Read in part:** websocket_dispatch, websocket_backpressure, delegate_projection, appstack_seqfuzz, hub_multisession_seqfuzz, session_activity, ws_transport (first 420 lines), session_tools_connection, types_mcp_oauth.
- **Function names and lengths only:** the rest, including subscriptions, history_*, fanout_*, admission_resolution, request_admission, websocket_worker_queue, client_session_tools*, errors, input, paging*, lifecycle, clone*, execution_status, session_observation. No claim is made about their quality.

## Inventory

| Area | Shape |
|---|---|
| appwire | Wire-shape tests, client and transport behavior, catalog pins, 5 fuzz targets. The behavior tests (`client_history_test.go`, `stream_transport_test.go`) are good; `client_history_test.go` is the synctest model to copy. |
| appwire/appwiretest | Fake transport, typed calls, `FillNonZero`. 46 Go files mention the package path. |
| internal/appserver | Real-socket dispatch and admission tests, capture/hydration tests, two rapid lanes. |
| internal/appprojector | One projector, mostly construct/project/type-assert tests. |

Counts (grep, this slice): 133 `time.After(`, of which 56 are one-second bounds and 16 are millisecond literals; 50 `range Methods` / `range Notifications` / `CatalogMethodNames(` hits in appwire tests; 58 lines citing a review round, ticket or issue number; 27 files under 50 lines.

## Findings

### 1. Two "coverage sweep" seeds re-run ordinary tests inside fuzz replay (high, coverage-tracking)
- `appwire/registered_coverage_evenerfuzz_test.go:21` re-runs a hand-kept list of ordinary tests when `frame_fuzz_test.go` sees the magic seed `appwire-registered-coverage-sweep-v1`. `coverFailureBranches` (:111, 98 lines) swaps package variables and discards results (`_, _ = (ID{}).MarshalJSON()`, `_ = json.Unmarshal(...)`).
- `internal/appprojector/project_fuzz_test.go:170` `projectCoverageSweep` re-runs 12 ordinary tests on seed `\x00coverage-sweep`.
- `internal/appserver/appstack_seqfuzz_test.go:15` `exerciseAppserverStack` (`ServerName: "coverage"`) runs deterministic code, mostly discarding results, in every rapid iteration of `TestRouterSeqFuzz`.
- Effect: fuzz coverage counts lines no fuzz input reached and no assertion checked.
- **Seams kept alive only by this:** `readWebSocket` and the `decodeFrame` override (ws_transport.go:16,18), `marshalRecordedFrame` (frame_recorder.go:14), `marshalLaunchConfig` / `unmarshalLaunchConfig` / `marshalModelFallbacks` (types_auth_commands.go:656-658), `unmarshalMessageFrame` (jsonrpc.go:14), the `marshalWSMessage` override (ws_transport.go:12). AGENTS.md allows a test-only seam only with a behavior test that needs it.
- **Keep:** `pingWebSocket` (ws_transport_test.go:299) and `writeWebSocket` (ws_transport_test.go:478) have real tests.
- **Fix:** delete both registered_coverage files, the hook and seed. Call `json.Marshal` and friends directly; `marshalWSMessage` and `decodeFrame` have direct test callers, which switch to `json.Marshal` and `UnmarshalJSON`. Delete `projectCoverageSweep`; append its unlisted kinds (ModelRetry, SessionNameChanged, ToolCallRepaired) to `projectorCases`. `exerciseReceiveLoops` asserts and is also called by websocket_trace_test.go:398: move it there and give it its own plain test. Keep the asserting part of `exerciseWebSocket` as one plain test; drop the rest and the call at router_seqfuzz_test.go:88. Net about -420.
- **Risk:** measured fuzz coverage falls. That is the correction, and should be said in the PR.

### 2. Queued-send tests can pass without queueing (high, weak-oracle)
- `stream_transport_test.go:741` `TestStreamTransportQueuedSendHonorsCancel` calls `cancelQueued()` straight after `go tr.Send(...)`. Send's entry `ctx.Err()` check can satisfy it.
- `stream_transport_test.go:772` `TestStreamTransportQueuedSendSeesPoison` has the same race against the entry `poisonErr()` check.
- `client_presend_test.go:98` `TestClientRequestReportsAPreSendCancellationAsNotSent` sleeps 50ms, then cancels and releases the holder. With the `ctx.Done()` arm of `acquireSendSlot` (client.go:397) deleted, the released slot is taken and the post-acquire check still returns `RequestNotSentError`, so it passes.
- The file states the rule itself at :232: cancelling straight away "proves nothing".
- **Fix:** run the first two in `synctest.Test` with `synctest.Wait()` before the cancel or poison (precedent: client_history_test.go). Delete the third; `TestClientRequestQueuedBehindAStuckWriteReturnsNotSentOnCancel` (:220) keeps the holder parked and catches it. Net about -45.
- **Mutations:** delete `case <-ctx.Done()` in `StreamTransport.Send`'s token select; delete the post-lock poison re-check; delete the `ctx.Done()` arm in `acquireSendSlot`.

### 3. Per-method catalog pins restate the catalog (medium, over-testing)
- The same "find entry, check scope, Params type, Result type" body: protocol_test.go:42, 219, 251, 283, 560, 689, 780, 799; daemon_test.go:230; git_head_test.go:18; mobile_pairing_test.go:7; rename_test.go:5; search_test.go:76; spawn_slashcatalog_test.go:28; pinning_test.go:9; host_deploy_test.go:31; host_operations_test.go:31; host_running_test.go:31; host_plan_test.go:33; session_activity_test.go:9, 113; types_mcp_oauth_test.go:39, 78; protocol_notes_test.go:19.
- One lookup helper exists four times: host_deploy_test.go:17 (generic), host_plan_test.go:19, host_operations_test.go:18, host_running_test.go:18.
- **Survivors for scope and presence:** `TestDaemonRouterMatchesCatalog` (server/appwire_catalog_test.go:14) and `TestHubRouterMatchesCatalog` (cmd/evener-hub/appwire_catalog_test.go:20) compare names per scope with the registered routers.
- **Survivor for types:** `TestGeneratedFileCurrent` (internal/appwirets/emit_test.go:796) and `lint-generated`. This is weaker: a wrong type that is also regenerated shows as a diff in review, not a failure. The pins only restate the catalog line, so I judge that acceptable.
- **Keep:** both WellFormed tests; `TestConnectionAndReservedMethodsCataloged` (:542), because the router tests exclude connection methods and do not cover unimplemented ones; the `MethodResultArms` checks; the `IsHostRequestMethod` assertion; the MCP secret-field checks. Net about -520.
- **Mutation:** flip `evener/search` to ScopeBoth; the daemon router test must fail.

### 4. Shape tests select by index and have already drifted (medium, weak-oracle)
- `params_fuzz_test.go` `methodParamsSeeds` addresses `Methods` by position (0, 1, 2, 3, 7). Inserting a catalog entry silently retargets seeds, committed corpus and golden output.
- `project_fuzz_test.go` shows the drift: `{8, 0, 9, 0, 10, 0}` is commented "tool call start/delta/end", but indexes 8-10 of `projectorCases` are CommunicatePreview start/delta/reset. `{16, 0, 30, 0}` says "skill activated, goal ended"; index 16 is QueueChanged and 30 is HookEnd.
- **Fix:** seed by method name and event kind, resolving the index in the seed loop. Replace the 39 hand-written decode closures with one generic `decodeAs[T]`. Reuse `assertRoundTripStable` (wiretypes_fuzz_test.go) in the two cloned fuzz bodies. Net about -110.

### 5. server_test.go clones its capture harness and holds many topics (medium, duplicate-helpers)
- 1,933 lines, 48 `NewServer(ServerConfig{`, 34 `CaptureSubscription`, 16 `setInitialized()`.
- Handoff tests at :808, :893, :948, :1032, :1105, :1156, :1229 repeat server, connection, commit/abort counters, handler and `HandleMessage`.
- **Fix:** one `captureFixture` in `server_helpers_test.go` with counters and an abort hook. Fold FailedCapture, ErrorResponse and Unregister into an abort table, keeping each ownership assertion (restored vs withdrawn). Split the file into initialize, broadcast/eviction, and capture. Net about -250.
- **Mutation:** run Abort before ownership is restored; skip abort on unregister.

### 6. types_test.go re-tests encoding/json (medium, over-testing)
- 1,440 lines, about 30 marshal / `strings.Contains` / unmarshal / DeepEqual bodies. A Go-to-Go round trip of a plain struct cannot detect a renamed tag; only the literal key checks can.
- **Fix:** one `{name, value, exact JSON}` table, as `TestPinningWireShapes` (pinning_test.go:40) and `TestDaemonWireShapes` (daemon_test.go:64) already do. Keep custom-decoder tests: `TestNavigationReadParams*` (:379, :411), `TestLaunchConfigEnabledPluginsJSONPresence` (:11), the older-client decode in :864, `TestClientMutationTurnID` (:1425). Net about -550.
- **Mutation:** rename one JSON tag and drop one `omitempty` per folded type.

### 7. Client round trips bypass the existing table (medium, duplicate-helpers)
- `TestClientRequestWrappersRoundTrip` (cov_rhub_appwire_test.go:86) with `roundTrip` (:23) is the kit. Hand-rolled copies: client_test.go:109 (54 lines), :308 (58); search_test.go:11 (64), :98 (56); `daemonRoundTrip` daemon_test.go:294.
- Initialize handshakes are cloned at client_test.go:164, 201, 257, 285, client_gaps2_test.go:62, cov_rhub:296, 345.
- **Fix:** add rows; one initialize table. Keep mismatch, legacy refusal, other code and generic refusal as separate rows. Net about -270.

### 8. Coverage- and gaps-named files (medium, organization)
- appwire: `cov_rhub_appwire_test.go`, `client_gaps2_test.go`, `protocol_gaps_test.go`, `jsonrpc_coverage_test.go`. appprojector: `appwire_projection_coverage_test.go`, `appwire_projection_gaps2_test.go`.
- They hold real behavior, so this is a move, not a prune. Redundant on the way: `TestFrameRecorderRoundTrip` (cov_rhub:530) against frame_recorder_test.go:17 and :42; `TestClientInitializeCachesFeatures` (:296) against `TestClientFeaturesAccessor` (:345); hand-written `contains` (:462) and `splitLines` (:711), called only in that file.
- `TestClientRequestSurfacesWireError` (:405) and `TestClientRequestSendErrorClearsPending` (:585) match error text; use `errors.As` and `errors.Is`. Net about -140.

### 9. Mutation-param validation proven repeatedly (medium, duplicate-tests)
- `TestValidateMutationParamsRequiredFieldsPerMethod` (mutation_params_test.go:9) covers every method and field. Subsets: protocol_test.go:582 (24 lines) and :716 (63).
- protocol_gaps_test.go:11, 21, 35 are distinct branches (invalid JSON, blank, non-string): fold them as rows.
- server_test.go:271 repeats the six integer cases of protocol_test.go:607 through a connection; one valid and one invalid case prove the wiring. Net about -110.
- **Mutation:** drop `expectedEntryId` from one method's required list.

### 10. Force-stop: exact prefix test plus a cloned tail (medium, duplicate-tests)
- `TestServeWebSocketForceStopClearsRecoveryBeforeResponseIsSent` (websocket_recovery_response_test.go:32) does the same setup, same gated send and same `recoveryRunning` check as the opening of `TestServeWebSocketForceStopBackpressureHoldsAcrossTransportSend` (force_stop_enqueue_barrier_test.go:373). Delete the file.
- Share the drain-and-third-force-stop tail between :280 and :373. Net about -95.
- **Mutation:** clear `recoveryRunning` after transport send.

### 11. Admission tests re-inline an existing fixture (medium, duplicate-helpers)
- `backpressureFixture` (websocket_backpressure_test.go:20) parks the worker. admission_uniform_test.go:144, :176, :462 rebuild it by hand; :83 and :218 need variants and can stay.
- `requireQueueRefusal` (admission_uniform_test.go:18) and `requireBackpressureRefusal` (websocket_backpressure_test.go:54) differ in disposition and a copy check for the word "retry" (:94). Keep the first.
- `gateReaderReplyTransport` (admission_uniform_test.go:282) and `gatedSendTransport` (websocket_worker_queue_test.go:653) have 5 and 5 construction sites with the same install block. Give each one `install(server)` helper. Net about -130.

### 12. Slow-method dispatch proven per method over real sockets (medium, duplicate-tests)
- Wrappers at websocket_dispatch_test.go:206, 215, 219, 223, 231, 910 and dispatch_test.go:13 all exercise one method-agnostic branch. `TestConcurrentDispatchMethodsAreExactlyTheSlowReads` (:371) pins the exact set.
- `TestServeWebSocketFastRequestCompletesWhileSlowHandlerRuns` (:133) is contained in `...ResponsesPairToIDsWhenHandlersCompleteOutOfOrder` (:275).
- **Fix:** keep one representative, move the "why" comments beside the production set. Net about -85.
- **Mutation:** remove `evener/jobs/list` from the set (:371 fails); run concurrent methods inline (the representative fails).

### 13. stream_transport strict subsets (medium, duplicate-tests)
- :196 is inside :351 (refused oversize Send). :211 is inside :840 (same newline-free write, same first assertion). :232 is inside :529 (same steps plus the latch).
- **Keep :138** `TestStreamTransportRejectsFrameOverLimit`: it is one byte over the limit and pairs with :126 to pin the boundary; :382 is four bytes over and misses an off-by-one.
- `shortWrite`, `zeroWriteError` and `fullWriteError` streams can be one `writeResultStream{n, err}`. Net about -85.

### 14. Wall-clock windows (medium, flaky-risk)
- Negative windows always cost their full length and can miss a late violation: stream_transport_test.go:648, :965 (200ms), :1183; websocket_dispatch_test.go:124, :165, :475, :627; admission_uniform_test.go:207, :367, :380; websocket_backpressure_test.go:190; websocket_keepalive_test.go:98; client_keepalive_test.go:120; client_session_tools_test.go:565.
- 100ms positive bounds at scripted_transport_test.go:50 and :113 are the likeliest false failures. `TestClient_WithResponseTimeoutStartsAfterSend` (client_test.go:880) sleeps for real.
- **Fix:** synctest where the test uses in-memory transports. Socket tests cannot use it: send a ping as a fence and check nothing arrived before the pong. Raise short positive bounds to 5s. Net about -20.

### 15. Host-wire duplicates (medium, duplicate-tests)
- `TestDeployPipelineRefusalsPairDiscriminatorWithCode` (host_deploy_test.go:106) has rows for conflicting-mutation-id, host-busy and remnant-open; host_mutation_wire_test.go:88, host_running_test.go:96 and host_deploy_test.go:162 repeat them. The table checks key presence only, so add an exact data JSON column first.
- `TestOperationRecordShape` (host_deploy_test.go:74) and `TestOperationRecordCarriesTheOperationsFields` (host_operations_test.go:87) assert the same 12 keys. Keep the state names and `compacted` checks. Net about -100.
- **Mutation:** drop the operation ID value from `HostBusyOperation`.

### 16. Projector tests repeat one body (medium, duplicate-tests)
- appwire_projection_test.go:367 is inside :634 plus :406; :385 is inside :634 apart from Intent; :460 is implied by :634's `len == 1`. Move `ThreadID`/`Ref` and finish `Intent` checks to the survivor.
- About 12 single-notification tests repeat project, length, method and type assertion. Extend `notificationParams[T]` (:886) with a `projectOne[T]` that asserts the count.
- `TestDelegateActivityAfter*` (coverage_test.go:10-43) are six one-assert functions; make a table. `:736` is an appwire type test in the wrong package. Net about -190.

### 17. Review history in comments (low, docs)
- 58 lines match ticket, round or issue patterns; 14 of them in force_stop_enqueue_barrier_test.go. Examples: client_presend_test.go:89, :210 and :318 ("round eight's finding"), server_test.go:18, types_test.go:188 and :929, scripted_transport_test.go:23. AGENTS.md puts these in commit messages. Rewrite as invariants when each file is touched. Net about -90.

### 18. Fuzz targets that test a test double (low, over-testing)
- `FuzzScriptedTransportLifecycle` and `FuzzScriptedTransportEdges` (appwiretest/scripted_transport_fuzz_test.go:10, :84) fuzz the fake transport. Edges is a four-way switch, not a search. The three tests in scripted_transport_test.go cover the contract, except `Recv` with a canceled context: add that line there.
- Remove rows scripts/fuzz/fuzz-targets.txt for both in the same PR. Net about -118.

### 19. Generated-TypeScript greps in appwire tests (low, duplicate-tests)
- protocol_test.go:321, 346, 371, 476, 489 and search_test.go:158 read `types.gen.ts`. `TestGeneratedFileCurrent` compares the whole file. Keep the Go JSON-key halves of the first three as one table. Net about -85.

### 20. Orphan fuzz corpus (low, never-runs)
- `appwire/testdata/fuzz/FuzzTurnPagingEquivalence/` holds 8 files. No file in the repo mentions that function name, so nothing loads them. Delete.
- `TestTranscriptItemPagingHasNoTurnWindowHelpers` (paging_differential_fuzz_test.go:30) does not test what its name says and repeats a fuzz seed. Delete. Net about -22.

### 21. transcript_display decode tests repeat the full payload (low, duplicate-tests)
- Seven reject tests (transcript_display_test.go) each inline the whole JSON config. One table with a small payload builder keeps every case. Net about -70.

### 22. Eviction and keepalive overlaps (low, duplicate-tests)
- server_test.go:542 is inside :1807 once :1807 also asserts `SubscriberCount == 0`. `TestSlowConsumerEvictionIsReported` (:1842) should assert the connection ID in the log, not the word "evict".
- `blockingPingerTransport` (client_keepalive_test.go) and `silentPingerTransport` (client_keepalive_log_test.go:17) are the same type. Net about -35.

### 23. Session-tools bind setup (low, duplicate-helpers)
- session_tools_bind_exclusive_test.go:16 and session_tools_bind_lock_test.go:17, :82, :111 repeat installer, connection and bind request. One `newBindFixture` covers all four. Net about -45.

## Not found
No product defect was established.

## Recommended sequence
1. Weak oracles (2), so later deletions rest on tests that work.
2. Coverage padding and its seams (1); name-based seeds (4); fuzz clean-up (18, 20).
3. Dissolve the cov/gaps files (8) with client round trips (7) and mutation params (9), since they touch the same files.
4. Catalog pins and generated greps together (3, 19), then types and host tables (6, 15, 21).
5. appserver: capture fixture and split (5), admission fixture (11), force-stop (10), dispatch (12), bind and eviction (22, 23).
6. stream_transport subsets and wall-clock windows (13, 14); projector (16).
7. Fix history comments (17) in whichever PR touches the file.

Each removal PR runs its listed mutation against the named survivor and compares statement coverage before and after.

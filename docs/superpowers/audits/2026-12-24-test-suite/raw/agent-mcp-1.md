# agent-mcp-1: MCP manager, MCP HTTP, MCP auth, code mode and single-call tests

Scope: 39 files, about 27,600 lines, in five packages under `agent/`. Paths below are relative to `agent/` unless they start with another top-level directory. Line numbers are at commit e07fce9ff7.

## Health

The tests are behavior-driven and the assertions are mostly strong: typed errors, request logs, stored records. The drag is size. OAuth, flow and code-mode bridge scenarios each rebuild 30 to 45 lines of the same fixture, which is where most of the removable lines are. A few tests cannot fail for the thing their name claims. The macOS memory probe has no coverage at all.

**Read in full:** every `cov_*` file, `dropped_conn`, `breaker_iserror`, `sandbox_unconfirmed`, `first_connect_retry`, `manager_structured`, the four fuzz files, `manager_program_fuzz`, all of codemode, `build_transport`.
**Read in part:** `manager_test` (nearly all), `oauth_session_test` (1-1768, 1960-2330), `oauth_recovery_test` (1-1900, 2120-2912), `flow_test` (1-760, 2075-2600, 3225-3600, 3895-4215), `complete_test` (nearly all), `caller_test` (1-420, 603-1110), `sandbox_test` (225-662), `mcphttp_test` (1-330, 1420-1561), `discovery_test` (20-265, 1268-1320), `real_test` (1-110).
**Not opened, inventory only:** `mcpauth/config_test`, `singlecall/repair_test`, and the ranges not listed above. No finding relies on them.

No tests, benchmarks or builds were run. Timing and coverage come from the existing 2026-12-24 macOS measurement. Line changes are estimates.

## Inventory

| File | Lines | Tests | Topic |
|---|---:|---:|---|
| mcpauth/flow_test.go | 5062 | 25 | login service: begin, complete, continuation, client caches |
| internal/mcp/oauth_recovery_test.go | 2912 | 15 | recovery after refusals, degraded connections, retry and close races |
| internal/codemode/bridge_test.go | 2881 | 31 | host bridge: output, timeouts, images, blobs, CPU permits, agents |
| internal/mcp/oauth_session_test.go | 2866 | 18 | session replacement, background refusals, cleanup |
| internal/mcp/manager_test.go | 2318 | 24 | tool registration, transport choice, auth, shared OAuth helpers |
| internal/mcphttp/mcphttp_test.go | 1561 | 14 | header scoping, transport construction, timeouts |
| internal/singlecall/complete_test.go | 1360 | 34 | cheap-model fallback, routing, attempt groups |
| internal/singlecall/caller_test.go | 1342 | 8 | query API, schema, truncation |
| mcpauth/discovery_test.go | 1320 | 6 | metadata discovery, redirect parsing |
| internal/codemode/pool_test.go | 1252 | 11 | worker pool lifecycle |
| internal/mcp/cov_reconnect_test.go | 854 | 13 | reconnect and backoff |
| internal/codemode/workspace_test.go | 774 | 3 | snapshot store, quota |
| internal/mcp/manager_program_fuzz_test.go | 765 | fuzz | manager lifecycle program |
| internal/mcp/sandbox_test.go | 662 | 12 | confined stdio servers |
| internal/codemode/errors_test.go | 629 | 4 | diagnostics |
| internal/mcp/first_connect_retry_test.go | 350 | 5 | retry of failed first connects |
| internal/singlecall/repair_test.go | 287 | 2 | schema repair |
| internal/codemode/catalog_test.go | 264 | 2 | tool catalog |
| internal/mcp/real_test.go | 253 | 6 | opt-in real server |
| internal/mcp/manager_structured_test.go | 163 | 1 | structured content |
| mcpauth/config_test.go | 153 | 3 | config shape |
| internal/mcp/cov_rollback_test.go | 148 | 2 | registration rollback |
| internal/mcphttp/build_transport_test.go | 147 | 3 | transport mapping |
| internal/mcp/cov_parallel_test.go | 142 | 2 | parallel connect |
| internal/mcp/breaker_iserror_test.go | 138 | 2 | breaker nudges |
| internal/mcp/manager_helpers_fuzz_test.go | 135 | fuzz | env merge, result text |
| internal/mcp/cov_twostage_test.go | 121 | 1 | connect then register |
| internal/mcp/cov_intg_manager_test.go | 110 | 3 | connect failures |
| internal/mcp/cov_redial_test.go | 83 | 2 | redial |
| internal/mcp/cov_channelb_test.go | 71 | 1 | tool error channel |
| internal/singlecall/repair_fuzz_test.go | 69 | fuzz | response validation |
| internal/mcp/sandbox_unconfirmed_test.go | 67 | 2 | unconfirmed sandbox |
| internal/mcp/cov_s5_headers_test.go | 66 | 2 | header wiring |
| internal/mcp/cov_w2tail_manager_test.go | 64 | 3 | nil receivers, schema fallback |
| internal/codemode/workspace_fuzz_test.go | 62 | fuzz | snapshot decode |
| internal/mcp/cov_convmutex_test.go | 60 | 1 | concurrent calls |
| internal/mcp/dropped_conn_test.go | 56 | 1 | drop classification |
| internal/mcp/schema_fuzz_test.go | 42 | fuzz | schema conversion |
| internal/codemode/rss_linux_test.go | 18 | 1 | procfs index |

Measured package time: mcpauth 14.08 s, internal/mcp 9.74, mcphttp 6.23, codemode 4.64, singlecall 1.87. mcpauth is dominated by `TestTokenManager_RefreshDispatchClassification` at 10.34 s, which belongs to another slice.

Tests without a `t.Parallel` call: internal/mcp 63 of 116, singlecall 19 of 44, mcphttp 9 of 17, codemode 6 of 52, mcpauth 8 of 148.

## Findings

### 1. OAuth manager scenarios rebuild the same fixture (high, missing-kit, about -1,100)

`manager_test`, `oauth_recovery_test` and `oauth_session_test` repeat the authorization server, bearer gate, metadata, store, saved token, server config, `NewManager` check, close and `RegisterTools` check, about 40 lines each time. Mentions per file, in that order (counts include helper definitions): `newManagerOAuthServer(t)` 12/16/27, `newManagerAuth(t` 14/14/26, handler wrappers 12/15/27. The identical `/token` to `invalid_grant` stub appears 32 times.

Sites read: manager_test 873, 978, 1105, 1238, 1305, 1379, 1464, 1575, 1700, 1860, 2010, 2120; oauth_session 31, 128, 229, 340, 444, 556, 631, 707, 819, 953, 1024, 1172, 1301, 1417, 1531, 1675, 1955, 2119, 2178; oauth_recovery 88, 233, 366, 550, 645, 810, 1622, 1767, 2123, 2513. `setupDegraded` (oauth_recovery:1314) and `warmFixture` (:366) already prove the shape for a few subtests each.

Plan: move the helpers at manager_test:543-871 to `internal/mcp/oauth_helpers_test.go` and add one fixture holding the server, store, auth, manager and registry, with a settable accepted token and an optional handler hook. Each scenario keeps its own actions and assertions. No test is removed. Convert file by file.

### 2. Login-flow tests repeat the script, resolver and complete steps (high, missing-kit, about -1,000)

`flow_test.go` has 58 `newFlowTestService(` mentions, 57 inline resolvers that nearly all return one fixed endpoint, 54 challenge saves, 92 `BeginLogin` and 70 `CompleteLogin` calls. `newValidationEnv` and `beginValidationFlow` (3239, 3262) solve this for one test only. `completeFor` (2321) is a third local version.

Plan: `flow_helpers_test.go` with an environment builder (config, metadata edit, token responses) and a `complete(login, code)` helper that reads the flow state and calls `CompleteLogin`. Move lines 23-267 there. Keep raw calls where the redirect itself is under test (3273-3600).

### 3. Code-mode bridge tests hand-build pools and frames (high, missing-kit, about -700)

`bridge_test.go` has 32 `NewWorkerPool(PoolConfig`, 35 `pool.Acquire`, 36 `ExecuteCell(` and 79 `codemodewire.NewFrame(`. A local host-call closure is redeclared at 1775, 2211, 2296, 2397 and 2740, and in errors_test:333.

Plan: `bridge_helpers_test.go` with a scripted-cell type (host call, output, done) and one runner. Move `stubBridgeHost` and `spawnScriptedWorker` (28-209) there; `errors_test.go` already uses them. Merge `spawnFakePipeWorker` (pool_test:54-187) into the same fake, since both implement the pipe handshake and evaluation loop.

### 4. The macOS worker memory probe has no test (high, coverage-gap, +60)

`rss_darwin.go` is 0 of 37 statements covered on the macOS run. macOS is a shipped platform, and this probe enforces the worker memory ceiling there. The only subtree test skips anything but Linux (pool_test:699). `parseDarwinPSOutput` is a pure function.

Plan: a table test for the parser (missing root, nested children, unrelated process, short and malformed lines, a parent cycle) and one real call on the test's own pid. Mutation: drop the `* 1024`, or stop descending into children.

### 5. The concurrency test for healthy cheap calls passes if they are serialized (medium, weak-oracle, about -15)

`TestCallerRunsConcurrentSuccessfulCheapRequestsIndependently` (complete_test:144-209) says a healthy route is "never serialized behind one shared probe". It only counts calls and matches replies. If each waiter became the next leader in turn, every assertion would still hold. `aux.go:348-352` names that as the behavior to avoid.

Plan: have the adapter block the first call, release it, then require the remaining seven to be in flight together before any returns. `TestCallerDoesNotShareSuccessfulResponsesAcrossRequests` (659) covers sequential calls and can stay. Mutation: loop waiters back to leader election.

### 6. The waiter-cancellation tests do not prove a wait was cancelled (medium, weak-oracle, 0)

`TestCallerWaiterHonorsItsOwnContext` (complete_test:448) starts the waiter goroutine and cancels at once, so the call can see a cancelled context before it ever waits. `TestResolutionErrorProbeWaitCancellation` (:1323) cancels before calling. Removing the `ctx.Done()` case at `aux.go:353` can therefore go unnoticed, or hang only on some runs.

Plan: run the first test in `testing/synctest`, call `synctest.Wait` once the waiter is blocked, then cancel. Keep the second for the already-cancelled path.

### 7. One slow test waits on the SDK's reconnect delay (medium, slow, +1)

`TestManager_InitialNeedsAuthDoesNotAttachFailedObserver` (oauth_recovery:2123) took 1.85 s. Its first stream ends without a `retry:` field (2145-2160), so the SDK waits one second plus up to one second of jitter before the second GET. The other tests that force a reconnect write `retry: 1` first (manager_test:1738, oauth_recovery:1185, oauth_session:1218, 1347, 1463, 1575, 2817).

Plan: write the same field before the flush. Saves one to two seconds of a 9.74 s package.

### 8. The manager fuzz target runs fixed unit tests on every input (medium, over-testing, about -330)

`manager_program_fuzz_test.go:74-76` calls `mcpProgramConstructionCases` (408-555) and `mcpProgramManagerEdges` (557-688) with no fuzz data. They rerun for every generated input and mostly repeat `TestTransportForConfig_Types`, `TestIsDroppedConn`, `TestW2Tail_*` and the backoff tests.

Plan: keep the target and its row 319 in `scripts/fuzz/fuzz-targets.txt`, with the lifecycle and rollback programs. Before deleting, give the unique cases ordinary tests: bad schema registration (612-623), the closed and reconnecting gate (641-652), close winning over reconnect (150-160), unmarshalable content (146-149), and the confined command environment (484-521).

### 9. In-memory MCP servers are built by hand or by six near-copies (medium, duplicate-helpers, about -330)

`newParallelTestServer` (cov_parallel:44), `newReconnectTestServer` (cov_reconnect:63), `newRollbackTestServer` (cov_rollback:30), `registerStubServer` (breaker_iserror:22), `mcpProgramServerWithTools` (fuzz:334) and `newManagerEchoServer` (manager_test:767) all create a server with canned tools. `newMultiToolServer` (oauth_recovery:969) is a seventh, local to one test. The first manager tests (44-301, 414-505) and `manager_structured_test` build theirs inline.

Plan: one helper taking a name and tools, returning the client transport and server session. Move it to the helper file from finding 1 and delete the copies.

### 10. Three background-refusal subtests are near-copies (medium, duplicate-tests, about -170)

oauth_session_test 1172-1299, 1301-1415 and 1417-1528 share the server, the scripted GET sequence and the setup. They differ in the recovery order: direct call, retry after registration, retry that does the registration. All three reach different branches, so keep all three. Share one setup and leave each subtest its own steps. The same flush-and-hold stream block also appears at 1036, 1552 and 1698; make it a small helper.

### 11. Retry and in-flight dial harnesses are copied (medium, duplicate-helpers, about -300)

Four subtests at oauth_session:31-441 rebuild a held-call harness. The "block the second dial, then sign in" harness appears at oauth_session:707 and 819, oauth_recovery:88 and 233, and twice at manager_test:1860-2075. The token-rotation handler is copied at oauth_recovery:645 and 810, and `collectKinds` (oauth_session:532) repeats `collectAllAuthErrors` (oauth_recovery:55). The start-retry-in-a-goroutine block with its result struct appears at oauth_recovery:2284, 2647 and 2767.

Plan: after finding 1, add a gated dial helper and a rotating-token gate. Keep every scenario.

### 12. Coverage-labelled files hold real tests under the wrong names (medium, organization, about -230)

Thirty tests sit in ten `cov_*` files in internal/mcp. Nearly all are real behavior tests. Move reconnect, redial, channel and concurrent-call tests to `reconnect_test.go`; rollback, two-stage, parallel and connect-failure tests to `connect_register_test.go`. Drop the `TestCov_`, `TestW2Tail_` and `TestIntgMCP_` prefixes and the task-history comments (cov_reconnect:23-60, 323-332, 646-662; cov_redial:14-24; cov_convmutex:13-22).

True duplicates to delete:

| Delete | Survivor | Mutation |
|---|---|---|
| `TestCov_HTTPClientWithHeaders_InjectsHeaders` (cov_s5_headers:18) | `TestClientWithHeaders_NilBase_InjectsHeaders` (mcphttp_test:130), same body | skip header injection |
| `TestReconnectDroppedConnectionClassification` (cov_reconnect:128) | `TestIsDroppedConn` (dropped_conn:24), superset | remove `io.EOF` |
| `TestMCPManager_Servers_Nil` (manager_test:508) | nil-receiver test (cov_w2tail:10) | drop the nil guard in `Servers` |

`TestCov_TransportForConfig_WithHeaders` checks only that a client exists. Keep it as the one test that the manager passes headers on, but make it send a request and read the header.

### 13. A reconnect test cannot detect the bug it names (medium, weak-oracle, about -65)

`TestReconnect_DisplacedSessionClosedExactlyOnce` (cov_reconnect:333) still passed 10 of 10 runs with the production `old.Close()` removed, according to the comment above :663. `TestReconnect_DisplacedSessionClosedByReconnectItself` (:663) was written to catch it. Delete the first; `TestReconnect_ClosureReachesNewSession_ZeroInitBackoff` (:154) covers the successful retry. Mutations: remove `old.Close()`; close the new session.

### 14. Wall-clock timing decides several results (medium, flaky-risk, about -40)

- cov_parallel:120-142 requires two 200 ms connects to finish in under 350 ms. A loaded host fails it.
- bridge_test:1950-2006 gives a 60 ms default timeout to a 140 ms tool, so the extension must land inside 60 ms.
- bridge_test:943-984 and 2008-2060 depend on short real timeouts. bridge_test:1446-1510 orders a contender with a 25 ms sleep.
- cov_reconnect:577 widens a race with a 10 ms sleep.

Plan: copy the overlap barrier in `TestRetryFailed_DialsConcurrently` (first_connect_retry:229). In bridge tests use `CellRequest.Clock` with the fake clock, as errors_test:498-612 does, or a `synctest` bubble, as pool_test does.

### 15. Permission-probe helper copied four times in `agent` (medium, duplicate-helpers, cross-cutting, about -75)

`requireUnwritableDirEnforced` (oauth_recovery:36), `requireStoreUnwritableDirEnforced` (mcpauth/store_unix_test:493), `requireMCPAuthUnwritableDirEnforced` (mcpauth/logout_test:694) and `requireUnwritableDir` (sandbox/mcp_oauth_mask_test:501) are the same probe. `testing.md` says to call `testperm`, but that package lives under `cmd/evener-hub/internal`, which `agent` cannot import.

Plan: move `testperm` to `internal/testperm`, beside `testwait`, update its 25 importing files and the guide, then delete the four copies. The unreadable-path probe just above store_unix_test:485 goes the same way.

### 16. OAuth authorization servers are faked separately in five packages (medium, missing-kit, cross-cutting, about -200)

Sixteen test files spell out authorization-server metadata. Separate fakes include `managerOAuthServer` (manager_test:647), `testOAuthServer` (mcphttp_test:549) and `oauthTestServer` (mcpauth/oauth_helpers_test). Certificate-pool clients and token-record builders are copied too. That is above the ten-copy threshold for a support package.

Plan: export the scripted server from `mcpauth` as a test-support package with metadata, token-record and TLS-client helpers. Adopt it in mcp and mcphttp first, then the hub, CLI and probe tests. Do this after findings 1 and 2 so only one shape moves. The other packages' files were counted, not read.

### 17. Non-loopback anonymous connect is proven in two layers (low, duplicate-tests, about -45)

oauth_session_test:1105 and mcphttp_test:1471 each build the same redirected server for HTTP and SSE (the setup at oauth_session:1113-1148 matches `startNonLoopbackMCPServer`, mcphttp_test:1429). mcphttp also checks that no Authorization header is sent and covers the challenged case. The manager version adds registration and a tool call.

Plan: keep mcphttp's matrix. Keep one manager row (SSE) as the wiring check. Mutation: refuse non-loopback HTTP in `BuildServerTransport`.

### 18. A discovery test exercises only its own fake (medium, weak-oracle, about -40)

`anonymous handshake does not preflight metadata` (discovery_test:222-263) sends a request with a plain `http.Client` to the fake server, then asserts the fake saw no metadata request. No production code runs in that half. The second half repeats `nil challenge uses well-known fallback` (:134).

Plan: delete it. The real property has a survivor: the challenged rows of `TestBuildServerTransport_NonLoopbackAnonymousHTTPAndSSE` (mcphttp_test:1503) require exactly one handshake request at the endpoint. Add a check to the anonymous rows that no `.well-known` path was requested. Mutation: call discovery before the first request.

### 19. Code-mode JavaScript helpers are checked only by name (medium, coverage-gap, +40)

`TestBootstrapJS_Embedded` (bridge_test:514-536) searches the script source for symbol names. For `grepLines`, `setTimeout` and `clearTimeout` (bootstrap.js:1473, 962, 993) no test in `agent`, `internal` or `cmd/evener` calls them, so a broken body passes.

Plan: add behavior cases to `internal/codeworker/worker_test.go` for the three helpers, then delete the name search. `ToolError`, `LimitError` and `isPassThroughError` already appear in codeworker tests. Check `phase`, `log`, `sleep` and `communicate` at PR time.

### 20. Misnamed or padded bridge tests (low, organization, about -120)

- `TestCodeModeBridge_ImageLimitAndPrivateEvidenceTaint` (1762) has one subtest and checks no taint.
- The agent-run and agent-send CPU permit tests (2576-2663, 2794-2881) differ only in method and stub. Fold to two rows and keep both.
- A one-row table at 994-1010.
- Messages at 1724-1757 say 40 and 64 MiB while the data is 400 KiB.
- Projection cases at 734-808 and 859-880 belong in one table for the projection function.

### 21. Single-call tests repeat adapters and queries (low, duplicate-helpers, about -330)

`recordingAdapter`, `chatBodyAdapter` and `responsesBodyAdapter` (caller_test:26-164) are one recorder with a different body builder. `recordingSink` (:170) and `completeAttemptSink` (complete_test:689) store the same records. `contextTrackingAdapter` (complete_test:413) is `agenttest.ModelTrackingAdapter` with a context argument.

Plan: one adapter with an optional build function; one sink. Fold the six media-fallback tests (complete_test:863-1060) into a table with rows for route, session model, content, expected error and calls. Fold schema success, invalid and mismatch (caller_test:615-713) into a table.

### 22. A package variable forces three tests to run alone (low, slow, about -10)

`mcpCleanupRequestTimeout` (manager.go:1969) is changed by manager_test:1381 and oauth_session_test:2026 and 2181. The first makes all of `TestManager_SSEStreamSurvivesSetupAndReplacement` serial (0.73 s) for one subtest.

Plan: hold the timeout on the manager, set by an unexported option. Then add `t.Parallel` to these and to the independent serial tests in the package. Tests using `t.Setenv` stay serial.

### 23. Quota tests allocate far more than they need (low, slow, about -50)

workspace_test:143-191 writes two 32 MiB blobs in each of two modes. The `sessionQuota` override (workspace.go:89) is already used at :685 and bridge_test:1637. Use it, and keep one check that the default equals `MaxBlobBytes`. Turn the disk and memory loops at 145, 447, 521, 586 and 674 into one helper. Remove the Windows skip at :78.

### 24. Exact message text used as the oracle (low, weak-oracle, about -30)

breaker_iserror:54-102 pins whole nudge and park sentences although `tool.IsBreakerNudge` is used at 104-138. cov_intg_manager:45 looks for "command". complete_test:281, 312 and 645 match fragments of provider errors the test could compare with `errors.Is`. errors_test:90-283 matches hint wording.

Plan: use the helper, `errors.Is` on the injected error, or the outcome stage. For hints, assert the diagnostic category where one exists. This matches the settled ratchet on error-text assertions.

### 25. Four files exceed the 2,500-line guide (medium, organization, 0)

`flow_test` 5062, `oauth_recovery_test` 2912, `bridge_test` 2881, `oauth_session_test` 2866. The two OAuth files also split one subject by when it was written.

Plan, as pure moves proven by `scripts/ops/test-inventory.sh`: flow into begin, complete, client-cache and challenge files; the OAuth pair into replacement, background-refusal, in-flight and retry-close files; bridge into output, time, media-and-blob and agent files. Also move the `init` in real_test:20, which sets a terminate delay for every test in the package, to a helper file.

## Notes

- The six `TestRealMCP_*` tests are documented as opt-in (`docs/developing-evener/testing.md:361`). No Makefile, script or workflow names them, so they run only by hand.
- No product defect was found.

## Recommended sequence

1. Real gaps and false oracles: 4, 5, 6, 13, 18, 19.
2. One-line speedup: 7.
3. Timing repairs: 14, 22, 23.
4. File splits as pure moves: 25, with the renames in 12.
5. Kits, one file per PR: 1, then 9, 10, 11; 2; 3 with 20.
6. Fuzz target cleanup: 8, after its unique cases have ordinary tests.
7. Shared packages: 15, then 16.
8. Small folds: 17, 21, 24.

The estimates sum to roughly -5,000 lines. Findings 1, 9, 10 and 11 overlap, as do 2 and 16, so expect somewhat less.

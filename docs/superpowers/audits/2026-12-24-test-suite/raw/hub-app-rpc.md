# Test audit slice: hub-app-rpc

Scope: the 38 `cmd/evener-hub/app_rpc_*_test.go` files listed for this slice, 28,580 lines. Paths below are relative to `cmd/evener-hub/` and drop the `app_rpc_` prefix and `_test.go` suffix where unambiguous (`thread_read:228` is `app_rpc_thread_read_test.go:228`). No tests, builds or benchmarks were run. Net line changes are estimates. No timing data for this package was available, so nothing here claims seconds saved except where a fixed wait is written in the source.

## Health

The oracles are mostly good. Tests drive a real hub over WebSocket and assert wire codes, `evenerErrorInfo`, call counts and disk state. The problem is bulk: one scenario needs 60 to 120 lines because daemon, roster, source, relay and `sessionOperations` setup is written out by hand each time, although kits for most of it already exist in the package. `thread_read` is 4,717 lines against a guide of about 2,500. A few negative checks use a fixed window and can pass when the hub is wrong. No product defect was found.

### What was read

- **Read in full or nearly in full:** helpers, relay_helpers, turn_start_resume_retry, parity, resume (to 1024), keybindings, transcript_display, model_list, thread_start (to about 803), settings_overview (157 on), relay_stop (to about 1484), relay_recovery (to about 2090, plus 2300-2400), effort_resume, deletion_fence.
- **Sampled in large ranges:** thread_read (57-626, 897-2015, 2310-2900, 3060-3690, 3860-4497), app_rpc_test (160-868, 1015-1300, 1500-1639), item_paging (30-740, helpers 1340-1425), instance_broadcast (most), agents_doc (25-480), gaps (20-420), items (25-420), descendant_discovery (20-330), session_image (30-408), fork (20-220), auth_origin (30-110), threadlist (330-420), replay_items (20-150).
- **Not opened beyond the function index:** session_document, mutation_receipt, roster_caps, instance_edit_pairs, speech, skill_dirs, interrupt_scope, image, mutation_id, paging_validation, agents_doc_umask_unix.

## Inventory

| File | Lines | Tests | Parallel |
|---|---:|---:|---:|
| thread_read | 4717 | 65 | 0 |
| relay_recovery | 2492 | 36 | 0 |
| turn_start_resume_retry | 2305 | 20 | 0 |
| relay_stop | 1741 | 19 | 0 |
| item_paging | 1731 | 20 | 0 |
| app_rpc_test | 1639 | 27 | 5 |
| resume | 1322 | 25 | 0 |
| parity | 1090 | 15 | 0 |
| settings_overview | 986 | 20 | 0 |
| thread_start | 861 | 21 | 0 |
| items | 817 | 10 | 0 |
| agents_doc (and umask_unix) | 846 | 21 | 0 |
| gaps | 755 | 20 | 0 |
| deletion_fence | 656 | 10 | 0 |
| instance_broadcast | 645 | 13 | 0 |
| helpers, relay_helpers | 690 | 0 | 0 |
| threadlist | 601 | 18 | 0 |
| descendant_discovery | 573 | 5 | 0 |
| session_image | 523 | 6 | 0 |
| transcript_display | 442 | 8 | 0 |
| keybindings | 401 | 7 | 0 |
| fork | 366 | 7 | 0 |
| session_document | 363 | 9 | 0 |
| effort_resume | 335 | 3 | 0 |
| replay_items | 287 | 12 | 0 |
| auth_origin | 278 | 4 | 0 |
| model_list | 277 | 9 | 1 |
| nine small files (154 lines or fewer each) | 841 | 14 | 0 |

`mutation_receipt`, `roster_caps`, `instance_edit_pairs`, `speech`, `skill_dirs`, `interrupt_scope`, `image`, `mutation_id` and `paging_validation` are the nine small files.

Reproducible counts used below (`grep -c` over the slice):

| Pattern | Where |
|---|---|
| `&sessionOperations{` | thread_read 37, gaps 1 |
| `NewLocalDaemonSourceWithEntries(` | thread_read 21, item_paging 1 |
| `newScriptedRemoteHub(` | thread_read 10 |
| `httptest.NewUnstartedServer(nil)` | relay_recovery 20, resume 2, helpers 1, thread_read 1 |
| `readErr := make(chan error` | relay_recovery 12 |
| `newHubRelay(` | relay_stop 18 |
| `Method: appwire.NotifyOverlayDelta` written inline | relay_recovery 13, resume 1 |
| `"project-past-0000000000"` | retry 9, resume 8, parity 5, app_rpc_test 3, effort_resume 3, thread_read 2, threadlist 1 |
| `time.After(time.Second)` or `2*time.Second` | relay_recovery 56, relay_stop 45, 18 more across 12 files |

## Findings

### hub-app-rpc-1 (high, missing-kit): thread_read rebuilds the same hub operations about 35 times

`thread_read` constructs `&sessionOperations{` 37 times. Two of those are inside `newMovingWindowOperations` (135) and `newCompatibilityWindowOperations` (148). The rest repeat registry, config, server and relay lines. 21 sites also hand-build a one-entry `LocalDaemonSource` over an httptest daemon, and 10 script a remote hub with the same initialize and thread/list arms. Examples: 228, 286, 338, 499, 1045, 1404, 1478, 1685, 1743, 1789, 1852, 1950, 2006 for local daemons; 1542, 2330, 2491, 2565, 2680, 2759, 2821, 4466 for remotes.

Plan: put three file-area helpers in `app_rpc_window_helpers_test.go`. `newTestSessionOperations(t, cfg, sources...)`; `daemonWindowSource(t, daemon, threadID, caps)`; `remoteWindowHub(t, thread, handlers)` that supplies the initialize and list replies. The two existing constructors call the first. Every test keeps its own handler bodies and assertions. No test is removed. Net about -550.

### hub-app-rpc-2 (high, organization): thread_read is 4,717 lines over five topics

testing.md sets one topic per file and a cap of roughly 2,500 lines. Split after finding 1:

| New file | Current ranges |
|---|---|
| window operations, serving daemon | 214-966, 3002-3196 |
| older-daemon and older-hub compatibility windows | 967-2179 |
| remote hub windows and canonical fetch | 2181-3000, 4457-4717 |
| manager snapshot and live-only reads | 3198-3585 |
| thread/read routing, past fallback, admission | 188-212, 3587-4455 |

Tests move whole; prove it with `scripts/ops/test-inventory.sh`. The compatibility tests all stay: supporting older daemons and hubs is a settled contract. Net about +60 (imports and headers).

### hub-app-rpc-3 (high, duplicate-helpers): turn_start_resume_retry copies one harness nine times

34-112, 119-246, 320-451, 899-1007, 1473-1588, 1744-1926, 1940-2053, 2059-2136 and 2215-2305 each override `resolveTurnStartSource` (and usually `resumeTurnStartThread`), seed a past session, build the same `scriptedAppSource` thread literal, dispatch `turn/start` and decode the wire error. Compare 34-112 with the loop body at 165-245: identical except the scripted errors.

Plan: one file-local `startAfterResume` fixture taking scripted start results, a resume result and an optional deletion store, returning the dispatch error and both call counts. Fold the first test (34) into the table at 119 as an "uncorrelated refusal" row; its assertions become that row's check. Keep the padded-success receipt and the deletion-recorded-during-resume cases as separate tests on the fixture. Net about -500.

At risk: the uncorrelated retry failure being wrapped as blocked-unknown. Proof: make `correlateRetryFailure` return its input unchanged; the new row must fail.

### hub-app-rpc-4 (medium, duplicate-tests): mutation-ID adoption is tested at two layers with the same rows

`adoptCallerMutationReceipt` has one production caller, `adoptCallerMutationResult` (`app_rpc.go:838`). `TestAdoptCallerMutationReceiptRestoresVerbatimCallerID` (1018) and `TestAdoptCallerMutationResultPreservesReceipt` (1100) share the padded, canonical, foreign, unnamed and empty-caller rows. The second compares the whole response, so it is stronger. Likewise `...IDRestoresVerbatimCallerID` (782) against `...ResultAdoptsFailureID` (1157). `TestCorrelateRetryFailureShapeRefusalMutationScope` (462) and the map-shaped table (590) run one behavior over typed and decoded data.

Plan: move the one unique row of 1018, "ids differing inside the string" (1056), into 1100 and delete 1018. Merge 1157, 1254 and 1329 into one failure table. Merge 462 and 590 into one table run over both data shapes. Keep 782, because `adoptCallerMutationID` is also called directly at `session_input.go:73` and `app_session_resume.go:81`. Net about -260.

Proof: change the receipt comparison from trimmed-equal to always-adopt; the "foreign" and "differing inside" rows of 1100 must fail.

### hub-app-rpc-5 (medium, duplicate-helpers): resume-a-past-session setup is hand-built beside an existing fixture

`parityResumeFixture` (parity:31) builds the past session, daemon, spawner and roster. app_rpc_test 510, 582 and 660, resume 901, and effort_resume 25, 148 and 263 build the same thing by hand. effort_resume 25-87 and 148-210 are near copies. In parity, clear (72), goal (172), notes (219) and urls (266) differ only in capability, method, call and forwarded value. parity 308 and 338 rebuild what `newExitedSessionHub` (427) returns.

Plan: move `parityResumeFixture` to `app_rpc_helpers_test.go`, use it at the seven sites, fold the four parity mutations and effort's resume case (263) into one "resumes once and forwards" table. Name-set (118, no resume), model-set (no second model/set) and the two cold-subscriber effort tests stay separate. Net about -420.

Proof: drop the retry after resume for one method; its row must fail.

### hub-app-rpc-6 (medium, duplicate-tests): four capability-gate tests are one table

app_rpc_test 729 (shutdown), 781 (goal), 1563 (notes) and 1603 (urls) use the same daemon with a missing capability, then assert Unavailable and that the handler was not reached. Only 729 checks `evenerErrorInfo`.

Plan: one table with method, call and handler; every row checks code, `actionUnavailable` and not reached. Net about -110. This strengthens three cases. Proof: remove the capability check for each method in turn; the matching row must fail.

### hub-app-rpc-7 (medium, missing-kit): relay tests copy the server bootstrap and the first-subscribe handshake

relay_recovery starts a server by hand 20 times (342, 460, 522, 589, 649, 713, 801, 978, 1096, 1173, 1228, 1293, 1400, 1488, 1570, 1804, 1839, 1915, 1991, 2069) and 12 times runs `ThreadRead` in a goroutine, awaits the subscribe, hands over a channel and awaits the read. `newWebSourceTestServer` covers the first part but returns no `*WebServer` and takes no hooks. The delta notification is written inline 13 times because `relayDeltaNotification` hard-codes the `codex:` ref.

Plan: `startRelayTestHub(t, cfg, sources...)` returning server and web, with `newWebSourceTestServer` calling it; `openScriptedRelay(t, client, source)` for the handshake; a ref argument on `relayDeltaNotification`. In relay_stop, a `newTestRelay()` and a shared `startRelayRead` replace four closures (`startRead :=`) and five local outcome types across 18 constructor calls. Do not merge the relay_stop tests: each pins a different interleaving. Net about -520.

### hub-app-rpc-8 (medium, duplicate-tests): two relay_recovery overlaps

- 408 (recovers after source close: event A, resync, event B) is contained in 450, which does the same with a failed attempt in between and checks that the initial relay emits no resync.
- 575 and 635 are one test with and without `ThreadID` in the read.

Plan: delete 408, keeping 450 as the survivor; make 575 and 635 two rows. Net about -95. At risk in 408: recovery on the first re-subscribe with no failure between. `TestHubRelayRecoveryDoesNotDuplicateSourceResync` also recovers on the first re-subscribe but with a source resync, so add a "no failed attempt" row to 450 rather than relying on it. Proof: suppress the recovery resync; both rows must fail.

### hub-app-rpc-9 (medium, weak-oracle): "nothing arrived" is proved by a short window

relay_recovery 377, 566, 626, 686 (200 ms), 1075 and 1214 (150 ms) and agents_doc 231 (100 ms) wait and then pass. On a loaded host a wrong notification can arrive late and the test still passes. testing.md, "Prove a Wait with a Signal, Not a Window", rules this out. The six relay waits also cost about 1.1 s of fixed time in a serial package.

Related: `assertNoKeybindingsNotification`, `assertNoTranscriptDisplayNotification` and `assertNoAgentsDocNotification` use `select/default`. The hub enqueues a broadcast before the reply, so this is sound for the client that sent the request, but not for the second client, whose frame may still be in flight. keybindings 214-215 and transcript_display 274-275 then discard the next notification, which would swallow a stray one.

Plan: `aliasMethodCountUntilBarrier` (`app_relay_alias_test.go:593`) already does this with a `BroadcastAll` barrier. For the unsubscribe tests the source stream needs its own signal that the relay consumed the frame before the barrier is sent. For the settings files, assert revision and content on the discarded receives, and use a barrier for the second client. agents_doc 231 needs a seam at the store lock. Net about 0.

Proof: send the forbidden notification from the hub; each test must fail every time.

### hub-app-rpc-10 (medium, flaky-risk): 119 positive waits use a one or two second limit

119 `time.After` calls of one or two seconds, 56 in relay_recovery and 45 in relay_stop. The file already documents this failure: relay_recovery 2324-2343 says a fixed bound expired under `-race` on a loaded runner, and `awaitRelayResync` raises only its own bound. testing.md, "Waiting in Go tests", says not to write helpers with their own timeout; `internal/testwait` is the shared ceiling.

Plan: one `awaitRelay[T](t, ch, what)` receive in `app_rpc_relay_helpers_test.go` using a single generous ceiling, replacing the inline selects, `expectRelayResync` and `awaitRelayResync` (also used 17 times in `app_relay_test.go` and once in `e2e_test.go`). Then delete `relayResyncTimeout`, the two race and norace constant files, and their two tests (finding 11). parity 508 sleeps 150 ms inside a resume to widen a race; hold the resume on a channel until the second caller has joined. Net about -330.

### hub-app-rpc-11 (medium, over-testing): tests whose subject is test-only code

- descendant_discovery 104, 133 and 172 (91 lines) test `retryableChildDiscoveryRead`, `retryChildDiscoveryReads` and the forcing seam.
- relay_recovery 2367 and 2384 test `relayResyncTimeout` and `awaitRelayResync`; the second is skipped without `-race`.
- app_rpc_test 1030, 1067, 1134, 1184 and 1224 test the isolation of `newHubRPCTestServer`.

testing.md says "Never test test-only helpers" and lists such tests as deletion candidates. Plan: delete the first two groups. For the third, keep 1184, which also proves over the wire that `apiKey/set` then status agree, and delete 1030, 1067, 1134 and 1224. `TestBareHubConfigKeepsAuthStateUnderItsHubStateRoot` (1101) covers production code and stays. Net about -270.

At risk: 133 also checks that the production classifier turns `ErrLockBusy` into an automatic-retry locked answer. The named survivor is `TestAnswerPastTranscriptIndexErrorClassifiesLockContention` (`app_threadread_repair_test.go:300`), which asserts the same typed answer and automatic disposition. Losing the fixture-isolation tests means a shared-root regression would show as cross-test interference, so this group is Jesse's call.

### hub-app-rpc-12 (medium, duplicate-tests): four instance broadcast tests repeat a table

instance_broadcast 93 (create), 363 (edit), 581 (remove) and 616 (setDefault) check only that `evener/auth/updated` arrives. `TestHubRPCInstanceBroadcastEchoesOriginClientId` (250) runs the same four mutations and checks the broadcast, its origin ID and its key shape.

Plan: delete the four; survivors are the `create`, `edit`, `remove` and `setDefault` subtests. The no-origin control (346) stays. Net about -130. Proof: drop the instance commit broadcast; all four subtests must fail.

### hub-app-rpc-13 (medium, duplicate-tests): settings store tests come in copied families

- transcript_display 40 is contained in 82, except for the check of the PATCH result.
- agents_doc 154 is 82 without the disk checks and with a "no second notification" check.
- agents_doc 23, 39 and 63 are three rows of one get test.
- `receiveKeybindingsChanged`, `receiveTranscriptDisplayChanged` and `receiveAgentsDocChanged` are the same function for three types, as are the three `assertNo` helpers. The two `assert...WireCode` helpers wrap `requireWireError`.

Plan: move the result check into 82 and delete transcript_display 40; move the no-second check into agents_doc 82 and delete 154; table the three gets; one generic `receiveNotification[T](t, client, method)`. The keybindings and transcript-display behaviors are different production stores, so both sets of behavior tests stay. Net about -150. Proof: broadcast twice from the commit hook; both survivors must fail.

### hub-app-rpc-14 (medium, duplicate-tests): thread_start and model_list permutations

- thread_start 34, 230, 261, 392, 431, 580, 625 and 787 capture a spawn request and check one resolved field. 363, 469, 546 and 831 check a rejection before spawn. Two tables.
- model_list 15 and 62, and 137 and 160, differ by one input. One table of contract, daemon answer, wanted rows and diagnostics. Keep the cache tests (90, 234) and the real launch check (192).

Net about -330. The last group (831) was read by title and header only.

### hub-app-rpc-15 (low, duplicate-tests): ValidateLaunchPath is tested in the wrong package, twice

thread_start 321, 331, 341 and 352 call `fspaths.ValidateLaunchPath` directly. `internal/fspaths/app_paths_test.go` already covers command on PATH (469), valid output file (526), missing parent (662) and nonexistent path (672) in `checkValidateLaunchPath`, which runs from the seed corpus of `FuzzAppPathsBehaviorProgram`.

Plan: delete the four. Net about -42. The survivor for 321 uses kind `any`, not `dir`, but both reach the same `os.Stat` branch before the kind switch. Those survivors match error text; that debt belongs to the fspaths slice.

### hub-app-rpc-16 (medium, duplicate-helpers): smaller setup blocks

- item_paging 430, 495, 561 and 622 serve a real daemon transcript behind a hub with the same 15 lines. A `newPagingHub(t, texts)` helper returns daemon, client and ref.
- deletion_fence writes "store with this target deleted" eight times; parity three and retry five. One `deletedTargetStore(t, ref, threadID)`.
- session_image refusals (232-408) build a past index and a server in all 12 subtests; about ten are rows of one table (folder content, params, wanted info).
- item_paging's `slicesEqual` (1348) is `slices.Equal`; its 16 uses plus one elsewhere are mechanical.
- helpers 517-521: the comment for `newHubRPCTestServerWithWeb` sits above `rosterOverRunDir`; four `relayLifecycleSource` methods are at 601-615, away from the type at 43.

Net about -330.

### hub-app-rpc-17 (medium, duplicate-helpers): settings_overview repeats its launch.toml setup

13 tests (204-629, 718-823) write launch.toml, build the config, call the overview and check nil, error and length. A local `overviewWithLaunchConfig(t, toml, repo)` plus two tables, one for diagnostics (368, 453, 578, 603, 629) and one for environment expansion (408, 532). The security cases (718, 775, 823) stay as separate tests. The `t.Skipf` when `true` or `printenv` is missing cannot fire on a supported platform. `os.Unsetenv` at 787 is not restored. Net about -200.

### hub-app-rpc-18 (medium, weak-oracle): t.Fatal inside daemon handlers

39 `t.Fatal` calls sit in RPC handlers or spawner callbacks, which run on server goroutines: app_rpc_test 11, thread_read 11, resume 8, parity 6, effort_resume 2, thread_start 1. Examples: app_rpc_test 231, 532; thread_read 192, 1676, 1931, 2502. `FailNow` must run on the test goroutine. Here it ends the connection's worker instead, so the caller, which often uses `context.Background()`, can wait for a reply that never comes and the failure shows as a package timeout.

Plan: replace each with `t.Errorf` and a returned error, or record the parameter and assert it in the test body. The helpers from findings 1 and 5 remove many of the sites. Net about 0. The count comes from a script that matches closures by indentation; recheck it when fixing.

### hub-app-rpc-19 (low, weak-oracle): message text used as the oracle

- resume 676-775 checks for `pid 104`, `kill 104`, `/shutdown` and protocol names in the error message.
- parity 812 and 919 compare the whole message `target has been deleted: local:...` to tell which alias failed.
- resume 1025 matches `session is processing`.

`appwire.ErrorData` (`appwire/errors.go:481`) has no field for the blocking process or the failing ref, so these tests have nothing structured to assert. Plan: assert `evenerErrorInfo` and `mutationOutcome` where they suffice and send the rest through the existing allowlist. Do not delete them. Checks on text the test itself injected (thread_start 316, threadlist 364 and 383, relay_recovery 2109 and 2133) are pass-through checks and are fine.

resume 491-495 and 509-513 assert that a removed `[hub] lifecycle` log stream is absent. Delete both loops, and `capture` if nothing else uses it.

### hub-app-rpc-20 (low, organization): gaps is named for coverage, not for a topic

gaps holds past-fallback ownership stamping (86-756), launch config root (56-82) and one error constructor (24). testing.md forbids coverage labels in names. Rename it for saved-history ownership and move the other four tests beside their code. 149, 167 and 187 are the same call with three rosters: one table. Net about -25.

### hub-app-rpc-21 (medium, slow): 6 of 444 tests run in parallel

Five in app_rpc_test and one in model_list. testing.md's parallel-by-default rule is written for the agent module, but the reason holds here. Real blockers in the slice are package variables (`resolveTurnStartSource`, `resumeTurnStartThread`, `rosterOwnershipSnapshot`, `observeHubRelay`, `hubAsideSession`) and 23 `t.Setenv` calls. `newHubRPCTestServer` already gives each test private roots.

Plan: after the helper work, mark tests parallel file by file, starting with thread_read, item_paging and relay_recovery, which showed no overrides in the ranges read. `observeHubRelayWait` is process-wide and read by every relay, so the relay_stop and deletion_fence tests that install it stay serial. Check each batch under `-race`. The gain is unmeasured. Net about +150.

## Recommended sequence

1. Oracle fixes first, since they can expose real failures: 9, 18.
2. Straight deletions with named survivors: 8, 11, 12, 13, 15.
3. Shared helpers, one PR per area: 1; 7 with 10; 5 with 6; 16.
4. File-local folds: 3 with 4, 14, 17.
5. Split and rename after the files have shrunk: 2, 20.
6. Parallelism last: 21. Copy oracles (19) follow the existing allowlist work.

Estimated total: about 4,050 lines removed from 28,580, with all production behaviors kept.

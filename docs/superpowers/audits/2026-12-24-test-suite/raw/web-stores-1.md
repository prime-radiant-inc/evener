# web-stores-1: web store tests (credentials, host operations, mutation outbox, keybindings, extensions, prefs, background threads)

Scope: 77 files, 37,094 lines, under `cmd/evener-hub/frontend/src/stores/`. Bare file names below are in that directory. `pkg/` is `appwire-client/typescript/`. Line numbers are at commit e07fce9ff7.

## Health

Assertions are mostly behavioral, run against real shared code, with a fake only at the AppWire client boundary. There are no skipped or focused tests. The drag comes from three things.

1. Most of these stores are thin bindings over shared cores in `pkg/`. Some large web files retest cores the package already tests (extensions, hub update, connection). Others are the main tests for a core the package barely tests (mutation dispatcher, outbox, keybindings).
2. The same setup is written out many times: about 100 hand-rolled deferred promises, eight copies of the session-action setup, and three copies of the outbox id and intent builders.
3. A small group of tests pass without proving what they claim. The clearest are the dispatcher "edge cases", which assert the state a row already has before it is sent.

No product defects were found.

**Read in full:** `threads.connection`, `daemonResidents` (production) and most of its test, the "edge cases" block of `mutationDispatcher`, `hostRouting`, `mutationClientIdentity`, `threadHydrationTestUtils`, `testing/legacyOutboxRows`, `mutationOutboxTestUtils`, `settingsHost`.
**Read in part:** `credentials` (1-1380, 1713-1990), `extensions` (all but 470-540), `keybindings` (1-530, 1354-1930), `mutationDispatcher` (about half), `hostOps` (40-345, 755-1080, 1200-1460, 1805-1905, 2285-2330, 2445-2660), `prefs` (1-667), `hubUpdate` (85-520), `mutationOutbox` (369-660), `cancel` (1-300, 416-525), `conformance` (44-95), `agentsDoc`, `settingsOverview`, the three `*Host` files (second half of each), `threads.backgroundRecovery` (215-460), `threads.backpressure` (1-215, 285-315), `threads.deliveryRecovery` (1-90), `threads.backgroundOwners` (205-235), `threads.backgroundSettle` (60-124).
**Not opened beyond titles or counts:** `queuedMessages`, `backgroundTranscripts`, `humanNoteDrafts`, `bodyHydrator`, `hosts`, `threads.backgroundScheduling`, `threads.bootGenerationAdoption`, `displayedRef`, `iosSQLiteTranscriptCache`, `attachmentHydration`, `liveControls`, `navigation/*`, `sessionActivity*`, and the small files. Findings that touch them rest on grep counts and say so.

Nothing was run: no tests, builds or benchmarks. Line changes are estimates. Every removal needs a seeded mutation that the named survivor catches, plus unchanged statement coverage, in its PR.

## Findings

### High

**web-stores-1-1. Six dispatcher edge-case tests pass even if nothing was sent** (weak-oracle, about -110 lines)
`mutationDispatcher.test.ts:2141, 2157, 2254, 2296, 2311, 2325`. Each asserts only that the row is `submitting`. That is the state right after `enqueueIntent`; the test at 314-336 shows a row that is never dispatched is also `submitting`. A dispatcher that never calls the client passes all six. The row `invalidReceipt` at 541 shows the right check: one call and `attempted: true`.
Fix: one table (wrong id, stale, missing, non-object, incomplete, plain `Error`) asserting one `turn/queue` call, `attempted: true`, `submitting`, and no recovery row.
Mutation proof: return early from dispatch before the request. All six pass today; the table must fail.

**web-stores-1-2. The shared mutation dispatcher and outbox are tested only from the apps** (coverage-tracking, about 0 lines, moves)
`pkg/state/mutation/dispatcher.ts` is 784 lines and its package test is 16 lines. `pkg/state/mutation/outbox.ts` is 577 lines with no test file. Their tests are `mutationDispatcher.test.ts` (2,341 lines) and `mutationOutbox.test.ts:862-1552`, both on web IndexedDB, plus the mobile runtime tests. Web coverage includes package files (`vite.config.ts:310-317`), so the number looks healthy, but someone changing the package finds no tests beside it.
Fix: after findings 1 and 5, move the dispatcher tests, then the discovery tests, to `pkg/state/mutation/`. First check that the package's test setup can use `fake-indexeddb` or an existing in-memory storage. If it can't, leave them and link to them from the package test.

### Medium

**web-stores-1-3. extensions.test.ts retests three package cores** (duplicate-tests, about -800 lines)
Web groups and the package tests that still catch each behavior:

| Web `extensions.test.ts` | Survivor in `pkg/state/extensions/` |
|---|---|
| fetch, add, remove, refresh, edit (120-368) | `marketplaces.test.ts:192-282, 440` |
| ordering (370-540) | `marketplaces.test.ts:389, 583-620` |
| browse cache and in-flight sharing (543-660) | `marketplaces.test.ts:410-479` |
| plugin mutations (790-858) | `plugins.test.ts:97, 118` |
| launch layer (860-920) | `launchLayer.test.ts:39-105` |
| debounce (1135, 1201, 1226, 1355) | package notification tests |

Move first, because no package test covers them: a rename fences a browse under the new name (342), a retired browse leaves its replacement registered (661), a waiter on a retired browse waits for the replacement (707).
Keep in web: reset (90-118), path validate and complete (922-984), wiring and client replacement (745, 1038, 1056, 1105, 1323), wrapped host notifications (1249-1321), and one smoke test per core.

**web-stores-1-4. hubUpdate.test.ts retests the package controller** (duplicate-tests, about -330 lines)
`hubUpdate.ts` owns only health polling, reload and the reconnect reconcile. Web 90-262, 268, 290, 437, 459, 476, 495, 525 and 565 repeat `pkg/hubUpdate.test.ts` `runCheck`, `setChannel` and `apply` blocks (88-330).
Move first: `runCheck` clears `restartTimedOut` (158). The package block I read covers that only for `setChannel`.
Keep in web: polling until the version changes (318), timeout (369), aborted hung fetch (398), `started_at` polling (583), `installAndRestart` through reload (625), and one check smoke test.

**web-stores-1-5. Dispatcher rejection tests repeat one 25-line harness** (duplicate-tests, about -200 lines)
`mutationDispatcher.test.ts:2211` repeats 1245 (same error, same recovery reason). 2173 is a subset of 676. The reason fallback chain (1245, 2193, 2233, 2272) and the refusal-to-wire-certainty cases (708, 729, 754, 779, 812, 842) differ only in the error thrown and the expected row.
Fix: delete 2173 and 2211; fold the other two groups into two tables. Every distinct error stays a row.

**web-stores-1-6. keybindings.test.ts is the only home for shared-core behavior** (organization, about -130 lines)
`keybindings.test.ts` is 2,182 lines for a 128-line binding over `pkg/keybindingsStore.ts` (1,618 lines). Its write serialization, pre-flight validation, conflict refresh and rollback tests have no package equivalent. They must move, never be deleted.
Fix: move them to `pkg/keybindingsStore.<topic>.test.ts`. Keep connect, replace, ready-generation and pref wiring (615, 1929-1995) in web. While moving: merge 1808 and 1863, which build the same 50-line scenario, and make a table of the pre-flight rejections (345, 367, 382, 395, 476, 500) that asserts no request and the `warnings.reason` code.

**web-stores-1-7. credentials.test.ts mixes package-core races, host partitions and echo rules in 3,115 lines** (organization, about -250 lines)
The file is over the 2,500-line guide. Web 78, 93, 179, 325 and 1729 have package survivors at `pkg/state/credentials/instances.test.ts:204, 375, 362, 219/234, 779/810`. The refresh, read and toggle merge races (380-1190) have no evident package equivalent.
Fix: delete the five duplicates; move 380-1190 beside the core; split the rest into host partitions (1383-1711), device start and the registry-revision rule (2723-3115); make a table of the thin request-proxy tests (1713-1960).
Not claimed: the echo tests (2086-2660) look like package 1007-1300, but I did not compare them pair by pair.

**web-stores-1-8. About 100 hand-rolled deferred promises** (duplicate-helpers, about -450 lines)
A regex for `new Promise(resolve => { x = resolve })` finds 98 in the slice: credentials 42, keybindings 14, agentsDoc 10, extensions 9, mutationOutbox 7, the rest 3 or fewer. The kit exists: `deferred()` in `@evener/appwire-client/testing/deferred`, and `deferRequest`, `gateSettlements` in `testing/fakeClient`. `credentials.test.ts` already imports it. `extensions.test.ts:21` and `:36` define local copies of the last two.
Fix: replace mechanically, file by file, after the deletions above so no doomed line is edited. No new helper.

**web-stores-1-9. Eight session-action files copy the same setup, and six collect retries nobody reads** (duplicate-helpers, about -280 lines, cross-cutting)
The `beforeEach`, `afterEach` and retry-scheduler block at `threads.backpressure.test.ts:37-85` and `threads.deliveryRecovery.test.ts:41-89` also appears in `threads.sendResumes`, `stopRetry`, `stopCancellation`, `stopDurability`, `resumeFences` and `sessionActions`. In the first six, `scheduledHydrationRetries` is only declared, reset and pushed to. Only `resumeFences:304` and `sessionActions:1650` read it.
Fix: one `installSessionActionHarness()` in the existing `threadsSessionActionsTestUtils.ts`. The six files install a no-op scheduler, so real retries stay suppressed. `stopCancellation` resets the connection by `setState` where the others call `resetConnectionStoreForTests`; use the reset.

**web-stores-1-10. Outbox storage tests repeat the shared conformance suite** (duplicate-tests, about -260 lines, cross-cutting)
`pkg/testing/mutationOutboxStorageConformance.ts` already runs on web and mobile. Exact repeats: `mutationOutbox.test.ts:420` and `:483` (conformance 517, 555), `cancel.test.ts:711` (conformance 506). `mutationOutbox.test.ts:503` repeats 548 but also checks a later `settleApplied`; add that line to the suite, then delete it.
Web and mobile each keep copies of cases the suite lacks: id collisions (`mutationOutbox.test.ts:119, 143, 162`; `mobile-native/src/mutationOutboxStorage.test.ts:349, 370, 405`) and cancellation classification (`cancel.test.ts:68`; mobile 1296).
Fix: lift those into the suite once and delete both copies.

**web-stores-1-11. Fixed sleeps in the background-thread tests** (slow, about -5 lines)
- `threads.backgroundSettle.test.ts:96` sleeps 400 ms and then awaits `hold.reached`, the actual signal. The sleep adds nothing. Line 89 sleeps 50 ms before a settle helper.
- `threads.backgroundOwners.test.ts:224` sleeps 50 ms to let a cache write land.
- `threads.backgroundRecovery.test.ts:340` sleeps 50 ms and then takes a baseline call count. A replay that lands later makes the `attemptsBeforeEnd + 1` check at 347 wrong. Line 359 sleeps 50 ms to prove no call happened.
- `threads.backpressure.test.ts:196` and `:304` race a settle helper against 100 ms, three times. If the helper is slow, the "only one request" check runs before the work it guards.

Fix: delete the 400 ms sleep. Replace the others with the named settle helpers or a wait on the recorded write or call. Prove the negative checks by seeding a redispatch.

**web-stores-1-12. hostOps.test.ts asserts user-facing sentences** (weak-oracle, about -60 lines)
`hostOps.test.ts:88-172` checks full refusal sentences, for example `"A newer plan has superseded this confirmation."`; 1822-1870 checks labels; 2299-2315 checks outcome lines. The project rule forbids matching copy. `refusal.kind`, `remnantId`, `operationId`, `tone` and the recovery action already carry the behavior. Checks that a daemon's own message passes through unchanged (1033-1051) are data and stay.
Fix: keep the table at 88 on `kind`, and assert that the hub's detail and the ids appear. For timeouts, assert the recovery action and that `plan` carries no operation id.
At 2,866 lines the file is also over the guide: split it by the existing groups (refusals and plan, restart, operations polling, teardown repair, provision).

**web-stores-1-13. Three copies of the per-host instance registry, each with its own test file** (duplicate-tests, about -150 test lines, cross-cutting)
`extensions.ts:225-330`, `agentsDoc.ts:225-350` and `launchConfig.ts` each implement: reuse on the same registration, rebuild on a changed one, evict when the registry drops the host, refuse afterwards. `extensionsHost.test.ts:137-251`, `agentsDocHost.test.ts:110-226` and `launchConfigHost.test.ts:130-236` test that list three times. Today each test guards separate code, so none can go.
Fix: extract the registry (three real callers, same lifecycle), test it once, and leave each store one routing test and one disposal test. This is a production change; if it doesn't delete more production lines than it adds, leave both as they are.

### Low

**web-stores-1-14. threads.connection.test.ts retests the package connection core** (duplicate-tests, about -130 lines)
Survivors in `pkg/state/connection/core.test.ts`: capture and mirror 223, idempotent 242 and 251, cached metadata 106, replacement 298, re-entrant connect 318, late callback 135. The `FakeClient` block (31-41) tests the test double, which has its own file, `pkg/testing/fakeClient.test.ts`; add the "connecting" refusal there if it is missing.
Keep: the hook test, "a client swap retires the outgoing client's thread-subscription registry", and "a state change during publication is not lost" (move that one to the core; I found no equivalent there).

**web-stores-1-15. An unreachable guard in daemonResidents, held up by a test-only export** (dead-code, about -55 lines)
`daemonResidents.ts` runs `runRefresh` only through `ensureInflight`, which allows one at a time, so `latestGeneration` can never differ in production. The test at `daemonResidents.test.ts:148` reaches it by calling `_clearDaemonResidentsInflightForTests`, exported only for that.
Fix: delete the counter, the export and the test. The shared in-flight test stays.

**web-stores-1-16. Four copies of the old-version-open test** (over-testing, about -70 lines)
`mutationOutboxIndexedDB.cancel.test.ts:420, 444, 470, 497` differ only in the version (2, 3, 4, 5) and all assert `VersionError`. Fold into `test.each([2, 3, 4, 5])` with one comment on why the open must fail. The migration tests stay.

**web-stores-1-17. Repeated outbox builders and a hand-copied row rewrite** (duplicate-helpers, about -90 lines)
`idSequence` is defined in `mutationOutbox.test.ts:47`, `cancel:49`, `displayedRef:39` and `promoteRetire:173`; `intent()` in four files; `interruptIntent` in two. `mutationOutboxIndexedDB.conformance.test.ts:44-91` writes the same raw IndexedDB rewrite twice, which `testing/legacyOutboxRows.ts` already exports as `rewriteOutboxRowWithoutFields`.
Fix: put the builders in the existing `mutationOutboxTestUtils.ts` and call the existing rewrite helper.

**web-stores-1-18. prefs.test.ts writes the same four tests per preference** (over-testing, about -150 lines)
`prefs.test.ts:59-227` and `:410-489` repeat default, persist, reload and bad-value fallback for each enum and boolean preference. Fold into one table of key, default, other value, stored form and bad value. Keep as named tests: the `enterToSend` encoding, the stored `"0"` title opt-out, theme by key absence, DOM mirroring and width clamping.

**web-stores-1-19. Review history in comments and test names** (docs, about -60 lines)
A grep for review rounds, finding numbers, component numbers, spec sections and issue numbers matches 158 lines. Most are in `queuedMessages` 24, `mutationDispatcher` 19, `keybindings` 19, `hostOps` 16, `cancel` 15 and `backpressure` 13. Some are in test names: `keybindings.test.ts:1163` "(finding 34)", `hostOps.test.ts` "operations polling (S15)". The project keeps history in commit messages.
Fix: rewrite each as the invariant it protects, in the same PR that touches the file.

## Recommended sequence

1. Findings 1 and 11. They make weak or timing-dependent tests trustworthy.
2. Findings 3, 4 and 14: move the uncovered cases to the package first, then delete the web duplicates.
3. Findings 5, 16 and 18: table folds. Finding 15: dead code.
4. Findings 9 and 17: shared setup. Finding 10: conformance lifts, coordinated with the mobile slice.
5. Findings 6, 7 and 2: moves to the package, after the folds so less code moves.
6. Finding 8 in whatever is left. Finding 12, with the hostOps split. Finding 19 goes along with each PR.
7. Finding 13 only if the production extraction is approved.

Estimated total: about 3,400 fewer test lines without finding 13, before overlap between findings (deleting a duplicate also removes its deferreds and comments).

Looked at and left alone: `hostRouting.test.ts` pins the shared Go and TypeScript method list, which no package test does. `mutationClientIdentity.test.ts` covers the web `sessionStorage` adapter; only its test at 48 repeats a package test.

## Inventory

Test counts are declarations; a `test.each` counts once.

| File | Lines | Tests |
|---|---:|---:|
| credentials.test.ts | 3115 | 117 |
| hostOps.test.ts | 2866 | 113 |
| mutationDispatcher.test.ts | 2341 | 79 |
| keybindings.test.ts | 2182 | 66 |
| mutationOutboxIndexedDB.queuedMessages.test.ts | 1844 | 51 |
| mutationOutbox.test.ts | 1552 | 46 |
| extensions.test.ts | 1370 | 74 |
| threads.deliveryRecovery.test.ts | 1364 | 24 |
| backgroundTranscripts.test.ts | 1249 | 28 |
| humanNoteDrafts.test.ts | 1154 | 26 |
| bodyHydrator.test.ts | 1103 | 48 |
| hosts.test.ts | 1073 | 40 |
| prefs.test.ts | 941 | 87 |
| threads.backgroundScheduling.test.ts | 869 | 13 |
| mutationOutboxIndexedDB.cancel.test.ts | 811 | 28 |
| threads.backpressure.test.ts | 741 | 12 |
| threads.bootGenerationAdoption.test.ts | 700 | 13 |
| hubUpdate.test.ts | 678 | 23 |
| mutationOutboxIndexedDB.displayedRef.test.ts | 646 | 23 |
| threads.backgroundOwners.test.ts | 624 | 13 |
| iosSQLiteTranscriptCache.test.ts | 549 | 16 |
| mutationOutboxIndexedDB.conformance.test.ts | 484 | 9 |
| idbConnection.test.ts | 465 | 17 |
| threads.backgroundRecovery.test.ts | 460 | 5 |
| attachmentHydration.test.ts | 452 | 21 |
| agentsDoc.test.ts | 426 | 21 |
| mutationOutboxIndexedDB.stall.test.ts | 421 | 11 |
| liveControls.test.ts | 394 | 16 |
| daemonResidents.test.ts | 351 | 16 |
| navigation/selectors.test.ts | 292 | 12 |
| mutationOutboxIndexedDB.openDiagnostic.test.ts | 283 | 10 |
| threads.connection.test.ts | 253 | 12 |
| extensionsHost.test.ts | 251 | 12 |
| launchConfigHost.test.ts | 236 | 9 |
| agentsDocHost.test.ts | 226 | 9 |
| navigation/store.test.ts | 223 | 5 |
| testing/stalledIndexedDB.ts | 208 | 0 |
| settingsOverview.test.ts | 207 | 13 |
| connection.test.ts | 202 | 13 |
| threads.clientSwap.test.ts | 189 | 5 |
| mutationOutboxIndexedDB.retarget.test.ts | 182 | 6 |
| mutationOutboxIndexedDB.promoteRetire.test.ts | 179 | 3 |
| sessionActivityTestUtils.ts | 178 | 0 |
| launchConfig.test.ts | 168 | 11 |
| sessionActivity.test.tsx | 163 | 5 |
| commandCatalog.test.ts | 162 | 7 |
| sessionActivitySubscriptions.test.ts | 153 | 3 |
| localStoragePort.test.ts | 132 | 12 |
| hostStoreClient.test.ts | 124 | 6 |
| threads.backgroundSettle.test.ts | 124 | 1 |
| mutationClientIdentity.test.ts | 123 | 6 |
| panelStoreEviction.test.ts | 99 | 5 |
| readyGenerationCallback.test.ts | 99 | 5 |
| shardedMap.test.ts | 99 | 6 |
| navigation/codec.watches.test.ts | 97 | 2 |
| threadHydrationTestUtils.ts | 97 | 0 |
| settingsHost.test.ts | 95 | 8 |
| threadOwners.test.ts | 92 | 6 |
| navigation/shutdownConvergence.test.ts | 90 | 5 |
| readProgress.test.ts | 89 | 7 |
| navigation/binding.test.ts | 84 | 3 |
| taskAggregateReconnect.test.tsx | 79 | 1 |
| conversationHandoffTestUtils.tsx | 78 | 0 |
| archivedList.test.ts | 74 | 3 |
| tasksPanel.test.ts | 70 | 6 |
| keybindings.initialWiring.test.ts | 54 | 2 |
| testing/legacyOutboxRows.ts | 42 | 0 |
| browserBroadcastChannel.test.ts | 39 | 3 |
| testing/indexedDBPump.ts | 39 | 0 |
| extensionsModuleInit.test.ts | 37 | 1 |
| browserRandomSource.test.ts | 35 | 3 |
| hostRouting.test.ts | 35 | 1 |
| keyedWaiters.test.ts | 31 | 2 |
| hostsTestUtils.ts | 20 | 0 |
| testing/recordingBroadcastChannel.ts | 15 | 0 |
| mutationOutboxTestUtils.ts | 12 | 0 |
| navigation/persistence.test.ts | 10 | 1 |

# web-stores-2: frontend thread, transcript and channel store tests

All paths are relative to `cmd/evener-hub/frontend/src/stores/` unless they say otherwise. Sizes are lines. Net-line figures are estimates. No tests, builds or benchmarks were run for this report. Runtimes come from the existing CI vitest report `gate-web-vitest.json` (run 51601585507).

## Health

The slice is 37 files and 34,476 lines. The behavior coverage is strong: tests drive the real store over a scripted `FakeClient` and real `fake-indexeddb`, and most Stop, resume and fallback tests pin a distinct race window. The cost is staging. The same lifecycle, wedged-storage, resume-retry and identity-change setup is pasted from test to test, and seven files are at or near the 2,500-line cap (one is 7,290). No product defect was found.

Runtime is concentrated in one file. `threads.outlineCache.test.ts` accounts for 12.3 s of CI test time over 209 cases. Every other file here is under 2 s, so slimming them helps maintenance and barely moves the clock.

## What was read

- Large contiguous parts read closely: `threads.stopRetry`, `threads.stopDurability`, `threads.outlineCache`, `threads.sessionActions`, `threads.resumeFences`, `threads.sendResumes`, `threads.stopCancellation`, `threads.readOnlyRequests`, `transcriptDisplay`, `transcriptDisplay.adapter`, `useThreadModel.test.tsx`, and the first part of `transcriptCachePort` and `threads.test`.
- Read in full: `threads.entryPostCut`, `threads.entryReadCut`, `threads.entryPendingBudget`, `threads.moduleLoad`, `wiredClient`, `withDeadline`, `transcriptPayloadBudget`, the two shared `*TestUtils.ts` files, `throwingGetterTestUtils.ts`.
- Partly read: `threads.escalations`, `threads.frameTimes`, `threads.sessionCache` (header), `threads.notificationRouting`, `useThreadModel.test.ts`.
- Titles only, bodies not opened: `threads.retirement`, `useThreadClaim.handoff`, `topNotes`, `transcriptResidency`, `threads.entryAuthority`, `versionedChannel`, `threads.history`, `threads.foregroundRelease`, `transcriptDisplay/draftStorage`. No duplicate claim is made about these.

## Inventory

| File | Lines | Test declarations |
|---|---:|---:|
| threads.outlineCache.test.ts | 7290 | 129 |
| threads.stopRetry.test.ts | 3702 | 61 |
| threads.sessionActions.test.ts | 2861 | 79 |
| threads.test.ts | 2721 | 68 |
| transcriptCachePort.test.ts | 2495 | 48 |
| threads.stopDurability.test.ts | 2480 | 48 |
| threads.resumeFences.test.ts | 1610 | 29 |
| threads.sendResumes.test.ts | 1439 | 20 |
| threads.stopCancellation.test.ts | 957 | 26 |
| useThreadModel.test.tsx | 941 | 11 |
| transcriptDisplay.test.ts | 845 | 30 |
| threads.readOnlyRequests.test.ts | 802 | 35 |
| transcriptDisplay.adapter.test.ts | 686 | 16 |
| threads.escalations.test.ts | 648 | 23 |
| threads.sessionCache.test.ts | 553 | 9 |
| threads.notificationRouting.test.ts | 541 | 14 |
| threads.retirement.test.tsx | 517 | 1 |
| useThreadClaim.handoff.test.tsx | 399 | 7 |
| topNotes.test.ts | 370 | 15 |
| transcriptResidency.test.ts | 308 | 7 |
| threads.entryAuthority.test.ts | 306 | 4 |
| versionedChannel.test.ts | 292 | 9 |
| threads.history.test.ts | 276 | 5 |
| threads.entryReadCut.test.ts | 205 | 3 |
| threads.frameTimes.test.ts | 195 | 15 |
| threadsSessionActionsTestUtils.ts | 163 | helper |
| threads.entryPostCut.test.ts | 161 | 5 |
| threads.foregroundRelease.test.ts | 140 | 8 |
| threads.entryPendingBudget.test.ts | 129 | 1 |
| transcriptDisplay/draftStorage.test.ts | 128 | 7 |
| useThreadModel.test.ts | 92 | 2 |
| threadsStopDurabilityTestUtils.ts | 56 | helper |
| wiredClient.test.ts | 45 | 3 |
| threads.moduleLoad.test.ts | 40 | 2 |
| withDeadline.test.ts | 36 | 3 |
| transcriptPayloadBudget.test.ts | 28 | 3 |
| throwingGetterTestUtils.ts | 19 | helper |

## Findings

### web-stores-2-1 (high, organization): outlineCache.test.ts is three times the file cap and mixes two layers

`threads.outlineCache.test.ts` holds 11 describes: cached outline open 567, change-only capture 3401, read commits 3713, archive state 4023, live history 4036, older pages 5098, lookup failures 5210, legacy peers 5222, normalization 5270, watches 5354, review regressions 5541. The first block mounts the transcript reader (`mountPagingReader` near 1130, scroll 1757, Find 1809, Settings Clear paging from 1975), which is UI behavior rather than store behavior. The last describe, "outline review regressions", is a review label the project rules forbid, and its cases belong to the earlier topics.

Plan: move tests whole. Put the shared header (about 101-560) in `outlineCacheFixtures.ts`. Split into `threads.outlineCache.open`, `.readCommits`, `.liveHistory`, `.olderPages`. Move reader tests to a new topical file beside `panes/session/transcript/useTranscript.test.ts`. Distribute the "review regressions" cases by topic. Compare `scripts/ops/test-inventory.sh` before and after. Net about +60. The split also lets the pool run the 12.3 s in parallel.

### web-stores-2-2 (high, duplicate-helpers): the wedged-storage ladder is pasted 36 times

`wedgeDatabaseOpens(` appears 13 times in stopRetry and 23 in stopDurability, with the same fake-timer list each time. The block is: close storage, wedge opens, install fake timers, run the verb, advance, assert wire calls, restore both, then often reopen a reader to prove no row. Examples: stopRetry 170, 939, 973; stopDurability 1671, 1937, 1962, 1987, 2050, 2140, 2204, 2245.

Plan: add `withWedgedStorage({storage, indexedDB, databaseName}, body)` and `expectNoDurableRow` to `threadsStopDurabilityTestUtils.ts`. Then fold two real tables: verbs that stay fail-closed (Stop 919, Clear 955 and note 983 in stopRetry; Promote stopDurability 1987) and verbs that fall back (Queue 1937, Drain 1962). Keep every ordering and marker test as its own test. Net about -350.

Proof: make Promote eligible for the fallback, and separately drop Drain from the fallback set. The matching table row must fail each time.

### web-stores-2-3 (high, duplicate-helpers): resume-retry tests repeat their staging, and the block deserves its own file

stopRetry 2270-3702 is about 26 tests on scheduled resume retries. The `resumeRequired = true` fixture appears 18 times in the file. One 12-line block repeats at 2391, 2513, 2623, 3002, 3104, 3168, 3226, 3498, 3620. The identity-failure prologue repeats at 2937, 3299, 3338, 3376, 3438, 3554. Tests at 2381, 2440, 2503, 2555 and 3094 inline the scheduler that `trackScheduledResumeRetries` already provides.

Plan: move the block whole to `threads.resumeRetry.test.ts`, use `trackScheduledResumeRetries` everywhere, and add `stageArmedResumeRetry` and `foreignStop(ref)`. Net about -400 with no test removed.

### web-stores-2-4 (medium, duplicate-helpers, cross-cutting): the store lifecycle harness is copied into nine files

The same roughly 35-line reset, mutation-database delete, cache-port install and teardown sits at stopRetry 57-101, stopCancellation 56-91, sendResumes 52-87, resumeFences 57-95, sessionActions 65-101, stopDurability 57-89, threads.test 158-209, and in two files outside this slice (`threads.backpressure`, `threads.deliveryRecovery`, found by grep). Some keep a private `scheduledHydrationRetries` array beside the shared one.

Plan: one `installThreadsStoreLifecycle()` in `threadHydrationTestUtils.ts` that registers the hooks and returns the cache accessor. Net about -230.

### web-stores-2-5 (medium, duplicate-helpers, cross-cutting): threads.test.ts redeclares exported helpers, and flushUntil has three meanings

threads.test.ts redeclares `flushUntil` 56, `nextHandledRequest` 60, `settleCallerContinuations` 89, `connectMutationClient` 149 and `mutationReceipt` 165 although it already imports from `threadsSessionActionsTestUtils.ts`. `flushUntil` is defined about 11 times in stores with microtask, macrotask and 5 ms polling semantics (`threads.entryPostCut` 70, `threads.notificationRouting` 48, `useThreadModel.test.ts` 26, `threads.outlineCache` 335). Several return silently when the condition never arrives. Two exported `readResponse` helpers differ: `threadHydrationTestUtils.ts:15` is unversioned and `threadsSessionActionsTestUtils.ts:12` is versioned.

Plan: import the shared helpers, rename the versioned one, and keep one macrotask-based `flushUntil` that throws on non-arrival, as `useThreadModel.test.ts:26` does. Net about -130. Risk: a throwing wait may expose tests whose condition never arrived. Investigate those rather than relaxing the helper.

### web-stores-2-6 (medium, flaky-risk): negative assertions wait on fixed pumps

`flushIndexedDBUntil(() => false)` means "do 30 IndexedDB reads and hope". It appears 79 times in stopRetry, 11 in sendResumes, 7 in sessionActions and 6 in threads.test. Loops of `nextMacrotask` or `listOutbox` do the same (stopRetry 210; stopDurability in the stale-marker and failed-read tests, with 80 and 10 iterations). If the production path gains steps, "nothing was sent" passes before the work happens. testing.md asks for a signal, not a window.

Plan: await the owning event (epoch read done, scheduler armed, `resumeFailures.get(ref)?.stopCanceled` as stopRetry near 3215 does), then assert. Where no signal exists keep one named `settleStoreWork()` helper. Net about -120. Proof: add several awaits to the guarded path along with the seeded bug; the converted test must still fail.

### web-stores-2-7 (medium, weak-oracle): error copy is used as the oracle where typed errors exist

resumeFences asserts "Stop canceled this pending action" at 978, 1054, 1153, 1249, 1346, 1385-1387, 1421-1422 and 1445, although `StopCanceledError` is exported at `threadsErrors.ts:13`. "no client connected" is matched in stopCancellation 511, 527, 616-617, 634-635 and readOnlyRequests 80, 259-261, 667. stopDurability's restart-blocked send matches "isn't available until this session is resumed". The reconnect test in sessionActions matches the client's message.

Plan: `toBeInstanceOf(StopCanceledError)` or another existing class. Where only prose exists, assert rejection plus no wire call and no row. Strings the test itself throws may stay. Net 0.

### web-stores-2-8 (medium, duplicate-tests): sessionActions wire-param tests should be a table, and one test is an exact duplicate

"setVisionModel maps a Conflict rejection" (709) repeats the `thread/vision-model/set` row of `conflictingActions` (table at 1775). Delete it; the row is the survivor. The one-call pass-through tests at 689-745 and 1366-1425, and readOnlyRequests 52, 199, 223, 247, differ only in action, method and params. The send, steer and queue encoding tests at 1807-1965 and 1994-2150 differ only in attachments and expected input.

Plan: two `test.each` tables. Keep 2037 and 2059 as separate rows because client state differs. Net about -200. Proof: drop one param per action; its row fails.

### web-stores-2-9 (medium, duplicate-tests): promoteQueuedAsSteer attachment tests repeat one staging block

sessionActions 2416, 2497, 2523, 2557, 2609, 2639, 2675 and 2787 share staging, a never-settling hold and an outbox read. Fold 2497, 2523, 2557 and 2639 into a table. 2609's served-identity expectation is the second image of 2639, so drop 2609 with 2639 as survivor. Keep 2416 (blob bytes), 2675 (reload) and 2787. Net about -120. Proof: strip `attachmentRefId` or `contentSha` from the served image; the 2639 row must fail.

### web-stores-2-10 (medium, duplicate-tests): refused-promote settle tests overlap

stopDurability 753 and 846 have the same setup; 846 adds only the wakeup broadcast. Fold 846 into 753 and record wakeups there. The broadcast recorder is inlined in stopDurability 636, 846, 934 and stopRetry 622, so share `recordOutboxWakeups()`. Keep 636 (evidence before the press), 934 (reconcile on hydration) and 1041. Net about -170. Proof: drop the broadcast on retire; the folded 753 must fail.

### web-stores-2-11 (medium, duplicate-tests): the web transcriptDisplay suite re-tests the package store

The web store adapts `appwire-client/typescript/transcriptDisplayStore.ts`. transcriptDisplay.test.ts 222, 246 and 458 match package tests at 908, 970 and 425. In the malformed table at 322, only the extra-key row and draft retention are web-owned; the package accepts extra keys and clears the draft (1451, 1461). About ten lines of connect, features and refresh repeat in most hub tests of transcriptDisplay.test.ts and transcriptDisplay.adapter.test.ts.

Plan: first move the shape rows the package lacks into the package table, since it covers only a revision too far ahead. Then remove the web copies, keep extra-key plus draft retention and all wiring tests (466, 490, 514, 563, 575, 585, 604), and add `connectSupportedHub`. Net about -250. Proof: disable stale-revision rejection in the package store (package 425 fails) and disable the web exact-reply check (the kept row fails).

### web-stores-2-12 (medium, duplicate-helpers): sendResumes copies its identity-change fixture eight times

The from/to `thread/read` plus `thread/resume` staging appears at 339, 478, 545, 611, 695, 790, 888 and 983. Later tests already use `stageResumeSwapStop` (1080). Extract `stageIdentityChangingResume({from, to})` and `seedParkedRow`. No test removed. Net about -200.

### web-stores-2-13 (medium, duplicate-helpers): resumeFences repeats its Stop-versus-refresh staging

Tests at 929, 994, 1086, 1180 and 1275 pin different windows but share the shutdown handler, counted turn/start, refresh, pending row and `reconcileIdentities` hold. Extract `stageRefreshStop()`. Keep all five. Net about -150.

### web-stores-2-14 (low, duplicate-helpers): guard-registration tests share a preamble

stopRetry 194, 309, 440 and 516 open with the same 12-line lost-response staging, and the `enqueueInterruptAndCancel` payload is written out at nine sites in that file. The four tests cover different mint and settle paths, so keep them and share `stageBlockedUnknownRow()` and a payload builder. Net about -110.

### web-stores-2-15 (low, duplicate-tests): read-action reconnect and no-client tests are copied per action

readOnlyRequests 88, 269, 292 and 689 are the same reconnect wait for listTasks, listJobs, jobOutput and listModels; 79, 258 and 666 are the same no-client case. Use one table each with a row per action. Delete 576 and 670, which test the test-only `resetThreadsStoreForTests`. Net about -95. Proof: remove the ready wait from any one action; its row fails.

### web-stores-2-16 (low, duplicate-tests): small folds

- stopCancellation 505, 517, 603, 627: a table of preexisting obligation by one or two overlapping Stops.
- notificationRouting 53 is covered by 286 once 286 also emits a ref-carrying status frame. Fold it there.

Net about -50. Proof: make routing create a model or copy the map for an unknown ref; 286 must fail.

### web-stores-2-17 (medium, over-testing): one outlineCache table contains its own logic

outlineCache 5753-5936 runs 12 rows of first, replacement, fallback and retained through roughly ten conditionals and nested-ternary expectations. 635-718 and 5696-5751 are milder versions. The expected value is computed rather than stated. Split into three straight-line tables (reopen order, replacement, saved-index fallback) with literal expectations and all 12 cases kept. Net about -40.

### web-stores-2-18 (low, flaky-risk): outlineCache polls real 5 ms timers

`flushUntil` at 335-341 polls `setTimeout(5)` up to 200 times for 33 callers, beside 41 `waitFor` calls. Its ceiling of about 1 s ignores the wait budget set in `testSetup.ts`. Replace it with `waitFor`. Net about -8.

### web-stores-2-19 (low, duplicate-helpers, cross-cutting): hand-rolled deferreds and gated ports

Files that import `deferred` from `@evener/appwire-client/testing/deferred` still write `let resolveX` pairs: stopRetry 14, sessionActions 10, sendResumes 7, threads.test 7, stopDurability 7. See stopDurability's commit-rearm and arm-quiescence tests and the `hungRead` and `hungWatch` holders in threads.test. outlineCache 426-540 also defines seven one-off port subclasses, two of them the same gate. Use `deferred` as each file is touched, and merge the two gates. Net about -200.

### web-stores-2-20 (low, dead-code): two unused helpers hide behind underscores

threads.test.ts `_readResponseWithId` (95) and `_sameEpochReconnectFixture` (100-147) have no reference anywhere in `src` beyond their definitions. Delete them and any imports left unused. Net about -55.

### web-stores-2-21 (low, docs): comments carry review history

Lines matching a review round, RoboRev, issue or PR number, or spec section: stopRetry 30, stopDurability 25, resumeFences 17, sessionActions 17, stopCancellation 10. Examples: stopRetry above 194 ("RoboRev round-4 M2"), stopDurability above "a canceled queued row" ("Round-7 Medium"). Titles at sessionActions 1850-1933 carry spec sections. stopRetry 122-133 and stopDurability 91-102 have the same stale header and the same describe title. Keep the invariant, drop the history, as each file is touched. Net about -250.

### web-stores-2-22 (low, organization): multi-scenario tests and a split module suite

useThreadModel.test.tsx 248, 535 and 764 each run several scenarios in one test (764 runs clear, in-flight clear, delete, blocked and no storage), so the first failure hides the rest. The same module also has a separate 92-line `useThreadModel.test.ts`. Split the scenarios and merge the files. Net about +10.

## Recommended sequence

1. Dead helpers, the exact-duplicate conflict test, shared-helper adoption (20, 8 in part, 5).
2. Lifecycle harness (4).
3. Staging helpers and folds in the Stop and resume files (2, 3, 10, 12, 13, 14, 16), trimming comments in the same files (21).
4. Typed-error oracles and signal waits (7, 6, 18).
5. Tables for session and read actions, then the transcriptDisplay package dedupe (8, 9, 15, 11, 19).
6. Whole-test moves last (1, 17, 22), each with a test-inventory diff showing no lost case.

Coverage: every removal above names its survivor and mutation. No coverage gap was confirmed; the files listed as titles only would need reading before claiming there is none.

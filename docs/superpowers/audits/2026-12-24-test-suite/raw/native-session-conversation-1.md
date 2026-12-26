# native-session-conversation-1

Slice: 31 files, 36,842 lines. Nothing was executed; claims about vacuous tests come from reading the test, its fixture and the reducer.
Paths are relative to `mobile-native/src/`. `S/` is `conversation/state/`, `V/` is `conversation/services/`, `PKG/` is `appwire-client/typescript/` at the repo root.

## Inventory

Lines / tests (tests counted by grep, approximate).

| File | Lines | Tests |
|---|---|---|
| S/conversation.retainedPageTurns.test.ts | 2753 | 23 |
| V/conversation.test.ts | 2624 | 112 |
| S/conversation.rereadSnapshots.test.ts | 2610 | 46 |
| ConversationScreen.notesAndBottomBar.test.tsx | 2603 | 98 |
| ConversationScreen.sheets.test.tsx | 2110 | 61 |
| ConversationScreen.send.test.tsx | 2012 | 86 |
| ConversationScreen.readingAndRetry.test.tsx | 1910 | 57 |
| S/conversation.displayAndRebind.test.ts | 1902 | 49 |
| S/conversation.notifications.test.ts | 1704 | 54 |
| S/conversation.paging.test.ts | 1646 | 34 |
| S/conversation.mutations.test.ts | 1599 | 63 |
| ConversationScreen.sessionSwitching.test.tsx | 1547 | 56 |
| S/conversation.rereadScheduling.test.ts | 1435 | 35 |
| S/conversation.pageCaps.test.ts | 1406 | 31 |
| S/conversation.drainScheduling.test.ts | 1399 | 43 |
| dev/demoFleet.test.ts | 1269 | 106 |
| S/conversation.openProjected.test.ts | 1237 | 44 |
| S/conversationTestUtils.ts | 802 | helper |
| S/conversation.test.ts | 596 | 19 |
| S/conversation.historyServing.test.ts | 591 | 6 |
| dev/demoSessions.test.ts | 568 | 32 |
| conversationScreenHarnessTestUtils.tsx | 492 | helper |
| dev/demoSetup.test.ts | 440 | 37 |
| ConversationScreen.memoization.test.tsx | 389 | 5 |
| V/newSession.test.ts | 327 | 14 |
| ConversationScreen.recovery.test.tsx | 293 | 2 |
| S/conversationMutation.test.ts | 176 | 6 |
| dev/demoSessionActivity.test.ts | 150 | 7 |
| conversationPlatform.testkit.tsx | 109 | helper |
| conversationScreenTestUtils.tsx | 81 | helper |
| conversationControls.test.ts | 62 | 4 |

Read in full or nearly so: retainedPageTurns, conversationTestUtils, the screen harness, platform testkit and screen utils, recovery, conversationControls. Large parts: drainScheduling, displayAndRebind, rereadSnapshots, rereadScheduling, pageCaps, mutations, service conversation, sheets, memoization, demoFleet, the retry block of readingAndRetry, the opening block of send. Test names only: paging, openProjected, historyServing, sessionSwitching, newSession, demoSessions, demoSetup, demoSessionActivity, and most of notesAndBottomBar. conversationMutation was not opened.

Healthy: the shared screen harness fails on stray console output and stops runtimes; historyServing uses the real client, service and store; the "opening a session" block (send:1158-1570) uses fake timers and distinct states; "Retry's one owner" (readingAndRetry:893 on) tests real ownership with held reads. conversationControls compares reasons to each other rather than to copy.

## Findings

### 1. Live-frame tests whose frame never lands (weak-oracle, high)
`historyUpdated()` (S/conversationTestUtils.ts:165) stamps `bootGeneration: "1"`. `makeConversation` (:57), `openProjectedThreadWith` (:743), `openProjectedThread` (:757) and `openRunningTurn` (:770) default to `versioned = false`, so the model has no `history`. `applyHistoryUpdated` (PKG/reducer.ts:41) then uses `EMPTY_HISTORY`; `compareBootGeneration("", "1")` returns "replace" (PKG/bootGeneration.ts:38-44), `classifySignal` returns "invalidate" (PKG/transcriptHistory.ts:1029-1036), and the frame's items and turns are not merged.

Whole test depends on a frame that did not land:
- drainScheduling:1096 (askPending starts false and is asserted false)
- notifications:146 (status after two ignored turn frames), :369 (usage unchanged by two ignored frames), :1188 (images unchanged by an ignored frame)
- pageCaps:1205 (sparse completion keeps output; the versioned sibling right after it is real)
- rereadSnapshots:223 (the "live tail" is never there to dedupe), :1227 (the K2 copy never exists), :1508 (only `toBeUndefined()`), :2326 (the page's own attachment row is what is counted)
- rereadScheduling:653 (identity "through a later item update" that never updates)

Part of the test is empty, usually a closing "a later row-changing frame" step:
- drainScheduling:1128 (only the status-frame half is tested), notifications:809, rereadSnapshots:1154, 1386, 1761, 2079, rereadScheduling:431, 464, 688, pageCaps:701.

Candidates from the scan, not confirmed one by one: notifications:1629, rereadSnapshots:967, rereadScheduling:399.

Fix: open these stores versioned. Make `versioned` true the default and name the legacy case explicitly at the tests that mean it. Add a positive precondition (the live row exists) before each absence assertion. Any test that then fails is a finding for its own PR, not a reason to revert the flag.
Proof: make `applyThreadNotification` (S/conversation.ts:768) return the old model for `history/updated`; every listed test must fail after the fix.

### 2. Fixture rows silently dropped when `turns` and `items` are both given (weak-oracle, high)
`makeConversation` (S/conversationTestUtils.ts:89-101) destructures both and returns from the `turns` branch without looking at `items`. 24 call sites pass both: retainedPageTurns:243, 1304, 1384, 1503, 1610, 1712, 1816, 1914, 2004, 2092, 2182, 2279, 2369, 2457, 2542, 2634; notifications:491, 1190; paging:946, 980, 1006, 1037, 1172, 1201.
Six of them build 480 filler rows to fill the display window (retainedPageTurns:1308, 1388, 1507, 1614, 1716, 1820). Those rows never exist, so the retention bound is never near. Tests that claim an item "keeps its turn in the window" (1300, 2453) cannot fail on the bound.
Fix: make the parameter type disjoint, delete the dead `items`, and for the few tests about the bound seed the filler as wire turns.
Proof: mutate `boundRetainedTurns` (S/conversation.ts:1087) to drop the retained turn; the repaired bound tests must fail.

### 3. "No reread happened" asserted after a fixed number of microtasks (flaky-risk, medium)
About 200 `yieldMicrotask` lines and 91 raw `await Promise.resolve()` lines in S/ tests (mutations 70, drainScheduling 50, rereadSnapshots 44 + 31, pageCaps 24, rereadScheduling 2 + 45). The scheduler runs an effect only after two chained microtasks (S/conversation.ts:218-330), so a negative check after one tick (drainScheduling:87-190) can pass before a wrong read would start. This is reasoning from the code, not an observed failure.
Fix: one `settleRereads()` in conversationTestUtils that awaits a macrotask turn; use it before negative assertions and in place of the triples.
Proof: remove the binding check that suppresses the stale reread; drainScheduling:87 must fail.

### 4. Twelve fold tests retest the shared package through the native store (duplicate-tests, medium)
retainedPageTurns:1380, 1499, 1606, 1708, 1812, 1910, 2000, 2088, 2178, 2275, 2365, 2538 are 80-100 lines each with one skeleton: open, load one older page, check one folded item. The behavior is `mergeOlderItemPageWithFolds` (PKG/turnHistoryMerge.ts:1576), which has its own 3,677-line test. Close package tests: PKG/turnHistoryMerge.test.ts:391 (explicit empty text), 1983 (raw null), 2014 (transcript index), 2942 (equal-rank status), 3090, 3170, 3261, 3320 (alias bridging).
Fix: write a case-by-case map first. Cases with a package survivor go; cases without one become rows in a table beside the package merge. Keep the store's own bound tests here: 92, 237, 399, 992, 2624.
Proof: per case, revert the named fold rule in turnHistoryMerge.ts and see the package survivor fail.

### 5. Orphan and history comments (docs, medium)
Counts by script (comment lines / lines with review or issue labels / comment lines with no test under them): retainedPageTurns 750/70/286, rereadSnapshots 544/41/152, paging 325/23/1, displayAndRebind 323/12/10, rereadScheduling 297/16/5, drainScheduling 269/4/9, pageCaps 254/9/16, state conversation 74/7/14.
Whole blocks describe tests that are gone: retainedPageTurns:43-90, 326-397, 519-574, 791-817, 946-990, 1102-1190, 1274-1292, 1473-1488, 2747-2751; rereadSnapshots after 1227's test and after 1761's test; rereadScheduling just before "rereads for an item frame the model has no rule for"; service conversation:2158-2170; pageCaps:310-316.
Describe names carry labels ("C1:", "I1:", "Residual 1", "M1", "Task3", "(ruling 20)", "(#2988)", "(Review Focus 2)"). AGENTS.md puts history in commit messages.
Fix: delete the orphan blocks, cut live comments to the invariant, rename the describes. Comments only.

### 6. Three screen suites carry their own copy of the harness (missing-kit, medium)
sheets:50-342, memoization:23-280 and recovery:30-187 each restate 18 `vi.mock` calls plus CAPABILITIES, thread(), hubClient, mount and transcriptList. conversationPlatform.testkit.tsx (14 mocks) and conversationScreenHarnessTestUtils.tsx already provide them to notesAndBottomBar, readingAndRetry, send and sessionSwitching. memoization and recovery also miss the harness's console check and runtime stop.
Fix: adopt the platform kit first, then the harness, one file per PR. Keep local only what differs: FlatList handles, AppState and focus in sheets; render counters in memoization; outbox flush and pending client in recovery.
Also fold `failedTurn` (notesAndBottomBar:108, readingAndRetry:878) and `twoTurns` (readingAndRetry:77, memoization:209) into the harness.

### 7. Service suite clones that should be tables (duplicate-tests, medium)
V/conversation.test.ts: wire-call tests 742-995; capability gating 1200-1323 (8 tests differing in capability, method and call); pending and failed fail-closed 1675-1911 with 1524 and 1569, where `assertAllOpsFailClosed` (2186) already covers every op; malformed capabilities 2233-2372 (open and readProjection variants); stale completion 1584, same scenario as the stronger 2028.
Tests at 1914, 1952 and 2125 spy on `projectConversation` to force a throw, while 2013 gets there with a real null thread.
Fix: four tables. Keep 2028, drop 1584. Use the real malformed input for the projection-throw cases.
Proof: per table row, remove that op's capability or identity guard in V/conversation.ts and see that row fail.

### 8. Scheduler and stale-binding scenarios repeated across files (duplicate-tests, medium)
- Resync burst gives one read: rereadScheduling:159, notifications:1576, drainScheduling:248. Keep rereadScheduling:159.
- Trailing drain: drainScheduling:269, 298 (weaker, `toBeGreaterThan`), 496. Keep 269 and 496.
- Failed reread leaves the scheduler usable: 325 and 643. Keep 643.
- Stale binding after a switch: drainScheduling:87 and 169 are the same with other ids. 116 (close), 133 (reset), 148 (plain open), 433 (other service) are separate transitions; make one table.
- Deferred trailing reread: rereadSnapshots:541 (success) and 585 (failure) become one table.
Proof: remove coalescing in the drain scheduler, then the binding check, then the mutation deferral; each survivor must fail in turn.

### 9. Mutation ownership told several times (duplicate-tests, medium)
mutations.test.ts: 171 is covered by 97; 136, 181 and 350 are three views of one failure; 214 repeats the in-flight half of 97 and adds a generation check. displayAndRebind:795-1056 repeats A to B rebind for page success, page failure and each mutation, with the strong checks (same state reference, no notification) only on the success path. Draft-on-failure appears at state conversation:365, drainScheduling:989 and mutations:136.
Fix: one success test and one failure test per kind; one outcome-by-kind rebind table using the strong oracle for every row; move mutation tests from drainScheduling and rereadScheduling to mutations.
Proof: drop the draft restore, the pending clear, the error set and the binding check one at a time.

### 10. Hand-written promise holders (duplicate-helpers, low)
About 93 `new Promise((resolve) => ...)` holders in the state, service and screen tests (openProjected 16, service conversation 16, drainScheduling 9, mutations 9, displayAndRebind 7), some with `null as ...` casts. `Promise.withResolvers` is already used in this package (sessionControls.test.ts:433, notesAndBottomBar:206).
Fix: replace holders with `Promise.withResolvers`, including the local `deferred()` at readingAndRetry:894. No new helper.

### 11. A 97-line copy of the controlled reader (duplicate-helpers, low)
`makeControlledErrorRead` (drainScheduling:544-640) copies `makeControlledRead` (conversationTestUtils:576-660) for one caller at drainScheduling:1327. `withWatchdog` (rereadSnapshots:58) has one caller (:614) and duplicates the vitest timeout.
Fix: add a reject option to the shared reader; delete both.

### 12. Tests that removed or typed things are absent (dead-code, low)
drainScheduling:77 (no expandedToolKeys), 469, 480 and 486 (the same flushScheduler check twice); rereadScheduling:48 and service conversation:1633 (`typeof` lists TypeScript already enforces); notifications:1658, an identical copy of 1647 under the name of a removed field.
Fix: delete. Survivor for 1658 is 1647.

### 13. Tests of the test fixture (over-testing, low)
state conversation:36-118 tests makeConversation and FakeConversationService, with phrase matches at 53, 96 and 117. notesAndBottomBar:1659 checks a shared question fixture. `wirePageFromRows` (conversationTestUtils ~170-400) turns rows back into wire turns, with its image branches written twice.
Fix: delete the meta-tests once finding 2's type makes misuse a compile error; have new tests pass wire turns. Shrink the reverse projector as callers move.

### 14. Demo fixture over-tested (over-testing, medium)
The demo hub stays. Its tests pin mockup counts and copy: demoFleet:85, 242-260, 343-365; demoSetup:44, 55, 190, 314 by name. demoFleet:551-625 is ten near-identical limit and offset rejections with phrase matches; offline tests repeat at 103, 188, 812, 830, 837.
Fix: one rejection table asserting that it throws; one offline test; drop the count pins. Keep the tests that run answers through the real decoders and the hub-conformance tests.
demoSessions and demoSetup bodies were not read, so their share needs a read before cutting.

### 15. Copy used as an oracle (weak-oracle, low)
V/conversation.test.ts matches error text at 476, 540, 686, 826, 854, 1030, 1921, 1959, 2134, 2236, 2250, 2257, 2314, 2327, 2334, 2377, 2562, 2576. Some echo text the test itself supplied (686, 1030), which is fine. Also notifications:355, mutations:689 and 1546, demoFleet:339-624 and 1075, demoSetup:187 and 433. Screen copy: notesAndBottomBar:1344, sessionSwitching:1421, sheets:764.
Fix: assert the rejection plus its effect (no request sent, state unchanged), or the typed error.

### 16. Go source text read from a TypeScript test (weak-oracle, low)
V/conversation.test.ts:172-190 reads `types_turn.go` and checks for exact gofmt spacing. A formatting or field-order edit in Go breaks a native test without a behavior change.
Fix: check that the generated types and their drift gate cover those fields, then delete. If they do not, keep it until they do.

### 17. Topics scattered across the screen and store files (organization, medium)
notesAndBottomBar has 11 describes, including restart, retry, queue ghosts, approvals, commands, Find and document chips. Retry is split between notesAndBottomBar:540 and readingAndRetry:604 onward. send holds questions, Stop and the opening block. Four files exceed the 2,500-line guide: retainedPageTurns, service conversation, rereadSnapshots and notesAndBottomBar.
Four retry tests are one scenario with different failed items: notesAndBottomBar:540, readingAndRetry:666, 700, 735. Each sends "continue" with no images. They make one table.
Fix: after the cuts, move tests whole: retry, opening and reading position, questions and approvals, notes and queue.

## Recommended sequence

1. Findings 1 and 2, before any deletion. They decide which tests are real.
2. Finding 3 with 10 and 11.
3. Findings 4, 7, 8, 9, 12, 13, one area per PR, each with its mutation proof and a test-inventory diff.
4. Finding 5, comments only.
5. Finding 6, one screen file per PR.
6. Findings 14, 15, 16.
7. Finding 17 last, as moves only.

## Open question

`foldNotification` (S/conversation.ts:797-826) updates `activeTurnId` from a `history/updated` frame even when the reducer ignored or invalidated that frame. I did not trace whether a late frame from an old boot generation can reach it, so this is not reported as a defect. Finding 1's PR should add that case.

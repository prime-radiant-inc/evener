# Test audit: appwire-client-ts-2

Scope: 53 files, 31,452 lines, under `appwire-client/typescript` (paths below are relative to it unless rooted). Read-only audit: no suite was run, so no runtime is claimed.

## Inventory

| Area | Files (lines / tests) |
|---|---|
| Reducer | reducer 5115/167 |
| Session activity | store.frames 4361/112, store 3246/97, presentation 447/17, sessionActivity 141/11, sessionActivityTestUtils 142 (helper) |
| Mutation | pendingMessages 1882/73, pendingEntries 682/42, pendingTurns 642/30, projection 323/21, records 177/13, submission 149/6, queuedMessages 143/3, secureUUID 77/7, settledIdentities 55/4, composerMethods 31/3, dispatcher 16/1 |
| Navigation | codec 1850/58, liveAttention 989/65, backgroundDemand 857/20, merge 371/11, commitFeed 98/5, invalidation 97/7, projectionWork 87/7, immutable 44/2, hostGrouping 43/3 |
| Credentials | instances 1517/49, authStatuses 171/10 |
| Extensions | marketplaces 841/42, storeLifecycle 794/28 (run over three stores), plugins 756/35, listRevision 253/17, launchLayer 204/11, hubWriteGate 144/9 |
| Send and spawn | sendQueueGate 1399/12 (table driven), slashCompletion 463/45, sendQueueAvailability 264/17, spawnSchema 196/12, spawnPluginSelectionState 132/13, skillInput 63/5, spawnHarnessModels 28/4 |
| Other | connection/core 664/27, settingsHubGeneration 223/14, retryEligibility 185/10, searchGrouping 171/11, scopedHostRead 160/10, sessionAttention 155/4, stableDelegate 155/9, sessionFacts 103/13, sharedNotesAvailability 34/4, three `scripts/*.test.mjs` 312/18 |

How much was read: reducer, codec, liveAttention, stableDelegate, sendQueueAvailability, launchLayer and most of frames were read closely. store, pendingMessages, sendQueueGate, instances, marketplaces, plugins and storeLifecycle were sampled in large ranges. backgroundDemand, connection/core, slashCompletion and 19 of the small files had their opening ranges (or all of a short file) read. merge, projection, listRevision, settingsHubGeneration and presentation were read as test names only. authStatuses, sessionActivity, spawnPluginSelectionState, sessionFacts, commitFeed, invalidation and projectionWork were counted and not read.

## Findings

### 1. Reducer "survives" tests fold a frame the reducer rejects (high, weak-oracle)
`testHydrate()` and `hydrateThread({thread})` produce no `history`. A `history/updated` at epoch 1 is then compared with `EMPTY_HISTORY` (transcriptHistory.ts:76, epoch 0), classified as "invalidate" (transcriptHistory.ts:1036), and reducer.ts:41-51 returns with `turns` untouched. `testing/reducerTestKit.ts:61-71` says so itself. These tests assert that something survived a merge that never ran: reducer.test.ts:903, :1340, :1843, :2801, :2818, :3058, :3932, :3967, :4003, :4043. The `withActiveRetry` base at :3212 has the same problem in part. :903 also contradicts the comment at :4275-4284, which says an omitted `outputImages` now clears.
Plan: rebase on `testHydrateV6` plus `applyHistory`. Delete a case when reducer.history.test.ts already proves it. Decide the omitted-image rule with Jesse and pin whichever is chosen. Mutation: clear `pendingEscalations`/`askPending`, or drop `images`, in the merged path. The rebased test must fail; today's cannot. About -150 lines.

### 2. About 40 warning tests go through the reducer to test `foldWarningParams` (high, organization)
reducer.test.ts:1645-2460 is about 800 lines. The fold lives in warningFold.ts, and warningFold.test.ts has one test. The reducer only mints an item for a model with no `bootGeneration` (reducer.ts:706). mobile-native's transientWarnings.ts:47 is the other caller.
Plan: move the string and bounding cases to tables in warningFold.test.ts. Keep four reducer tests: append, no active turn (:1829), distinct ids (:1810), and the v6 drop (reducer.history.test.ts:1454). Delete :1956, which repeats the "number warning" row of the :1933 table. Mutation: remove each cap in warningFold.ts. About -450 lines.

### 3. Oracles that watch built-ins instead of results (medium, weak-oracle)
Spies on `JSON.stringify` (reducer.test.ts:1673, used by :2024 and :2308), `Array.from` (:2057), `String.prototype.trim` (:2367), Proxy key counts against a mirrored cap (:2219), and `RegExp.prototype.exec` matched by regex source (codec.test.ts:1631, warningFold.test.ts:4). Any equivalent rewrite breaks them.
Plan: assert bounded output and preserved content. Where the cost bound matters, keep one getter-count test for the whole fold. Mutation: remove the node budget. About -120 lines.

### 4. reducer.test.ts carries residue of the removed notifications (medium, organization)
26 pointless `...{ ... }, turnId: "turn_1"` spreads, a "start turn_1 then fold one item" preamble repeated 12 times (:669, :707, :741, :783, :864, :1399, :1439, :2463, :2518, :4114, :4167, :4231), names that cite `item/completed` and `turn/started` (absent from types.gen.ts), orphan "Deleted" comments (:3883, :4275), and a coverage-label header (:4489).
Plan: use kit `applyHistory`, add a file-local `foldItem(model, item)`, fold the image cases (:669-:900) into a table, rename by behavior, drop the orphan comments. About -250 lines.

### 5. reducer.test.ts is twice the file-size guide with no describes (medium, organization)
5,115 lines, 167 tests, at least twelve topics. After findings 1, 2 and 4, move by topic: `reducer.quotaWait.test.ts` (:3141-3880), `reducer.delegates.test.ts` (:4496-4775, :5000), `reducer.escalations.test.ts` (:2801-2970), `reducer.images.test.ts`. Prove with `scripts/ops/test-inventory.sh` that names are unchanged. Net about +60 lines of imports.

### 6. Near-copy reducer cases (medium, duplicate-tests)
:3495 and :3509 differ only in `resumesAt`. :2981, :3004 and :3027 are one failure-count table. :425, :2653, :2880, :2936, :4738, :4771 and :4823 each re-prove `notificationTargetsThread` for another method. :484 is stronger than :4747.
Plan: three tables, one row per method for the guard, delete :4747. Mutation: remove the guard from each named case in turn; its row must fail. About -170 lines.

### 7. The delegate join ladder is proven twice through its consumers and never directly (medium, duplicate-tests)
`joinDelegateState`, `activityAfter` and `revisionOf` in stableDelegate.ts are used by transcriptItems.ts and sessionActivityStore.ts. No test file names them. The revision and timestamp ordering is replayed in reducer.test.ts:4543-4726 and :5000, and in frames at :511, :529, :566, :597, :641, :973, :988, :1005, :1298, :1314, :1332, :1391, :1406, :3224. :511 is a subset of :973.
Plan: one table in stableDelegate.test.ts; keep two wiring tests per consumer (frames :973 and :988; one stale and one newer reducer case). Mutation: flip the revision comparison and the activity comparison; both must fail the table and a wiring test. Confirm each folded case against the table before removal. About -350 lines.

### 8. sessionActivityStore.frames.test.ts needs a page helper and a home for `owner()` (high, duplicate-helpers)
97 `client.on("evener/thread/delegates/list"` stubs, 42 with the same static complete-page shape; 30 copies of one hold block. `owner()` with its hooks is identical in frames :137-161 and store.test.ts:30-54. Tests at :7 and :52 sit above the imports and the environment docblock (:98).
Plan: in sessionActivityTestUtils.ts add `serveDelegates(client, rows, context?)` and `trackedOwners()`; add `heldBy(...)` locally; move the first two tests below the imports and fold them into one table over frame order; move the release tests (:166-:393) to store.test.ts and the hold tests (:3333 onward) to `sessionActivityStore.holds.test.ts`. About -600 lines.

### 9. sessionActivityStore.test.ts repeats its runtime stubs (medium, duplicate-helpers)
`runtimeClient()` (:56) takes no overrides, so `id: "wire-root"` appears 15 times, there are 24 thread/read stubs and 23 inline resync emits, and the escalation literal is repeated at :90, :247, :293, :327, :366.
Plan: `runtimeClient({thread, evener})`, `escalation(id)`, `resync(client)`. About -250 lines.

### 10. pendingMessages.test.ts states every fixture in full (medium, duplicate-helpers)
73 tests, no describes. 8 refused-promote literals (:416, :448, :496, :544, :591, :635, :1711, :1789), 10 consumed-entry lists, 16 turn item literals, 22 authoritative and current flag pairs.
Plan: local builders `refusedPromote`, `consumed`, `deliveredTurn`, `projectCurrent`; fold carried-row cases (:311, :342, :376, :673, :787, :825) and suppression cases (:416, :448, :544) into tables. All rows stay. About -450 lines.

### 11. codec.test.ts: one subset test, cloned flag tests, bare throws, a copied phrase (medium, duplicate-tests)
:1754 is contained in :954 (same fixture filter, flat accepted, depth 2 rejected). Seven boolean-flag tests (:94, :117, :127, :136, :150, :1323, :1343) have one shape. 17 bare `.toThrow()` accept any error. The phrase "navigation protocol: invalid archived list" is asserted at :1676, :1685, :1693, :1707.
Plan: delete :1754 (survivor :954), one flag table on `snapshotWithSessionField`, use `expectContentFreeRejection` for decode refusals and an error-class check for archived lists. Mutation: allow depth 2; stop type-checking one flag. About -200 lines.

### 12. sendQueueGate.test.ts spends 1,399 lines on a 208-line module (high, over-testing)
Matrix rows are nine-line objects (:87-527). PARITY_ROWS (:1340-1378) repeats BASE_MATRIX cells, with a test that the table has 18 rows (:1366). :1381-1399 repeats TRANSITIONS rows such as :948. :1306 and :1313 restate two constants.
Plan: tuple rows for the matrices; delete the parity block, its count test, the unreachable-pair block and the constant tests. Survivors: BASE_MATRIX, TRANSITIONS, and :1320 for policy difference. Mutation: set `sendRequiresCapability` true in the browser policy; make restartRequired fall through to recovery. About -900 lines.

### 13. The web credentials suite re-tests this package's store (high, duplicate-tests, cross-cutting)
`credentialsStore` is `createCredentialInstancesStore({ ownClientId })` (cmd/evener-hub/frontend/src/stores/credentials.ts:45), yet its test file is 3,115 lines beside instances.test.ts's 1,517. Read as pairs: web :139 and :201 are covered together by instances :334; web :2086 matches the first half of instances :1007. Other web tests of merge and echo rules (:380-:1169, :2189-:2615) exercise core code with no web logic.
Plan: move the core-only cases to the package (`instances.refresh.test.ts`, `instances.echo.test.ts`), delete the proven pairs, keep hooks, host partitions and connection wiring in the web file. Mutation: disable the stale gate; disable echo matching. About -250 lines, with more moved.

### 14. Extension stores repeat cases that belong in the lifecycle contract (medium, duplicate-tests)
storeLifecycle.test.ts already runs one contract over all three stores. Still written per store: late list after newer write (marketplaces :603, plugins :289, launchLayer :109), write clears loading flag (marketplaces :390, plugins :652), friendly error form (marketplaces :207, plugins :76, launchLayer end of file), success clears error (plugins :88, launchLayer :65), debounce after notification (marketplaces :775, plugins :721, launchLayer :171), isolation. Within marketplaces, :390 and :603 are the same sequence.
Plan: add `error(state)` and a populated response to `LifecycleCase`, write each once, delete the copies. Keep browse-cache, pluginRevision and launch-payload assertions per store. Mutation: remove the revision check in one store; its contract run must fail. About -230 lines.

### 15. Copy used as an oracle (medium, weak-oracle)
liveAttention.test.ts:165-175 (state words), :715-717 (chip text), :874, :891, :938, :960 (task line). submission.test.ts:33 (error phrase). hubWriteGate.test.ts "its message is HUB_WRITE_BUSY" and instances.test.ts:334 (compare to an imported constant). stableDelegate.test.ts wait text.
Plan: assert the class, predicate, selected task or counts. Leave the `[image]` placeholder tests alone: that grammar is parsed. About -40 lines.

### 16. Pure-logic files run in jsdom (low, slow)
vite.config.ts:233 defaults to jsdom. 56 of the package's 172 `*.test.ts` files have no node docblock, 22 of them in this slice, plus three `scripts/*.test.mjs`. A search for DOM globals across the package's tests found only comments and the word "window" in prose.
Plan: add the existing `// @vitest-environment node` docblock. Measure before and after; no saving is claimed. +25 lines or so.

### 17. Small suites with one test per row, or no subject (low, over-testing)
slashCompletion.test.ts:22-75 has 13 single-row `parseSlashToken` tests. sendQueueAvailability.test.ts has 17 single-row tests with repeats. skillInput.test.ts:23-40 checks that `JSON.stringify` serializes a literal and calls no package code. queuedMessages.test.ts:28 packs a whole matrix into one test.
Plan: tables; delete the two skillInput serialization tests, since no package behavior is at risk. About -190 lines.

### 18. Comments carry review rounds, issue numbers and deleted plan sections (low, docs)
reducer (9 kata, 2 RoboRev, 6 issue numbers), pendingMessages (5 review rounds), sendQueueGate (16 section or task references), liveAttention, codec, spawnSchema describe names ("floor §1.11"). AGENTS.md puts these in commit messages.
Plan: keep the invariant, drop the reference, inside whichever change touches the file. About -60 lines.

### 19. A failed relay attach is dropped by v6 clients (medium, product-defect)
cmd/evener-hub/app_rpc.go:1853 sends `NotifyWarning` ("Live updates unavailable") when live updates cannot attach after thread/start. It is the only non-test sender. reducer.ts:706 discards it for any model with a `bootGeneration`, and the comment above says it "needs a v6 home". The web frontend has no other handler for the method. mobile-native conversation.ts:2853-2857 shows a transient notice only when no active turn holds it, so with an active turn it is lost there too. This was traced in code, not reproduced. reducer.history.test.ts:1454 pins the drop.
Plan: Jesse picks the home (overlay notice or response field). Then a hub test and one client test. About +60 lines.

### 20. Test-only seams (low, dead-code)
instances.test.ts:455 tests `resetForTests` itself. `settleForTests` (sessionActivityStore.ts:471) is a production method called 12 times by the two store suites.
Plan: delete the `resetForTests` test; `listingEstablished` at :638 still uses it. Leave `settleForTests` unless finding 8 makes `activityState` enough. About -10 lines.

## Recommended sequence

1. Finding 1, because those tests give false confidence now. Take finding 19 to Jesse alongside it.
2. Findings 12 and 11: self-contained deletions with clear survivors.
3. Findings 2, 3, 4, 6, then the split in 5.
4. Findings 7 and 8 together, then 9.
5. Findings 10, 14, 15, 17, with 18 applied in each touched file.
6. Finding 13, coordinated with the web store slice.
7. Findings 16 and 20.

Every removal gets its named survivor and seeded mutation run in the PR. Estimated net: about -4,500 lines, mostly fixture and duplicate text.

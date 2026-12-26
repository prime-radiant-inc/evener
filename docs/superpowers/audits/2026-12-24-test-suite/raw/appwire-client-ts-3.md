# Audit: appwire-client-ts-3

76 files, 31,214 lines. Paths are relative to `appwire-client/typescript/` unless they start with `cmd/` or `mobile-native/`. Nothing was run: no tests, no coverage, no timing. Every net-line figure is an estimate.

## Coverage of this audit

- Read nearly in full: steeringNotifications.test, threadSubscription.test, revalidator.test, toolSummaries.test, testing/fakeClient(.test), testing/navigation, testing/reducerTestKit, testing/goConstants(.test), most wire-fixture kits.
- Read in large part: transcriptHistory.test (860-2440, 2589-2860), turnHistoryMerge.test (1-1660, 2595-3677), state/navigation/store.test (1-700, 1454-2530), transcriptProjector.test (73-700), transcriptDisplayStore.test (1-420), mutationOutboxStorageConformance (1-330).
- Opened in part: watchRows, warnings, taskPanelState, warningFold, surrogates, wireLimits.
- Test names only: the rest of the files above, transcriptProjector.incremental, transcriptDisplayConfig, queuedMessageStorageConformance, navigation/selectors.
- Not opened: toolEvidence, toolCallText, threadModelFromCache, transcriptAuthorship, submitRouting, taskListData, textareaMarkers, transcriptCachePlanners, testing/tokenFlood, and most of the small files under 170 lines.

## Inventory

| File | Lines | State |
|---|---|---|
| transcriptHistory.test.ts | 3923 | no describe blocks, repeated frames and turn literals |
| turnHistoryMerge.test.ts | 3677 | no describe blocks, hand-written pages |
| state/navigation/store.test.ts | 3446 | no describe blocks, sound assertions, spin-based flush |
| transcriptDisplayStore.test.ts | 2455 | close to the size guide, copied fallback setup |
| steeringNotifications.test.ts | 2165 | most redundant file in the slice, title strings as oracle |
| transcriptProjector.test.ts | 1338 | two parallel describe blocks |
| toolSummaries.test.ts | 1246 | well tabled, whole sentences as oracle |
| threadSubscription.test.ts | 1199 | good gating, repeated literals |
| state/navigation/revalidator.test.ts | 870 | counted microtask loops |
| testing/fakeClient.test.ts | 684 | tests a test double |
| transcriptProjector.incremental.test.ts | 656 | names only |
| testing/ conformance suites | 1243 | one contract, two hosts; optional-hook skips |
| other 64 files | about 8,300 | mostly small and focused |

Kits (importing files, repo-wide): fakeClient 297, deferred 94, notifications 75, navigation 61, macrotask 16, fakeSocket 14, reducerTestKit 8.

## Findings

### 1. The quota-wait tests spell out the same retry frame 16 times (medium, missing-kit, about -300)

- `transcriptHistory.test.ts:1170-2355` writes a roughly 20-line `evener/thread/modelRetry` frame 16 times. The start+wake pair recurs at 1343, 1406, 1880, 1944 and 2034; the comment at 2034 says it was copied.
- `reducer.test.ts:3373` already has the builder, `quotaRetry(overrides)`, but it is local. `reducer.test.ts:3295`, `3334` and `3648`, and `currentTranscript.test.ts:2254` and `2304`, spell the frame out too.
- Fix: move `quotaRetry` to `testing/reducerTestKit.ts` (adding `ref`/`threadId` overrides for currentTranscript), use it in the three files, then fold the post-wake output tests at 2124-2350 into a table of read items against chip kept or retired. Keep both entry points, `applyReadResponse` and `applyReadModel`.
- Proof: drop the runtime-change guard; the boot-restart rows must fail. Treat a daemonless read as a runtime change; the saved-index and live-read-empty rows must fail.

### 2. One hydrated field per test, one full turn literal per test (medium, duplicate-tests, about -250)

- `transcriptHistory.test.ts:950, 974, 999, 1032, 1061, 1089, 1122, 1149, 2355, 2379, 2410`, and thread-level fields at `2589-2860`, repeat the `hydrateThread` call and a turn literal to check one carried field. 2834-2860 spell the withdrawn-directory reads out for both artifactsDir and scratchDir.
- Fix: one table of (field, wire item, expected) and one of (thread field, wire value, expected, value when absent). Every row keeps its own literal expected value.
- Proof: drop each mapped field in turn; the matching row must fail.

### 3. turnHistoryMerge.test ignores the turn builders it already has (medium, missing-kit, about -600)

- 14 repeated `hydrateThread({ thread, olderCursor })` setups and 55 `itemsView` literals. `fragmentTurn`/`positionedFragmentTurn` exist in reducerTestKit and `toolWireTurn`/`toolModelTurn` at lines 19 and 37, yet 2616-3677 writes turns by hand.
- Table candidates: images 3483/3533/3583; identity 2988/3036; conflicting keys 3090/3170/3261/3320; traversal order 892/910/936; call routing 531/557/581; precedence 767/812.
- Not duplicates: 148 against 996 and 197 against 1027. The second of each pair pins `olderCoverage`.
- Proof: reverse one precedence rule per family; the named row must fail.

### 4. steeringNotifications.test repeats scenarios (medium, duplicate-tests, about -600)

| Remove or fold | Survivor |
|---|---|
| 867 repeat timer | 519, same block with more assertions |
| 763 delegate JSON envelope | 717 (keep the shell negative at 749) |
| 357 completed with exit 1 | matrix row at 378 |
| 919 | 809, same block; carry its prose assertion |
| 695 excerpt decoded once | 668 |
| 706 | 970, both pin decode-once |
| 1079, 1250, 1088, 1259 | one self-source table with 1097 and 1268 |
| 1683, 1741, 1778 | one "plain JSON stays whole" table |
| 1513, 1534, 1557, 1578, 1758 | one schema-shape table |
| 1490, 1601, 1719 | one "unwraps" table |
| 858, 867, 875, 883, 931, 939 | one timer table |

`escapeNoteLikeProducer` (1137) only calls `escapeLikeProducer` (664). Proof: remove the entity decode, decode twice, and drop the exit-code check; 668, 970 and 378 must fail in turn.

### 5. Titles and sentences are the oracle (medium, weak-oracle, about -100)

- `steeringNotifications.test.ts` has 25 `.title).toBe(` and 19 `title: "..."` assertions, though the parsed object has `type`, `tone`, `outcome`, `reason`, `reminder` and `exitCode`.
- `toolSummaries.test.ts` asserts whole sentences in every table, including the running-step table and the housekeeping table, though `toolStepWords` returns `{verb, target, after, detail}`. `taskPanelState.test.ts` checks `failure.sentence` for "Couldn't load tasks".
- This conflicts with "Copy Is Not a Test Oracle" in `docs/developing-evener/testing.md`.
- Fix: assert structured fields. Where only the words tell two outcomes apart (cleared or updated a note, watch ended or fired), decide first whether a structured field is missing. Do not drop those checks.

### 6. Counted microtask loops stand in for settling (medium, flaky-risk, about -40)

- `state/navigation/revalidator.test.ts` has 24 loops of 3 to 7 `await Promise.resolve()` (23, 57, 315, 368, 395 ... 867). `state/navigation/store.test.ts:70` spins 64 times and has 83 call sites; `cmd/evener-hub/frontend/src/stores/navigation/store.test.ts:22` copies it.
- "No further request" assertions after a loop (832-870) pass if the loop ends too early. An added await in the revalidator can also break the positive ones.
- Fix: `nextMacrotask()` from `testing/macrotask.ts`, which drains every microtask. The navigation tests use no fake timers.
- Proof: make the revalidator issue one extra delayed-by-ten-microtasks read; the negative checks must fail.

### 7. Three files exceed the 2,500-line guide with no describe blocks (medium, organization, 0)

- transcriptHistory 3923, turnHistoryMerge 3677, navigation/store 3446. Do the folds first, then move tests whole:
  - transcriptHistory: page ordering and omission (78-545), hydrate mapping, quota wait, outline delta (from 2876).
  - turnHistoryMerge: `mergeOlderItemPage` against `mergeTurnHistory`.
  - store: boot and reads, reconnect and generation, shutdown convergence (2218-2470), expansion and persistence (3301-3439).
- Orphaned comments from an earlier split: `turnHistoryMerge.test.ts:96-101`, and the cut-off sentence before `transcriptHistory.test.ts:1089`.

### 8. threadSubscription.test repeats its fixture (medium, missing-kit, about -300)

- 18 `wire-root` thread literals, 15 inline status frames, and an escalation builder copied at 202, 259, 328 and 477.
- Fix: file-local `rootThread`, `statusFrame`, `resync`, `escalation`. Fold 303 into 413, 171 into 446 (keep the null-metadata check), 1177 into 840 (keep its third `ensure`).
- Proof: let a snapshot override an authoritative false; 413 must fail. Drop the late-subscribe fence; 840 must fail.

### 9. transcriptProjector.test runs the same four tests twice (medium, duplicate-tests, about -150)

- `transcriptProjector.test.ts:390/602, 449/610, 456/617, 478/661`. Use `describe.each` over the two notice factories. 334, 404 and the coded half of 419 become rows; malformed-error and uncoded cases stay. 74 folds into 134 once `failed: false` and `sourceItemId` move there.
- Proof: exempt tool-repair notices from the grouping rule; only that table's rows fail.

### 10. Tests of the fake client (medium, over-testing, about -400)

- `testing/fakeClient.test.ts` (684 lines) has test-only code as its subject, which testing.md lists as a deletion candidate.
- Delete the name guards and their error-text regexes (139-238), ready handoff (240), gate contract (367-410) and listener counts (415-460).
- Keep resume ordering (270-365), close lifecycle (534-650) and the requestGeneration echo (654-684). They pin fidelity to AppwireClient, and 297 files depend on it. Keep `testing/goConstants.test.ts` too: a parser that stopped throwing would hide drift.
- Proof: remove an unscripted-method throw; name a consumer test that fails before deleting 139-238.

### 11. Selector tests and a contained reconnect test in navigation/store.test (low, duplicate-tests, about -185)

- 347, 434, 461, 487 and 547 test selectors only, each with a full ResourceState literal. Move them to `state/navigation/selectors.test.ts` with one `resourceState(overrides)` builder.
- The local `deferred` at 73 duplicates `testing/deferred.ts`.
- 1780 (higher-sequence reconnect, manifest and section) is contained in 2085 (manifest, section and location). Proof: skip section revalidation on reconnect; 2085 must fail.

### 12. Contained tests in revalidator.test (low, duplicate-tests, about -75)

- 195 only tests a fixture: delete. 300 is contained in 500: move its call count. 376 is contained in 605: move the immediate targetRevision and loading checks. 45 is covered by 483/548: move `aborted === false`.
- 776 and 832 were read on both sides and are different: 776 covers repeated failures, 832 covers coalescing while loading. Keep both.
- Proof: accept an old response after reset; 500 must fail.

### 13. Older-hub fallback setup copied three times (low, duplicate-tests, about -75)

- `transcriptDisplayStore.test.ts:89, 142, 180` share a 14-line patch handler. Make a three-row table and keep 216 separate. The "checkpointed draft editor" describe (1495-2427) can move whole to its own file.
- Proof: drop the fallback for saveDraft; its row must fail.

### 14. Conformance tests can pass without asserting (low, weak-oracle, about -5)

- `testing/mutationOutboxStorageConformance.ts:324, 340, 401` return early when a host omits an optional hook (40, 47). Both hosts supply both hooks: `cmd/evener-hub/frontend` mutationOutboxIndexedDB.conformance.test.ts:41, 65 and mobile-native mutationOutboxStorage.conformance.test.ts:36, 45.
- Fix: make the hooks required and delete the early returns. The type checker then enforces it.

### 15. 21 pure-logic test files run under jsdom (low, slow, +21)

- `cmd/evener-hub/frontend/vite.config.ts:233` defaults to jsdom, and these files lack the `// @vitest-environment node` line their siblings have. They include transcriptHistory, turnHistoryMerge, transcriptProjector, navigation/store, navigation/revalidator and transcriptDisplayStore.
- A search of the 21 files and the main modules found no DOM use. The gain was not measured, and vmThreads already loads jsdom once per worker, so measure before spending a PR on it.

### 16. warningFold.test pins the regex implementation (low, weak-oracle, about -15)

- `warningFold.test.ts:4-24` replaces `RegExp.prototype.exec` and counts calls whose source is `\S`. Rewriting the check with `trim()` breaks the test without changing behavior. It is the file's only test.
- Fix: keep the folded-value assertion and add blank-string rows; drop the spy. Proof: keep blank titles; the blank row must fail.

### 17. Absence test and history labels (low, dead-code, about -10)

- `steeringNotifications.test.ts:94` checks that two removed exports stay removed: delete it.
- Review labels remain in names and comments: `steeringNotifications.test.ts:953, 970, 1048, 1063, 1111, 1141, 1154, 1178, 1208, 1223, 1233` ("M1", "51bb12b MEDIUM") and threadSubscription.test ("round-21 medium 1"). The code conventions forbid them. Reword in the same PRs as the folds.

### 18. The package has no coverage number of its own (low, coverage-tracking, about +15)

- `scripts/coverage/coverage-floor.sh:187-214` prints one `web` row from the summary total, which mixes the package with the frontend. A drop in the shared client can be hidden by frontend gains.
- `cmd/evener-hub/frontend/scripts/package-coverage.mjs` already reads coverage-summary.json and asserts every compiled module is present. Have it also print the package's covered and total lines. This is reporting only: no new floor, no new gate.

## Healthy

- Wire-fixture kits read recordings made by the daemon, which Go tests re-verify.
- The conformance suites run one contract against both the web and phone hosts.
- The web navigation store test keeps only its adapter's differences.
- threadSubscription.test gates on entered/deferred promises and has no sleeps.
- wireLimits.test and warnings.test compare client constants with the Go source.

No product defect was found.

## Recommended sequence

1. Straight removals: 12, 14, 16, 17, and test 1780 from 11.
2. Builders and tables, one PR per file: 1 and 2 together, then 3, 4, 8, 9, 13.
3. Structured-field assertions (5), after 4 so rows are edited once.
4. Microtask waits (6).
5. Fake client trim (10).
6. Whole-test file moves (7 and the rest of 11), once the folds have settled the sizes.
7. Coverage line (18); node environment (15) if a measurement supports it.

# native-rest-1: mobile-native Board, alerts, connection, settings and demo-hub tests

103 files, 33,026 lines. Read-only audit; no test, build or timing was run, so runtime effects are not claimed. Line estimates are estimates. Paths are relative to `mobile-native/src/` unless they start with `mobile-native/` or `scripts/`.

## Health

The slice is healthy in substance: most suites drive real stores and controllers over a fake hub, use fake timers, and share `renderNative.testkit.tsx` and `markerTestUtils.ts`. The drag is repetition. Three BoardScreen suites (5,914 lines) copy their mount steps and fixtures although a 707-line harness exists, `connectionDisplay.test.ts` has grown one long test per review round, and `demo-hub.test.ts` (2,101 lines) hand-rolls a setup it already has a helper for. No product defect was found.

## Coverage of this audit

- Read in full: BoardScreen, BoardScreen.projects, BoardScreen.rowActions, boardScreenHarnessTestUtils, boardScreenTestUtils, connectionDisplay, KeybindingPreferencesScreen.render, navigationHubTestUtils, MutationRecoveryPanel, MarketplaceBrowser.removal, MarkdownResponse, HubSettingsScreen (reconnect, details, mcp), SwipeRow, boardSearch, calmCopy, holdingModal, allowFontScaling, App.android, test_prepare.py.
- Read in part: demo-hub (1-1770), boardData (1-765), TimelineItem (1-560), NativePreferencesProvider (1-330), ProviderSignInSheet (1-200), SearchResults, and the first 75 to 110 lines of BoardRow, RowMenu, PinnedSections, BoardNotices, ProjectTreeRow, alertCenter, hubSeen, approvals, boardReplay, creationDraftRepository, sessionSeen, activityPoll, boardStops, AlertsProvider, AlertBanner, LaunchFieldEditor, LaunchSettingsScreen, TasksSheet, QueueSheet, credentialStore.render, Toast, ensure-model.
- Titles only: projectTree, ProjectsScreen, MermaidDiagram, archivedPages, composerCommand, connection, ProviderEditor, connectionStatus, alertEvents.
- Counted by script, body not opened: the remaining small files.

## Inventory (largest)

| Lines | File |
|---|---|
| 2101 | demo-hub.test.ts |
| 2095 | board/BoardScreen.test.tsx |
| 2037 | board/BoardScreen.projects.test.tsx |
| 1782 | board/BoardScreen.rowActions.test.tsx |
| 1329 | TimelineItem.test.tsx |
| 1072 | connectionDisplay.test.ts |
| 1019 | board/boardData.test.ts |
| 830 | NativePreferencesProvider.test.tsx |
| 707 | board/boardScreenHarnessTestUtils.tsx |
| 696 | alerts/alertCenter.test.ts |
| 691 | MarkdownResponse.test.tsx |
| 598 | board/BoardRow.test.tsx |
| 582 | MutationRecoveryPanel.test.tsx |
| 549 | MarketplaceBrowser.removal.test.tsx |

## Findings

### native-rest-1-1 (high): Board mount steps are copied through three suites
`hubId()`, `adoptedAnHourAgo(id)`, `connect(id, hub(...).client, "ready")`, `mount(navigation())` open nearly every test (hubId appears 73, 57 and 17 times in BoardScreen, projects and rowActions). Examples: BoardScreen.test.tsx:791, 809, 825; BoardScreen.projects.test.tsx:548, 562, 578. rowActions already has the better shape in local helpers: `mountSwipeFleet` (192), `mountAskingFleet` (1075), `mountOnGlass` (1578).
Plan: add one `mountBoard(shape, options)` to boardScreenHarnessTestUtils returning `{ id, tree, nav, fake }`; move ordinary callers; leave first-run tests that must not adopt an epoch explicit. About -270 lines.

### native-rest-1-2 (medium): 156 tests end with an unmount the kit already does
`render()` registers `unmountMountedTrees` through onTestFinished (renderNative.testkit.tsx:745-751) and the Board harness also unmounts in afterEach (boardScreenHarnessTestUtils.tsx:209).

| File | Trailing unmounts |
|---|---|
| board/BoardScreen.test.tsx | 68 |
| board/BoardScreen.projects.test.tsx | 58 |
| KeybindingPreferencesScreen.render.test.tsx | 12 |
| board/BoardScreen.rowActions.test.tsx | 8 |
| TimelineItem.test.tsx | 4 |
| LaunchFieldEditor.test.tsx | 4 |
| HubSettingsScreen.details.test.tsx | 2 |

Delete the trailing line. Keep unmounts followed by an assertion, and check the first-read retry test (BoardScreen.test.tsx:1635), where unmounting is the behavior. -156 lines.

### native-rest-1-3 (medium): fixtures and helpers are redeclared across the Board suites
- `hubUnseen`, `hubSeen`, `pinnedUnseen`: BoardScreen.test.tsx:1074-1088 and projects:87-101.
- `heldIn`: projects:78, rowActions:94.
- `headerOptions`: BoardScreen.test.tsx:97, rowActions:111.
- `liveReads`: BoardScreen.test.tsx:1602, rowActions:113.
- `laptopSource`, `parkSource`, `catalogCounts`, `localWork`: projects:606-621, rowActions:117-127.
- `revealFromSearch`: projects:915, rowActions:130.
- Held requests: `fake.client.request = ((method...` at projects:1561, 1615 and rowActions:379, 613, 654, while `hangFirst` sits at rowActions:412.

Move each to the existing harness or boardScreenTestUtils. Lift `hangFirst` where its semantics match; two sites may need to stay if they alter replies. About -130 lines.

### native-rest-1-4 (medium): BoardScreen suites are not split by topic
BoardScreen.test.tsx is 2,095 lines of top-level tests covering categories, search, seen dots, connection, paging and retry. BoardScreen.projects.test.tsx also holds activity and notice tests (548-602 for notices). rowActions also holds stop-list, Continue reading and glass tests (1578 onward). After findings 1 to 3 land, move whole tests into search, seen, activity, notices, reads, and continue-reading files; prove with `scripts/ops/test-inventory.sh`. Net 0.

### native-rest-1-5 (medium): three "through another hub's client" tests are clones
rowActions:942 (stop), 965 (shutdown), 990 (rename) share the same two-hub setup and differ in the action and the empty call list. Fold into `it.each` with a `mountThenSwitchHub` helper, which 911 (open session) can also use. Mutation: remove the active-hub check from each action in turn; the matching row must fail. About -50 lines.

### native-rest-1-6 (medium): screen tests repeat behavior owned by the controller
- BoardScreen.test.tsx:809 (live session listed once) is owned by boardSearch.test.ts "lists a live session once, when the past index has it too".
- BoardScreen.test.tsx:791 (Live scope) is owned by boardSearch.test.ts "lists only live results in Live", SearchResults.test.tsx:98 and :111; the screen's scope wiring stays covered by "holds a scope picked before you type" at BoardScreen.test.tsx:823.
- projects:578 (hub without notices) is owned by boardData.test.ts:702.

Keep projects:591: it alone advances 60 seconds and proves a failed notice read does not retry the Board. Mutations: drop the dedupe in `sessionResults`; drop its Live filter; treat method-not-found as an error in the controller. About -45 lines.

### native-rest-1-7 (high): connectionDisplay.test.ts has one test per review round
1,072 lines for small hooks. About 20 tests share `let hubId/client/state; renderHook; mutate; rerender; expect`.
- 45 is contained in 55.
- 422 is contained in 458 apart from a stale-callback assertion covered by 137 and 155.
- 266 and 324 run the same Suspense abandonment; 324 adds callback identity. Merge them.
- 155 and 207 duplicate a commit-window owner; 530, 816 and 854 duplicate a landing-render probe.

Plan: named rows of steps for `useConnectionDisplay` and `useRenderClient`, one shared abandonment owner, one landing probe. Every distinct step sequence stays as a row. About -480 lines. Mutations: remove the everReady reset on hub change, the pairing-serves-hub gate, the trusted check, and the generation bump; each must fail a named row.

### native-rest-1-8 (low): review-round history in test comments
25 matching lines in connectionDisplay.test.ts (for example the "Round 32's High" comment above 530) and one in KeybindingPreferencesScreen.render.test.tsx. AGENTS.md puts review rounds in commit messages. Rewrite as invariants. The same pattern is much larger outside this slice: `conversation/state/conversation.*.test.ts` has 124 matching lines. Net about -15 here.

### native-rest-1-9 (high): demo-hub.test.ts repeats connect and close by hand
37 copies of the `createHubClient(... new WebSocket(url) ...)` expression and 40 `createDemoHub(` calls. `withFleetHub` (63), `withHub` (1131) and `withSession` (1147) already do this but are scoped to their own describes; see the hand-written form at 913 and 931. Hoist one `withDemoHub` and `withSession` to file scope and move ordinary callers. About -270 lines. The demo hub fixture stays, per the ruling. The `src/dev/*.test.ts` suites test the same fixture's data builders; possible overlap with this file was not compared, so no assertion is proposed for removal.

### native-rest-1-10 (medium): real 300 ms sleep in a demo-hub test
demo-hub.test.ts:921 waits 300 ms of real time for a 200 ms hold. On a loaded host the timer may not have fired before the assertion, and the test then passes without exercising the late reply. The next test (931) fakes only `setTimeout`/`clearTimeout` and keeps socket I/O real. Use the same, after confirming the hub has received the request. Net 0.

### native-rest-1-11 (medium): MutationRecoveryPanel has subsumed tests
- 155 is contained in 146 (same input, same `actions` assertion).
- 205 and 319 are together contained in 359 (message shown, Retry pressed).
- 408 is contained in 245 (acquisition fails, retry clears it, one row).
- 299 is covered by 433, which ends with a successful discard clearing the error.
- The `renderHook(() => useRecoveryPanel({...}))` block is written out in every hook test; add a local `mountPanel(runtime)`.

Survivors: 146, 359, 245, 433. Mutations: drop `restore` from an eligible record; render the failure without its message; do not clear the error on retry; do not clear it on a successful discard. About -120 lines.

### native-rest-1-12 (medium): MarketplaceBrowser.removal repeats open, remove and confirm
The row press, Remove press and alert confirm sequence is written out at 308, 368, 443 and 509 although `removalUnderTest` (above 216) contains it; 308 and 368 write the confirm step twice. Extract `openAcme(tree)` and `pressRemove(tree)` returning the confirm press, and use them inside `removalUnderTest`. All eight tests stay: each has a different outcome. About -110 lines.

### native-rest-1-13 (medium): HubSettingsScreen suites repeat setup across three files
`HubSettingsScreen.reconnect.test.tsx` (424 lines, 13 tests) writes the overview handler, connect, render, settle and `tree.update` in each test. `details` and `mcp` redeclare the same mocks and props. Add file-local `overviewHub(version)` and `mountSettings()`/`reconnectAs()` helpers in the reconnect file, and move the two mcp tests into `details`, which already has the same mocks. All recovery cases stay: each covers a different focus and client-replacement sequence. About -130 lines.

### native-rest-1-14 (medium, cross-cutting): suites re-mock what vitestSetup already supplies
`vitestSetup.ts:70-78` supplies reanimated and safe-area-context with zero insets. These re-mock safe-area with the same values or a subset: TimelineItem:29, MarketplaceBrowser.removal:32, ProviderSignInSheet:23, ProjectsScreen:39, KeybindingPreferencesScreen.render:42, MermaidDiagram:21, HubSettingsScreen.reconnect:31, .details:11, .mcp:19, LaunchFieldEditor:16, LaunchSettingsScreen:25, SessionMenu:18, PinSectionsScreen:20, TranscriptImages:10. The Board harness re-mocks reanimated at :91, as does App.android.test.tsx. Delete them. Keep real overrides (board harness:140, MarkdownResponse, AlertBannerHost, ComposeButton, App.android's provider).
Follow-up across the package: 24 files mock gesture-handler, 15 the swipeable and 23 enriched-markdown; defaults in vitestSetup would remove most. About -65 lines in this slice.

### native-rest-1-15 (low, cross-cutting): style and tree query helpers are copied
`flatten`: BoardRow:68, SearchResults:53, RowMenu:45, PinnedSections:62, BoardNotices:39, inline at BoardScreen.test:242 and 600; outside the slice DuoSplit:166, Grouped:799, SessionInfoSheet:180, design/contrast.testkit:22. `textWith`/`textNode`: BoardRow, SearchResults, BoardNotices, RowMenu. `symbols`: BoardRow, RowMenu, ProjectTreeRow. `texts`: ProjectTreeRow, although boardScreenTestUtils exports one. Add `styleOf` and `symbols` to renderNative.testkit and delete the copies. About -45 lines.

### native-rest-1-16 (low): session row builders are copied
`NavigationSessionSummary` builders with the same nine default fields: BoardRow:29, RowMenu:25, hubSeen:14, rowActions.test:21, AlertBanner:54, alertEvents:8, plus `session` in the Board harness and navigationHubTestUtils. Export one plain `sessionRow(over)` from navigationHubTestUtils and let each suite pass its own overrides. About -50 lines.

### native-rest-1-17 (medium): boardData.test.ts repeats controller setup
56 `createBoardController()` calls and 49 `setClient(hub.client)`, almost always as the same three lines (642, 654, 664, 679, 694, 702). Add a file-local `openBoard()` returning `{ hub, board }`; tests that pause or check state before connecting stay explicit (643, 742). boardSearch.test.ts has the same shape in 13 controller tests: `searching(query)` there. About -130 lines.

### native-rest-1-18 (medium): preference suites carry two near-identical client fakes
`clientFixture` at NativePreferencesProvider.test.tsx:43 and KeybindingPreferencesScreen.render.test.tsx:83, plus `draftKey`, `writeDraft` and the throwing kv storage. Only two callers exist (`git grep "function clientFixture"`), so a shared kit misses the three-caller bar. Check first whether both can use the existing `FakeClient`; if so delete both fakes. Independently, fold NativePreferencesProvider's two unreadable-draft tests ("{not json" and stored null, from 165) into `it.each`, and give the Keybinding suite a local `mountReady()`. About -90 lines.

### native-rest-1-19 (medium): design values and copy are used as oracles
- Hex literals: TimelineItem:58, 61, 87, 93, 487; MarkdownResponse:70, 75, 80, 90, 104, 111, 114. Other suites here use `paletteFor`. A palette tweak fails these without a behavior change.
- Hub error copy: demo-hub.test.ts:1656, 1706, 1730, 1738, 1749, 2008; creationDraftRepository.test.ts "Invalid saved creation draft."; credentialStore.render.test.tsx `/no client connected/`.
- Screen copy: projects:1814 `COULDNT_LOAD`; BoardScreen.test.tsx:336 `EMPTY_CATEGORY`; PinnedSections `HINT`; notice strings at projects:556.

Compare against the token for roles, use error codes or a bare rejection plus a state assertion, and use markers (`markers(tree, ...)`) for screen states. Labels used only to find a control are fine. Net about -20.

### native-rest-1-20 (low): MarkdownResponse.test.tsx holds a ConversationScreen test
The test "navigates Reader from actual owning ConversationScreen..." mounts the whole screen, and most of the file's roughly 130 lines of mocks and thread fixtures serve it alone. Move it, with its mocks, to a `ConversationScreen.*` suite that already has them. About -110 lines, since those mocks exist there; confirm the harness overlap before moving.

### native-rest-1-21 (low): source-scanning tests each carry a file walker
calmCopy.test.ts:20, alerts/holdingModal.test.ts:11 and allowFontScaling.test.ts:15 each define a recursive walker; haptics.test.ts:50 and projectedRows.reachability.test.ts:47 scan too. One `productionFiles(dir, skip)` helper covers the first three. About -15 lines. The rules themselves are useful and stay.

### native-rest-1-22 (low): test_prepare.py runs in no gate
`mobile-native/modules/evener-voice/tools/wake-word/test_prepare.py` is named only by its README. No Makefile, workflow, script or package.json entry matches it. It needs numpy, onnx and onnxruntime. Either state in the README that it is a manual trainer check, or run it where those dependencies exist. Recommend the README line. `ensure-model.test.mjs` is a vitest file under the default include, so it does run. Net +2.

### native-rest-1-23 (low): SwipeRow mirrors cases by direction
SwipeRow.test.tsx: the destructive describe repeats the short-flick and came-back-short tests of the leading action with signs flipped, and its tracker test repeats the `simultaneousWith` assertion of "tracks the finger". Use a two-row table (leading right, destructive left) for full swipe, flick, back-short and edge band. Mutation: decide by velocity, or by furthest drag, in each direction. About -40 lines.

### native-rest-1-24 (low): Platform.OS is reassigned by hand
BoardScreen.test.tsx:269 and 511, projects:1887, rowActions:785, TimelineItem:270 and 291 set `Platform.OS` with their own restore; three more sites are outside the slice. A `withPlatform(os, run)` in renderNative.testkit removes the casts and guarantees restore. About -15 lines.

## Checked and left alone

- Staleness tests in projects (222, 247, 268, 298, 375) assert different branches.
- hubSeen, alertCenter, boardReplay and boardStops have compact local setups in the parts read.
- App.android.test.tsx's long mock list is needed: it pins the root view and the outbox binding.
- No tests of test-only helpers were found in the files read.

## Recommended sequence

1. Mechanical deletions: 2, 14 (slice part).
2. Board harness: 1, 3, 5, then 6.
3. Split Board files whole-test: 4.
4. connectionDisplay: 7 with 8.
5. demo-hub: 9 with 10.
6. Local folds, one PR: 11, 12, 13, 17, 23.
7. Oracles: 19. Then the small shared helpers: 15, 16, 21, 24, and 18, 20, 22.

Estimated total: about -2,350 lines; every removal names a survivor and needs its mutation run at PR time.

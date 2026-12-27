# web-transcript-pane-1: transcript pane tests

Paths are relative to `cmd/evener-hub/frontend/src/panes/session/transcript/` unless they start with `src/` (`cmd/evener-hub/frontend/src/`).
`UTS` = `flow/useTranscriptScroll.test.ts`, `TB` = `TranscriptBody.test.tsx`, `TCI` = `ToolCallItem.test.tsx`.
Net line counts are estimates. No suite was run and no mutation was tried; each removal needs its mutation proof at PR time.

## Inventory

58 files: 56 test files, `TurnBlockTestUtils.tsx`, `entityView.testFixture.ts`. Lines / tests by a grep of `it(`/`test(` call sites, so a `test.each` counts once.

| File | Lines | Tests | Production file (lines) |
|---|---|---|---|
| flow/useTranscriptScroll.test.ts | 6556 | 213 | useTranscriptScroll.ts (1944) |
| TranscriptBody.test.tsx | 4238 | 74 | TranscriptBody.tsx (976) |
| ToolCallItem.test.tsx | 2859 | 120 | ToolCallItem.tsx (570) |
| TurnBlock.test.tsx | 1515 | 70 | TurnBlock.tsx (571) |
| messages/NotificationCard.test.tsx | 1458 | 63 | NotificationCard.tsx (544) |
| messages/PendingRowStack.test.tsx | 1301 | 35 | PendingRowStack.tsx (1062) |
| TranscriptDelegateAuthority.test.tsx | 1140 | 10 | |
| messages/ThinkBlock.test.tsx | 1085 | 66 | ThinkBlock.tsx (528) |
| flow/LivenessLine.test.tsx | 1049 | 40 | |
| EntityRef.test.tsx | 972 | 43 | |
| flow/LoadOlderRow.test.tsx | 864 | 33 | |
| SystemNoticeItem / SteeringItem | 760 / 725 | 46 / 44 | |
| TurnFailureEndCap | 669 | 29 | |
| flow/liveness.test.ts | 510 | 56 | |
| the other 41 files | under 500 each | | |

Three files exceed the 2,500-line guide in `docs/developing-evener/testing.md` (Test File Layout). Together they are 13,653 lines.

### What was read

- **In full:** useTranscriptScroll.edge, .collapse, viewAnchor, scrollPredicates, seenWatermark, SelectionQuote.edge, TranscriptBody.measuredZero, TranscriptBody.hydration, both fixture files; ThinkBlock from line 80.
- **Large parts:** UTS (about 2,200 lines unread, listed below), TB (about 1,300 unread: 1560-1660, 1810-2160, 2300-2473, 3010-3089, 3300-3768, 4080-4238), TCI (about 400 unread: 656-678, 2035-2247, 2700 on), LivenessLine 1-640, LoadOlderRow 1-340 and 720-864, NotificationCard 1-520, EntityRef 1-420, PendingRowStack 1-130, 175-200 and 298-560, liveness 1-205 and 345-378, useSeenDivider 60-316, TranscriptDelegateAuthority 1-420.
- **UTS not read (names only):** about 470-1096, 3240-3477, 3935-4089, 4260-4860, 5345-5600, 5710-5860, 6045-6184, 6360-6556.
- **Names only:** TurnBlock, SystemNoticeItem, SteeringItem, TurnFailureEndCap, scrollMetrics (first 45 lines read), SelectionQuote.
- **Grep counts only:** TranscriptDetailEditor, TranscriptDetailControl, useTranscriptScrollKeys, TranscriptBody.measurementOpening, AgentMessageItem, HeldSteerAnnouncements (tail read), MemoryContextItem(.wire), AgentMarkdown.*, ImageGallery, transcriptViewRegistry, and the remaining small files.

## Findings

### 1. useTranscriptScroll.test.ts is 6,556 lines, about a fifth of it mount boilerplate (high, organization)

213 tests in 23 describes. A script counted 117 `renderHook(` blocks totalling 1,257 lines; 101 pass only the standard options. The file has `makeListHandle()` 117 times, `makeMeasure(` 115, `loadOlder: vi.fn` 98. Example: UTS 3751-3764 spends 14 lines mounting before the first act.

Plan: first split whole describes by topic with `scripts/ops/test-inventory.sh` as proof (pill and jump; reader gestures; late growth; error anchor; paging; opening and ref change; view registration). Then add `flow/transcriptScrollTestHarness.ts` holding the existing item/turn/model/list/measure/port helpers plus one `mountScroll({ metrics, model, ...options })`. No test is removed. About -800.

### 2. Reader-gesture tests are one matrix written long-hand (medium, duplicate-tests)

UTS 1609, 1641, 1681, 1710, 1742, 1771, 1807, 1847 repeat the mount and the raw 16374/17076/702 to 16432/17221 correction, though `mountAtBottom` (about 1893) and `landCorrection` sit just below. 1924-2050, 2067, 2099-2160 and 2255-2390 are all "input, landCorrection, expect re-pinned or left alone". The visibilityState stub is copied at 2143, 2175, 2194.

Plan: one table `{ name, prepare, input, marks }`. **Keep every row**: each pins its own branch in `useReaderGestures.ts`. Mutation: flip each predicate branch and see its row fail. About -350.

### 3. useTranscriptScroll.edge.test.ts duplicates existing tests (medium, duplicate-tests)

141 lines, two tests, about 100 lines of copied harness. The comments name coverage lines ("Line 182", "Line 183").

- edge "model is undefined": UTS:5867 asserts the same `pillNeedsYou` false.
- edge "warning status": the `warning` row of UTS:3749, and `scrollPredicates.test.ts` "warnings and restart needs remain attention-worthy".

Delete the file. Mutations: drop the undefined guard, and drop `"warning"`, in `isAttentionWorthy`. -141.

### 4. ThreadModel literals and the scroll harness are copied (medium, missing-kit, cross-cutting)

`grep -rl 'compactionThreshold: 0'` finds 26 files in `src/`, 25 besides `transcriptDisplay/previewFixture.ts`. In this slice: UTS, .collapse, .edge, useSeenDivider. `useTranscriptScroll.collapse.test.ts` 20-155 copies about 110 lines of the UTS harness for 3 tests. `threadTestUtils.ts` has `testThread`, which builds the wire Thread, not a ThreadModel.

Plan: add `testThreadModel(ref, overrides)` to `threadTestUtils.ts`; move the 3 collapse tests onto the harness from finding 1. About -110 here, about -600 repo-wide.

Repo-wide sites outside the slice: shell/PaneTab, shell/DockHost, shell/palette/{commands,CommandPalette,CommandPalette.edge,search}, stores/topNotes, sessionPanels/sessionPanelPane, messages/{agentMarkdownDiagramWalk,agentEntityLinks,agentFileLinks}, doc/DocPane, chrome/{TasksPanel,StatusRow,NotesPanel,TopNotesPanel,sessionActions,DetailsPanel,SessionAboutParts,ModelSwitch}, tools/askUser.

### 5. Error-anchor cases are two tables (medium, duplicate-tests)

Arrow direction: UTS 3595, 3622, 3693, 3720 vary only the visible range and the expected arrow. Failure shapes: 3084, 3111, 3173 (scrolled away) and 3193, 3214 (at bottom). Keep 3137 separate; it pins a later settle. Mutations: invert the above/below comparison; drop each failure shape. About -150.

### 6. Most error-anchor tests exercise the fallback, not the real geometry (medium, weak-oracle)

`errorAnchorPlacement` in useTranscriptScroll.ts falls back to `getVisibleRange` when no `[data-index]` row exists. Its comment names "unit tests' bare fake list, or a virtualizer that has not rendered yet". The tests at UTS 3477-3745 use only that fallback; only 6184-6340 mounts rows with rects. A regression in the rect path passes all the earlier cases.

Plan: move the placement cases onto the `mountViewport` / `mountErrorRow` / `anchored` helpers of the 6184 block, merge the pairs 6242 with 3540 and 6282 with 3622, and keep one fallback case for the not-yet-rendered virtualizer. Do not delete the fallback on this evidence. About -60.

### 7. Pure viewAnchor tests live in the hook's file (low, organization)

UTS 4893-5050: about 9 `restoreTopAnchor(captureTopAnchor(...))` cases that never mount the hook. Move to `flow/viewAnchor.test.ts` (198 lines) as one table. About -60.

### 8. TranscriptBody.test.tsx clones its focus-transition harness six times (medium, duplicate-helpers)

TB 463, 515, 562, 607, 665, 720 each define a Harness component, a throw-if-unmounted setter, geometry install/restore and a focus preamble: 313 lines. Plan: one `mountConfigSwitch({ model, from, geometry })`, then split the 4,238-line file by describe (focus and registration; intent grouping; quiet yield; retained placement; prepend and stream settlement; outline prefetch). About -150.

### 9. Outline prefetch setup is copied three times (medium, duplicate-helpers)

TB 3833, 3931, 4004 share the `scriptHandshake` features block, `thread/read` and `turns/list` handlers, hydrate and port lookup. One `mountOutline()` local to that describe. About -90.

### 10. The "contiguous intentGroup" test does not check contiguity (medium, weak-oracle)

TB:2672 "keeps cross-turn intentGroup contiguous across an empty hidden-steering turn" ends with only `expect(rows.some((row) => row.kind === "intentGroup")).toBe(true)`. If the hidden turn split the run in two, it would still pass. Assert the exact row kinds, as `transcriptRows.test.ts:541` does. Mutation: make an empty turn close the open run. +2.

### 11. Row-planner rules are tested by rendering at 4-5 presets (medium, over-testing)

TB 2614 (5 presets), 2726 (4), 2776 (4) mostly assert `transcriptRowsForProjection` output. `transcriptRows.test.ts` (slice 2) owns that function and has quiet-yield cases at 232-262, 548 and 603-623. Move the assertions it lacks there and keep one render test for open/close. Compare preset by preset first. About -150.

### 12. Spies on internal modules (low, over-testing)

TB 1662 mocks `useTranscriptViewRegistration` to read a row count; 1698, 1721, 1753 spy on `projectThread` / `transcriptRowsForProjection`. `web-testing.md` rules out mocked internals. Keep one spy test for the "do not re-derive" performance contract; assert the row count through the registry. About -60.

### 13. Six ToolCallItem tests vary an input production never reads (medium, duplicate-tests)

TCI 1298, 1325, 1340, 1364, 1387 and 2435 seed `prevalOnly` and sibling calls into `threadsStore`, then assert the failed row stays closed. `grep prevalOnly` over `src/` matches only two test files, and ToolCallItem.tsx:248 computes `failed = toolCallFailed(item)` from the item alone. The cases cannot differ. (`prevalOnly` is still a live field in appwire-client.)

Keep: 965 (closed at tools, opens on click, data-failed), 1164 (failure arriving late), 1414 (reader's open wins, or fold into 965), 2378 (chat/intent), and one sibling case, 1387, as the guard against reintroducing the correlation. Mutation: default a failed row open. About -130.

### 14. ToolCallItem failure and exit marks are one table (medium, duplicate-tests)

TCI 975, 982, 992, 1212, 1223, 1236, 1249, 1255, 1262, 1273, 1279 each render one item and check the failed mark or exit mark. Fold to `{ item, failed, exitMark }`. Also compare TCI 831/852 with `toolRowGrammar.test.tsx` 461/481 (shell exit). Mutation: break each arm of `toolCallFailed` and `isExitOnly`. About -90.

### 15. ToolCallItem open-beside cases are two tables (medium, duplicate-tests)

TCI 1522-1990. 1549 and 1678 render the same `/etc/passwd` row; one checks for no button, the other for no wrapper. Refusals: 1549/1678, 1566, 1652, 1695, 1757, 1780. Openings: 1522, 1582, 1609, 1718, 1826. Path binding is already pinned in `fileOpenBeside.test.tsx` 14, 23, 32, 117. `resetThreadsStoreForTests()` opens each test though afterEach does it. The delegate rows 2551, 2573, 2596 differ only by preset. Keep one row per refusal reason. About -200.

### 16. ThinkBlock keeps tests for removed designs (medium, over-testing)

66 tests for a 528-line component.

- Absence checks for old designs: 402 (caret), 567 (`think-block-live-scroll`), 584 (`data-clipped`; ThinkBlock.tsx has no "clipped"), 1007.
- Durations 616, 634, 868, 883, 898, 915: one table.
- Markdown rendering 720, 728, 744, 774 re-proves the Markdown widget; keep 784, 797, 805.
- Comments with no test: about 411-416, 433-438, and 1073-1085, which describes a stylesheet assertion that is gone.

Check each markdown pair for a live/settled branch before cutting. About -200.

### 17. Assertions on CSS class names (medium, weak-oracle)

`web-testing.md` lists these under "What never to test". Sites: TCI 1246; ThinkBlock 230-233, 315, 336, 579, 764; NotificationCard 231, 246; SystemNoticeItem 635, 636, 642, 655; EntityRef 287, 494, 771; ImageGallery 84-87; AgentMessageItem 300, 305, 310, 349, 355; TranscriptDetailControl 98, 119, 212-216, 277; StreamingText 112-128; HeldSteerAnnouncements 398. TCI:1246 is an absence check, so renaming the class also passes it.

Delete styling-only checks. Where the class stands for a state, assert a data attribute. HeldSteerAnnouncements 398 pins that an announcement is visually hidden, a real accessibility contract, so keep it until there is a better handle. About -80. Files other than TCI, ThinkBlock and NotificationCard were found by grep; read each site first.

### 18. LoadOlderRow repeats its JSX, and ResizeObserver stubs are everywhere (medium, duplicate-helpers, cross-cutting)

LoadOlderRow.test.tsx 228-430 and 723-864 repeat an 8-line element for every render and rerender: one `mountRow(port, props)` returning `update(props)`.

Its `StubResizeObserver` (31) shares a name with `src/resizeObserverTestUtils.ts:9` but does a different job: the shared one is an intentional no-op, this one records elements and fires on demand. 27 test-local ResizeObserver classes exist in 8 files (18 in `widgets/menu/menu.test.tsx`; here also UTS:2661 and FlowOverlay:133). Plan: move LoadOlderRow's version to the shared file under a distinct name and adopt it where tests capture a callback. About -250 including menu.test.tsx, whose classes I did not read.

### 19. LivenessLine asserts whole English sentences and has a vacuous check (medium, weak-oracle)

LivenessLine 116-146 and 163-320 match copy such as "Quiet ~1m" and "rate limited — attempt 9/11 — retrying in 60s — 5s on this call" across 8 near-identical renders. The element already exposes `data-level`, `data-remaining-ms`, `data-elapsed-ms`, `data-model` and `data-retry-in-progress` (LivenessLine.tsx 187-204). `liveness.test.ts` 349 and 362 also pin the chip "character for character".

498 and 538 read `el?.getAttribute("data-level") ?? "none"` then assert `not.toBe("quota")`, which passes if the line renders nothing. Assert the expected level.

Plan: one component table over data attributes. In liveness.test.ts, fold the threshold and format cases (27-57, 151-199) into tables and compare text through the format helpers. The two exact-string tests cite a design decision by Jesse, while AGENTS.md now forbids copy assertions: **ask him before removing them**. About -180.

### 20. NotificationCard and entity fixtures are rebuilt by hand (medium, duplicate-helpers)

NotificationCard 291-545: about 11 delegate-report tests repeat 6-8 props. Ten `const _...` leftovers, such as `const _user = userEvent.setup()` at 251, are unused. NotificationCard 93-165 rebuilds the delegate literal that `entityView.testFixture.ts` says lives in one place. Job and tree literals recur in EntityRef 41-88 and SystemNoticeItem 678 (`quietEntities`).

Plan: a local `delegateNotif(overrides)`; `jobEntity(overrides)` and `watchEntity(overrides)` in the existing fixture. TCI 2704 already uses the shared `summaryEntityView`; leave it. About -200.

### 21. TranscriptBody.hydration and TranscriptDelegateAuthority repeat client setup (medium, duplicate-helpers)

Hydration: 9 tests build 9 `BodyHydrator`s, 9 near-identical `<TranscriptBody>` elements and 7 `items/fetch` handlers. The three "opens and hydrates" tests (thought, scaffold, memory; fetch handlers at 273, 316, 359) differ in item, trigger and expected text: one table. Add `mountHydrating(item, { config, surface, reply })`.

DelegateAuthority: 8 of 10 tests script the same trio `activity/read`, `jobs/list`, `delegates/list` (231, 280, 412, 522, 630, 795, 957, 1046). Add `pagedActivityClient({ ref, pages })` beside `activityClient` in `src/stores/sessionActivityTestUtils.ts`. Tests 516, 615 and 781 have custom handlers; adopt only where it fits. About -260.

### 22. Per-component registration, memo and disclosure checks (low, over-testing, cross-cutting)

`$$typeof === Symbol.for("react.memo")` is asserted in 7 files (TCI 182, RawItemView 15, SteeringItem 47, WarningItem 24, UserMessageItem 47, AgentMessageItem 44, ThinkBlock 85) and "self-registers" in 7 (TCI 177, ThinkBlock 80, WarningItem 19, UserMessageItem 42, SteeringItem 42, AgentMessageItem 39, SystemNoticeItem 68). Use one table by the registry. Keep ThinkBlock's comparator cases.

Remount and per-session disclosure tests recur at TCI 792/807, ThinkBlock 825/838, SteeringItem 123/136, SystemNoticeItem 148/108, NotificationCard 603, MemoryContextItem 267. Each pins that its component passes the right id to the store, so make them rows in a table rather than deleting them. Mutation: drop the session scope from one component's id. About -130.

### 23. Small pure-function files are one test per value (low, duplicate-tests)

- `scrollMetrics.test.ts`: 36 tests; isAtBottom 19-39, contentGrewBelowViewport 49-79 and lookahead 93-117 are three tables.
- `useSeenDivider.test.ts`: the ten `unseenOpeningTurnId` tests are one table.
- `PendingRowStack.test.tsx` 61-128: seven `heldCaptionParts` tests are one table.
- `scrollMetrics.test.ts:85` and `liveness.test.ts:27` restate a constant's literal value; the boundary tests beside them already pin 4px and 20s.

Every value stays as a row. About -170.

### 24. Coverage-labelled file and review history in tests (low, docs)

`SelectionQuote.edge.test.tsx` opens with "close the remaining uncovered lines". Its two tests are real behavior: move them into `SelectionQuote.test.tsx`, reuse its selection fake, and delete the file. That file has no whitespace-selection test today, so both must survive.

A grep for roborev / kata / PR # / review finding / round labels finds 50 lines in the slice (UTS 15, PendingRowStack 7, liveness 6, NotificationCard 4). Test names carry them too: UTS 1771 "(roborev low 1)", 1807 "(roborev low 2)", 5900 "(roborev PR #854)", 4687 "kata cmjb"; SteeringItem 575 "(issue #48)"; NotificationCard 1214, 1266, 1284, 1347, 1401. AGENTS.md puts history in commit messages. Clean up while folding. About -70.

### 25. A rejected loadOlder has no discriminating test (low, coverage-gap)

UTS about 3841-3855 is a 14-line comment explaining that the hook's `.catch(() => {})` is untested because `unhandledRejection` could not be observed. It sits on an unrelated test. Possible test: have `loadOlder` return a promise whose `catch` is spied, and assert a handler was attached. That checks mechanism, so if it reads poorly, just trim the comment to one line. About 0.

## Checked and left alone

- `TranscriptBody.measuredZero.test.tsx` looks like scrollMetrics:254 but proves the predicate over a real rendered row. Keep it.
- `seenWatermark` and `useSeenDivider` overlap on per-ref isolation, but test the storage and the hook separately.
- No product defect was found in what I read.

## Recommended sequence

1. Delete `useTranscriptScroll.edge.test.ts` (3); fix the vacuous oracles (10, and the two in 19).
2. Split `useTranscriptScroll.test.ts`, moves only; then the harness and collapse tests (1, 4, 7).
3. Gesture table, error-anchor tables, real-rect port (2, 5, 6).
4. Split `TranscriptBody.test.tsx`, moves only; then its helpers, planner cases and spies (8, 9, 11, 12).
5. ToolCallItem tables (13, 14, 15). This also brings the file under 2,500 lines.
6. ThinkBlock, LoadOlderRow, LivenessLine, NotificationCard, hydration (16, 18, 19, 20, 21).
7. Cross-cutting: `testThreadModel`, class assertions, registry table, small tables, labels (4, 17, 22-25).

Estimated total: about -4,000 lines, counting only the slice's share of finding 4 but including `menu.test.tsx` in finding 18.

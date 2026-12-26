# web-session-rest-composer-1: session pane, composer and chrome component tests

34 files, 31,881 lines. Paths are relative to `cmd/evener-hub/frontend/src/`; `S/` is `panes/session/`, `C/` is `S/composer/`, `H/` is `S/chrome/`.

Nothing was run: no tests, builds or mutations. Every seeded mutation below is a plan for the PR author. Line estimates are estimates.

## Assessment

These tests mostly drive real components, real stores and fake-indexeddb, and assert behavior. The weight is in three places: scaffolding copied between files that already have a kit beside them, families of near-identical journeys that should be tables, and assertions about CSS classes, removed UI or exact copy. No product defect was found.

## Read coverage

- Read all or most of the body: Composer.integration (not about 640-915 or 1190-1570), Composer.controls (not about 735-1190), Session.resume, Session.transcript (670-1340, 1520-2036), Session.recovery (160-822, 930-1430), ModelSwitch (1-650), ModelSwitchTrigger (1-560), SessionAboutParts, DetailsPanel (60-545), TasksPanel (60-820), detailsAccounting, detailLine.
- Sampled: Session.test (115-560), NotesPanel (105-335, 485-905), SessionChrome (helpers, 1130-1596), Composer.queuedMessages (36-330, 660-810, 1426-1660), Composer.attachments (1015-1200, 1300-1420, 1625-1735), Session.states (hooks, 645-960), StatusRow (1-175), ActivityWatchDetail (60-300), NextNeedsYou (485-580), Composer.liveCapabilities (1-160), TopNotesPanel (13-60, 225-262), statusFormat (125-147), SessionChrome.edge (helpers and hooks).
- Test names, spans and greps only: Composer.fileMention, AttachmentTile, Session.needsYou, Session.lifecycle, Session.find, Session.openAtUnread, activityFormat, sessionActions, SessionChrome.composerTyping. Findings that touch these say so. Absence of a finding there is not a clean bill.

## Inventory (lines / test declarations)

| File | Lines | Tests | File | Lines | Tests |
|---|---|---|---|---|---|
| C/Composer.integration | 2593 | 51 | H/SessionChrome | 1596 | 44 |
| C/Composer.attachments | 1912 | 52 | H/NotesPanel | 1285 | 40 |
| C/Composer.queuedMessages | 1889 | 35 | H/TasksPanel | 1131 | 48 |
| C/Composer.controls | 1521 | 61 | H/StatusRow | 971 | 42 |
| C/Composer.liveCapabilities | 647 | 12 | H/ModelSwitch | 919 | 32 |
| C/Composer.fileMention | 612 | 14 | H/TopNotesPanel | 885 | 34 |
| C/AttachmentTile | 102 | 5 | H/ModelSwitchTrigger | 820 | 45 |
| S/Session.transcript | 2269 | 37 | H/DetailsPanel | 804 | 57 |
| S/Session.recovery | 1808 | 30 | H/ActivityWatchDetail | 726 | 32 |
| S/Session.resume | 1753 | 26 | H/SessionChrome.edge | 646 | 15 |
| S/Session | 1466 | 10 | H/SessionAboutParts | 401 | 23 |
| S/Session.needsYou | 1145 | 19 | H/activityFormat | 148 | 12 |
| S/Session.states | 1134 | 29 | H/statusFormat | 147 | 19 |
| S/Session.lifecycle | 945 | 19 | H/SessionChrome.composerTyping | 125 | 1 |
| S/NextNeedsYou | 753 | 31 | H/sessionActions | 106 | 6 |
| S/Session.find | 429 | 7 | H/detailsAccounting | 14 | 2 |
| S/Session.openAtUnread | 168 | 5 | H/detailLine.testFixture | 11 | 0 |

## Findings

### 1. The "strip drain" tests exercise the composer Steer button; two are the same test (medium, about -80)
C/Composer.integration `drainButton()` (227) returns `composerSteerButton()`; its comment says the strip's header button is gone. Tests 2118 ("strip-triggered drain in flight, the classic steer control is also disabled") and 2144 (the converse) therefore click and check one button, differing only in typed text. 1589 repeats C/Composer.submit:839 (steer with a non-empty queue drains with the composer text).
- Do: delete 2118, `drainButton` and 1589; retitle 2144 as the Steer in-flight gate; move 1611's cleared-text/draft assertion into submit:839. Keep integration:1640 (an edit during a drain survives).
- Mutations: drop the draft text from the drain input (submit:839); skip the clear after a drain (submit:839 extended); do not mark the composer busy during a drain (2144).

### 2. Assertions that something long removed is absent (low, about -85)
C/Composer.controls 1439, 1450, 1464, 1472, 1488 assert no text matches `/queues until the agent stops/i`; no production file under panes or shell contains that phrase, and the comment at 1485 says it "has been removed entirely". Test ids `queue-strip` and `pending-chips` are emitted by no production file, but are asserted absent at S/Session.transcript 748, 929, 1627, 1654, 1693, 1732, 1904 and C/Composer.queuedMessages 805.
- Do: delete the five tests and eight assertions. None can fail, so there is no survivor to name.

### 3. ModelSwitch retests ModelSwitchTrigger (medium, about -190)
`ModelSwitch.tsx` renders `ModelSwitchTrigger`. Pairs, ModelSwitch to Trigger: 125/134 to 39 (label, spoken name); 140 to 63 (chip class); 298 to 272 (loading); 394 to 287 (failed load, same exact string); 446 to 415 (daemon missing, same exact string); 470/504 to 434 (Escape, focus); 487 to 449 (scroll).
- Keep in ModelSwitch: 152 identity marking, 177/184/231 capability gate, 245, 276, 340 (`thread/model/set` binding), 363 remote owner, 539/567 set failure, 595 refresh after outage. Fold 184/245/276/340 into one table over session state. Move 519 (outside click) to the Trigger file; no Trigger test names it. 421 retests `friendlyErrorMessage`; find that function's own test and confirm it has this case before deleting.
- Mutations in ModelSwitchTrigger: drop the loading row; drop the error row; skip focus return on Escape. Each must fail a Trigger test with the ModelSwitch copies gone. Also unwire `onPick` in ModelSwitch (340 fails).

### 4. The ThreadModel fixture is copied at least 12 times (high, about -370, cross-cutting)
About 37 lines each: H/DetailsPanel:19, ModelSwitch:29, NotesPanel:30, StatusRow:22, TasksPanel:20, TopNotesPanel:13, SessionAboutParts:27; outside the slice shell/palette/CommandPalette.edge:45, CommandPalette:71, commands:79, panes/sessionPanels/sessionPanelPane:41, stores/topNotes:20. Diffs show only ref, name, cwd, model label and usage/context numbers. stores/humanNoteDrafts:87, shell/PaneTab:29 and shell/DockHost:1093 look related and were not diffed.
- Do: add `testThreadModel(overrides)` beside `testThread` in `threadTestUtils.ts`; files keep only the overrides they assert on. No behavior removed.

### 5. Composer and chrome files redeclare fixtures their kit exports (medium, about -250)
- C/Composer.integration: Composer wrapper 66, testThread 129, readResponse 154, mountComposer 163, installMobileViewport 207, textarea 219, all in `composerTestUtils` or `testing/mobileViewport`. It already imports `stampRecoveryOwner` from the kit.
- C/Composer.liveCapabilities: 52, 114, 131, 221, plus COLD_CAPABILITIES equal to the kit's PAST_THREAD_CAPABILITIES.
- H/SessionChrome 59-79 and H/SessionChrome.edge 30-50 match `sessionTestUtils` 20-40; both files also carry setLocation/installLocation (96-147, 52-100), a client wrapper (161, 102) and connectFakeClient (169, 110).
- `PausedCommitStorage` is the same class at C/Composer.integration:76 and C/Composer.submit:87 (diff: rest args versus one arg).
- Do: adopt the kits. The integration thread defaults (active, turn_1, versioned snapshot) become explicit overrides at the call sites that need them.
- Risk: a default change can quietly alter a journey's start state; migrate one file per commit.

### 6. Seven Session files and seven Composer files carry byte-identical lifecycle hooks (high, about -420)
With comments stripped, the 35-line beforeAll/beforeEach/afterEach is identical in S/Session.lifecycle, needsYou, recovery, resume, states, Session.test, transcript. Session.find and openAtUnread are drifted variants. The 27-line Composer block is identical in attachments, controls, recovery, resume, slash, submit, Composer.test; fileMention, integration, liveCapabilities, queuedMessages and recoveryRetarget are drifted subsets. C/Composer.liveCapabilities has no afterEach. The Session hooks never call `vi.restoreAllMocks()`, so tests restore slot stubs by hand.
- Do: `installSessionSuite()` in `sessionTestUtils` returning the mutation storage accessor, and `installComposerSuite()` in `composerTestUtils`. Converge the variants on the full reset.
- Risk: a new store reset today needs up to 14 edits, and a missed one is order-dependent leakage. Check that restoring all mocks does not undo beforeAll slot stubs.

### 7. The Session render block is written out 163 times (medium, about -480)
`<Session params` counts: transcript 39, states 31, recovery 28, resume 26, lifecycle 21, Session.test 13, find 3, needsYou 1, openAtUnread 1. Almost all are the same five lines with paneId "p1" and focused true.
- Do: `renderSession(fake, ref = "ref_a")` in `sessionTestUtils`. Ship with finding 6 as one harness PR. Leave rerender and multi-pane tests alone.

### 8. Session.resume redeclares its routed session nine times and its hub script four times (high, about -400)
`RoutedSession` at 275, 382, 495, 941, 1039, 1112, 1194, 1279, 1336, each with its own popstate subscribe. The AppwireClient + FakeSocket request switch, about 60 lines, is in the tests at 200, 302, 413, 864.
- Do: file-local `renderRoutedSession()` and `scriptedHub()`.
- Fold 1001 and 1072 (newer draft during a resume, remote versus local ref) into `test.each`; 1001 is named for a notice Resume button that no longer exists. Fold 135 into 639 (same resync journey, 639 adds the pane scaffold). Share one refused-resume fixture across 692, 734, 781.
- Mutations: let resume completion overwrite a newer draft (the table fails for both refs); do not clear the exit notice on resync (639 fails).

### 9. Resume retry-owner tests drive the store through a mounted pane (medium, net 0, then a possible cut)
S/Session.resume 1377, 1480, 1530, 1570, 1625, 1693 mount Session but assert threadsStore state, fake calls and the scheduler. The scheduler suite is stores/threads.stopRetry.test.ts (2270-3660). 1377 uses `timeout: 5000` at 1458, 1460, 1470 and a 15000 test timeout.
- Do: move them there without the render and compare before deleting anything. Only names were compared, so this is not a duplicate claim. Candidate pair: 1480 against stopRetry 2678/2737. Drive 1377 with the scheduler double already installed.

### 10. Session.transcript live-edge families should be tables (medium, about -350)
- "No held ghost on a read-only surface": 756, 1054, 1098 share seed and assertions. Table over status/fence. Keep 1524 (notLoaded) as its own case.
- "Undelivered message renders as a live-edge row": 1589, 1632, 1662, 1699, 1871. 1737 repeats 1632's seed with an exact count of one. Table with exact count 1 plus per-family extras.
- 1239 and 1797 (one added rendered row for steer and queue) share a scroll-hook spy scaffold; table by method.
- Hand-written `turn/drainAsSteer` seeds at 693, 756, 849, 1054, 1098 can use `seedHeld` from heldSteerTestUtils where attempted state does not matter.
- Mutations: drop the read-only gate for each status; render a row twice after echo; drop one held family from the projection.

### 11. Session.recovery near-duplicates (low, about -90)
347-387 (confirmed force stop, then Send face) is contained in 271-345's success row. 643 and 680 differ only in whether instanceId is present: one table; 789 can share the retained-child fixture. 271 matches a full refusal sentence and 209 a phrase of it; assert the error surface and the retained state instead.
- Mutation: skip the thread refresh after forceStop; 271 success must fail.
- Keep 935, 1015, 1184, 1278, 1353: they look alike but each stalls at a different point.

### 12. SessionChrome Overview tests overlap (medium, about -130)
H/SessionChrome 1219 opens and closes the sidebar from the menu and checks panes are unchanged with a saved Details pane. 1251 is that toggle without the pane. 1346 is the opening half with the pane created through openPane. 1200 (mobile Overview opens the sidebar, no extra panes) is contained in 1378, which renders the sidebar and checks panes and focus.
- Do: delete 1200, 1251, 1346. Keep 1219, 1284, 1310, 1378, 1431.
- The file's afterEach (190-200) already deletes `window.matchMedia`, so the `restoreViewport` try/finally blocks at 782, 809, 849, 1135, 1189, 1201, 1379, 1434 can go.
- Mutations: make Overview open a workspace pane on desktop (1219) and on mobile (1378); make a checked Overview reopen instead of close (1219).

### 13. TasksPanel duplicates (low, about -60)
H/TasksPanel 396 and 410 render the same component with the same assertion despite different titles; delete 410. Fold 294's struck cancelled row into the table at 312/338. 156, 168-184 and 436 match "N of M tasks left"; assert the numbers. 196 pins the STATUS_TOUCH constant that 312 proves through render.
- Mutations: remove the activity time from TasksPanelBody (396); drop the cancelled styling state (312 table).

### 14. CSS-class, DOM-shape and source-text assertions (medium, about -220)
web-testing.md forbids these.
- C/Composer.controls 152, 1286, 1328, 1345, 1364, 1382, 1396, 1406.
- H/ModelSwitchTrigger 63, 93, 98, 106, 118, 123 and the className check in 467; H/ModelSwitch 140.
- H/SessionAboutParts 96, 125, 147, 164, 178, 191, 228, 249, 260, 294, 317, 336; H/DetailsPanel 265.
- H/StatusRow 95, 100, 168; H/SessionChrome 1497 (exactly two children, in order).
- H/statusFormat 134-147 reads three component sources with readFileSync and matches imports by regex.
- Do: delete tests that check only a class or shape. In mixed tests keep the behavior and drop the class line. Where tone carries meaning (usage severity) assert a data attribute. Survivor for the shared tone rule: the rendered tone tables at DetailsPanel 265 and StatusRow 826.
- Risk: a layout regression currently caught only by class name needs a browser guard. Check whether one exists for each before deleting StatusRow 95/168 and SessionChrome 1497.

### 15. Usage and context rows are asserted at two component layers (low, about -45)
H/SessionAboutParts 345, 362, 371 restate rows H/DetailsPanel 216-284 asserts through the same SessionUsageGroup. Keep 390 (`summaryOnly`). DetailsPanel 448 (state contains "active") is contained in 456. StatusRow 765-873 renders its own meter and stays.
- Mutation: swap used and remaining in SessionUsageGroup; DetailsPanel must fail.

### 16. Composer.controls folds (low, about -80)
Quote insertion 585, 595, 1198, 1213, 1227 becomes one table over placement with text, cursor and draft columns; 1213 (explicit append) equals 595 (default append) apart from seeding. Exited-session follow-up tests 390, 413, 437, 489, 508 share a fixture and 413 contains most of 390. Autofocus 303/310/316 is a three-row table.
- Mutations: treat the default placement as prepend; skip the draft write on quote insert.

### 17. Composer.integration queue-edit and focus clones (medium, about -150)
919 and 994 are one focus flow with a different method and final control: table of method by activation. 1853 is the no-skill form of 1778. 2032, 2053, 2090 (mobile hides repo metadata) are a three-row table. The queue fixture with q1/"queued hello" appears about nine times: file-local `queuedThread(texts)`.
- Mutations: drop focus return after Send; join appended queue text without the blank line; show repo metadata on mobile.

### 18. Session.states cold-start and history/updated boilerplate (medium, about -230)
The slice writes out `method: "history/updated"` 34 times: transcript 12, states 9, liveCapabilities 6, lifecycle 4, integration 2, needsYou 1. `emitHistoryUpdated` (threadTestUtils:62) exists for this and supplies the generation and epoch. In S/Session.states, 747 replays 645's send, running turn, echo and first agent frame, and differs by settling the outbox row before the frame.
- Do: adopt `emitHistoryUpdated`; add the settle step to 645 and delete 747. Keep 834 (in-progress then failed) and the tables at 896 and 929.
- Mutation: clear the skeleton when the outbox row settles; the extended 645 must fail.

### 19. NotesPanel save-queue scaffolding (medium, about -150)
H/NotesPanel 691, 738, 797, 844, 904, 954, 996, 1059, 1114, 1181 repeat a hand-rolled gate, a `seen` list, and focus/clear/type/tab/advance. `deferred` already exists in the test tree. 495 and 509 differ only in status. `flushIndexedDBUntil` (137) is also exported by stores/threadsSessionActionsTestUtils.ts:116; the default maxTurns differs (60 against 30). The beforeEach/afterEach sit at 335-354 after seven tests.
- Do: file-local `saveDraft(text)` and `scriptedSaves()`, one read-only table, import the shared flush passing 60, move the hooks to the top.
- Do not cut these as store duplicates: stores/humanNoteDrafts 198 covers reducer acknowledgment, while NotesPanel 738 runs the queue, wire refusal and editor together.

### 20. NextNeedsYou and ActivityWatchDetail single-fixture families (low, about -90)
S/NextNeedsYou: the four consecutive "leaves the control unmounted" tests from about 505 differ only in navigation state; table them. H/ActivityWatchDetail timeline tests repeat a render with only deliveryTimes changed; use `renderTimeline(times)`. "keeps instants ahead of the browser clock distinct" and "describes a marker that sits between the ends" use identical instants and both assert the marker position; merge them.
- Mutation: show the control whenever manifest count is above zero; the "returns no rows" row fails.

### 21. Real sleeps and long waits (medium, about 0)
- C/Composer.queuedMessages 737 sleeps 350ms to let a 300ms tooltip timer fire inside act. The same file already uses fake setTimeout elsewhere.
- `setTimeout(resolve, 0)` at C/Composer.queuedMessages 597, 1356, 1586, 1852 and C/Composer.integration 543, though `nextMacrotask` is available.
- S/Session.recovery 233 sleeps `RECOVERY_HINT_DELAY_MS + 50`. Session.tsx:38 sets that constant to 50 in test mode and 8000 otherwise, so production carries a test branch.
- S/Session.find 157 sleeps `BODY_HYDRATOR_BATCH_MS * 4`; H/SessionChrome.edge 370 waits up to 3000ms.
- Do: fake clocks from `testing/fakeTimers.ts`, `nextMacrotask` for turn yields. With a driven clock the production MODE branch can go.
- Risk: fake timers must leave fake-indexeddb's scheduling real; fake only setTimeout/clearTimeout as queuedMessages already does.

### 22. Composer.integration is a history-named grab bag over the size guide (medium, about -60)
2,593 lines; the guide is about 2,500 and one topic per file. The header describes "Wave-5 integration wiring" and names a report; sections are "T3" and "T4". Topics: remount and recovery ownership 282-915, focus 919-1186, storage stalls 1190-1570, queue edit 1589-1901, Stop 1903, mobile metadata 2032-2110, capability refresh 2224, pending asks 2294-2451, two-composer recovery 2523.
- Do last, after findings 1, 5, 6 and 17: move blocks whole to Composer.source, Composer.focus, Composer.queueEdit and Composer.askPending. Compare `scripts/ops/test-inventory.sh` before and after.
- In the same files, delete review-round, kata and issue references from comments and keep the invariant. Greps over comment lines found 7 RoboRev, 18 kata, 32 issue-number and 5 round references (lines may overlap).

### 23. The accepted turn/start handler is pasted 43 times in the composer suite (low, about -120, cross-cutting)
`turn: { id: "turn_1", status: "inProgress", itemsView: "" }` inside a `fake.on("turn/start", ...)` receipt: attachments 17, fileMention 3, controls 1, integration 1 in this slice; submit 8, slash 8, recovery 3, resume 2 outside it. Opened examples: C/Composer.attachments 1015-1200, 1625-1735.
- Do: `acceptTurnStart(fake)` in `composerTestUtils`, returning the delivered inputs, which also replaces the repeated find-the-call-and-throw block. Tests that delay or refuse the start keep their own handler. No behavior removed.

## Recommended sequence

1. Deletions that cannot lose coverage: 2, TasksPanel 410 (13), integration 2118 (1).
2. Harness PRs: Session (6 + 7), then Composer (6 + 5 + 23).
3. ThreadModel fixture (4), coordinated with the shell and stores slices.
4. Tables: 8, 10, 11, 17, 18, 19, 20.
5. Layer cuts with seeded mutations: 1, 3, 12, 14, 15, 16.
6. Timers (21), then the store move (9).
7. Split Composer.integration (22).

Estimated total: about -4,000 lines, including the out-of-slice share of finding 4. Findings 5, 6, 7, 8 and 18 touch some of the same lines, so expect less in practice.

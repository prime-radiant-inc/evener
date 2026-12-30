# native-session-conversation-2

Slice: 115 files, 36,035 lines, about 1,630 `it`/`test` calls (an `it.each` counts once). Nothing was executed: no tests, mutations, coverage or builds. Net-line figures are estimates from reading. Paths are relative to `mobile-native/src/`.

## Health

The behavior coverage is strong and mostly real: real `SessionControls`, stores, outbox runtime and paging run over fake native and wire edges. The drag is setup, not assertions. The same mocks, storage doubles, capability literals and fixture trees are written again in file after file although kits for them exist. Two smaller problems are pixel and font assertions that the web-testing guide rules out, and copy used as the oracle where a structured field or marker exists. One product path, a failed ACP permission choice, has no test found by name or symbol.

**What was read**

- In full, or all but a short tail: sessionControls, nativeConversationSessions, ReaderScreen, ReaderComments, ActivityScreen, activityHistory, StopSubagentSheet, readerPosition, useOlderHistory, SessionInfoSheet, NotesSheet, sessionNotes, VoiceControls, SessionHeader, trayLine, QuestionDock, ghosts, Composer, RunRow, StepEvidence, useFindInSession, localQueuedGhosts, sessionFacts, sendAction, sendAction.recovery, sessionResume, both shareDocumentNative files, sessionActivityTestUtils, fleetTestUtils.
- In large part: evidence, transcriptRows, markdownFileReferences, ModelSheet, subagentModel, ReviewSheet, ApprovalDock, sessionState, CommandsSheet, subagentTree, subagentTree.bootGeneration.
- Only by mock headers, helper declarations, test names or grep: everything else (about 70 files, mostly under 400 lines). No claim is made about their assertions.

## Inventory

| File | Lines | Test calls |
|---|---|---|
| sessionControls.test.ts | 2146 | 71 |
| reader/ReaderScreen.test.tsx | 1440 | 53 |
| session/nativeConversationSessions.test.tsx | 1408 | 30 |
| subagents/ActivityScreen.test.tsx | 1222 | 43 |
| session/transcriptRows.test.ts | 1154 | 70 |
| reader/markdownFileReferences.test.ts | 1145 | 61 |
| session/evidence.test.ts | 914 | 76 |
| readerPosition.test.ts | 782 | 41 |
| session/ModelSheet.test.tsx | 771 | 32 |
| session/useOlderHistory.test.tsx | 740 | 17 |
| subagents/subagentModel.test.ts | 736 | 44 |
| session/SessionInfoSheet.test.tsx | 736 | 39 |
| subagents/activityHistory.test.tsx | 701 | 12 |
| session/NotesSheet.test.tsx | 693 | 37 |
| session/sessionNotes.test.ts | 623 | 42 |
| reader/ReviewSheet.test.tsx | 619 | 23 |
| session/localQueuedGhosts.test.tsx | 608 | 17 |
| voice/VoiceControls.test.tsx | 601 | 8 |
| session/RunRow.test.tsx | 595 | 25 |
| session/SessionHeader.test.tsx | 585 | 33 |
| session/useFindInSession.test.tsx | 575 | 9 |
| session/trayLine.test.ts | 553 | 32 |
| session/QuestionDock.test.tsx | 522 | 31 |
| session/ghosts.test.ts | 515 | 37 |
| reader/ReaderComments.test.tsx | 513 | 15 |
| session/StepEvidence.test.tsx | 507 | 30 |
| session/Composer.test.tsx | 499 | 33 |
| reader/documentMemory.test.ts | 485 | 18 |
| reader/useDocument.test.tsx | 484 | 13 |
| subagents/ShellJobScreen.test.tsx | 459 | 13 |
| session/GhostRows.test.tsx | 406 | 20 |
| subagents/StopSubagentSheet.test.tsx | 403 | 16 |
| session/sessionFacts.test.ts | 402 | 23 |
| session/findInSession.test.ts | 382 | 17 |
| reader/DocumentChip.test.tsx | 379 | 16 |
| subagents/subagentTree.bootGeneration.test.ts | 378 | 7 |
| session/sessionMessage.test.ts | 375 | 12 |
| voice/voiceClient.test.ts | 366 | 10 |
| subagents/sessionActivityBinding.test.ts | 346 | 7 |
| session/ApprovalDock.test.tsx | 345 | 16 |
| session/sessionState.test.ts | 338 | 18 |
| reader/shareDocumentNative.files.test.ts | 337 | 10 |
| reader/documentReferences.test.ts | 298 | 17 |
| reader/FilesSheet.test.tsx | 291 | 10 |
| subagents/activityList.test.ts | 284 | 12 |
| session/CommandsSheet.test.tsx | 282 | 12 |
| subagents/stopRequests.test.ts | 265 | 18 |
| session/SessionTitle.test.tsx | 254 | 15 |
| sessionResume.test.ts | 239 | 1 |
| subagents/sessionActivityTestUtils.ts | 239 | helper |
| reader/documentBlocks.test.ts | 227 | 21 |
| sessionDeletion.test.ts | 226 | 11 |
| session/sessionMenu.test.ts | 219 | 17 |
| reader/documentSource.test.ts | 218 | 13 |
| reader/shareDocumentNative.test.ts | 213 | 6 |
| session/useFleet.test.tsx | 210 | 8 |
| session/liveEndFollow.test.ts | 205 | 20 |
| subagents/subagentTree.test.ts | 191 | 9 |
| session/subagentLine.test.ts | 185 | 14 |
| session/detailLevels.test.ts | 183 | 17 |
| session/errorAction.test.ts | 171 | 8 |
| dev/demoSubagents.test.ts | 163 | 6 |
| sessionDeletionNavigation.test.ts | 158 | 6 |
| reader/sessionDocuments.test.ts | 155 | 5 |
| session/sendAction.test.ts | 152 | 11 |
| session/sessionActivityLeases.test.ts | 126 | 2 |
| subagents/useShellJobOutput.test.tsx | 124 | 5 |
| session/LiveSessionTitle.test.tsx | 124 | 4 |
| subagents/ShellJobRowView.test.tsx | 120 | 6 |
| session/FindBar.test.tsx | 118 | 9 |
| session/askDockCopy.test.ts | 114 | 11 |
| session/fleetOrder.test.ts | 109 | 10 |
| voice/voicePresentation.test.ts | 104 | 8 |
| session/QuestionHistory.test.tsx | 93 | 5 |
| reader/OutlineSheet.test.tsx | 92 | 2 |
| reader/shareDocument.test.ts | 88 | 8 |
| session/FloatingStack.test.tsx | 85 | 5 |
| reader/documentChanges.test.ts | 82 | 7 |
| session/quietClock.test.tsx | 77 | 5 |
| session/BackButton.test.tsx | 76 | 6 |
| session/NextCapsule.test.tsx | 75 | 4 |
| reader/openDocument.test.ts | 72 | 2 |
| session/returnToSession.test.ts | 71 | 4 |
| reader/documentSummaries.test.ts | 70 | 3 |
| voice/wakeTrials.test.ts | 68 | 6 |
| session/SessionNotice.test.tsx | 68 | 6 |
| session/notificationLine.test.ts | 67 | 3 |
| session/sessionRestart.test.ts | 65 | 4 |
| session/NotesBar.test.tsx | 65 | 4 |
| reader/reviewMessage.test.ts | 62 | 5 |
| deviceStorage.test.ts | 62 | 4 |
| reader/ReaderBlock.test.tsx | 62 | 2 |
| session/composerSlot.test.ts | 58 | 9 |
| subagents/useCoordinatorState.test.tsx | 56 | 2 |
| session/fleetTestUtils.ts | 56 | helper |
| session/LogViewer.test.tsx | 55 | 5 |
| session/sendAction.recovery.test.ts | 52 | 4 |
| session/HarnessDiagnosticDetails.test.tsx | 49 | 3 |
| session/confirmShutDown.test.ts | 49 | 2 |
| session/disclosureKeys.test.ts | 47 | 3 |
| session/bottomStack.test.ts | 47 | 1 |
| session/useComposerDraft.test.ts | 46 | 3 |
| session/DockBody.test.tsx | 46 | 3 |
| subagents/nativeStopRequests.test.ts | 46 | 2 |
| subagents/transcriptTreeTarget.test.ts | 36 | 3 |
| session/NewContentPill.test.tsx | 31 | 3 |
| session/ExpandedEditor.test.tsx | 31 | 1 |
| subagents/SubagentBar.test.tsx | 30 | 2 |
| subagents/SubagentStrip.test.tsx | 27 | 2 |
| session/titleSwipe.test.ts | 24 | 2 |
| subagents/stopOffer.test.ts | 20 | 1 |
| session/composerFocus.test.ts | 20 | 1 |
| session/format.test.ts | 19 | 2 |
| dev/demoToolFamilies.lazy.test.ts | 18 | 1 |
| session/pendingQuote.test.ts | 17 | 2 |

## Findings

### 1. sessionControls.test.ts spells out six to eight positional constructor arguments 62 times (duplicate-helpers, high, about -280)
- **Where:** sessionControls.test.ts:124-2123; the service boundary fixture ends at :122.
- **Evidence:** `grep -c "new SessionControls("` gives 62 across 71 test calls. Most pass no-ops for everything but one or two arguments (`async () => {}, () => {}, () => true, () => null, () => true`), so the argument under test is hard to see. `const ready = true` at :1061 and :1941 is a constant standing in for a transport that never changes.
- **Fix:** file-local `controlsWith(actions, { refresh, stopped, current, settings, canMutate, catalog, facts })` with the no-ops as defaults. Convert mechanically; delete no test in that PR.

### 2. sessionControls.test.ts repeats the same scenarios per setting (duplicate-tests, medium, about -220)
- **Where:** sessionControls.test.ts:11, :325, :1126, :1154, :1182 (acknowledged write, failed read); :1454, :1483, :1511 (vision write outcomes); :1581-:1752 (nine record/read/retire tests).
- **Evidence:** the last group all do `record(...)`, `reads += 1`, `retirePublished()`, then check `unread()`; they differ in the three getters and the expected value. `:1126` and `:1182` run the same acknowledged pick with a failed read and check different outputs.
- **Fix:** three tables: acknowledged-write rows (method, value, expected `unread`), vision-outcome rows, and retirement rows (setting, record, projected value, running, read started before or after, expected). Keep every row and its comment as the row name.
- **Survivors:** each row keeps its own branch. Seed: retire during a running turn; retire with no newer read; drop the second write's fence; ignore the acknowledged value on read failure.

### 3. Retirement scenarios are proved again at the store level, one with the identical title (duplicate-tests, medium, about -70)
- **Where:** session/nativeConversationSessions.test.tsx:213, :288, :324; sessionControls.test.ts:1581, :1228, :1606.
- **Evidence:** "keeps an unanswered model write that a read during a turn cannot answer" exists at nativeConversationSessions:324 and sessionControls:1606. The store-level copies do prove something else: that the entry wires `projected`, `running` and the read count from the real store.
- **Fix:** fold the store-level cases into one `it.each` named for the wiring. Do not delete them.
- **Seed:** pass a constant `running` or a constant read count at the entry; a table row must fail.

### 4. ReaderScreen and ReaderComments carry the same 200-line harness (missing-kit, high, about -200)
- **Where:** reader/ReaderScreen.test.tsx:42-270, reader/ReaderComments.test.tsx:28-235; pieces again at reader/ReviewSheet.test.tsx:44-110, reader/DocumentChip.test.tsx:28-59, reader/FilesSheet.test.tsx:20-72, reader/useDocument.test.tsx:31.
- **Evidence:** the hoisted `alerts`, `menus`, `sheetNavigation` and `stack` blocks, `PLAN`/`OLDER`/`PATH`/`KEY`, `storage()`, `threadRead`, the fetch stub, `navigationDouble` and the start of `mount` match. Differences: ReaderScreen records markdown, identity listeners and shares.
- **Fix:** `reader/readerScreenTestHarness.tsx` holding the mocks, state and `mount`. The mock-in-an-imported-module pattern already works here (`conversationPlatform.testkit.tsx`). Also fold ReaderScreen's `memory.left(KEY, {...})` literal (:529, :557, :590, :608, :745) into `leftAt(...)`.
- **Risk:** hoisting. Move one file first and compare the test inventory.

### 5. Native mocks the setup file already provides are written again (missing-kit, medium, about -170, cross-cutting)
- **Where:** `vitestSetup.ts` and `renderNative.testkit.tsx:182` are the owners.
  - Safe area `{ SafeAreaView }`: session/useFindInSession:21, StepEvidence:15, Composer:23, LogViewer:11, ExpandedEditor:7, reader/ReaderBlock:14.
  - `TextInput`/`Image` overrides equal to the default: ReaderScreen:75-76, ReaderComments:55-56, ReviewSheet:46, ActivityScreen:47, activityHistory:37, StopSubagentSheet:40.
  - `expo-sqlite/kv-store`: ActivityScreen:64, activityHistory:48, useFindInSession:33 (none of the three reads its map in a test).
  - `expo-sqlite` `{ openDatabaseSync: vi.fn() }`: nine files (ReaderScreen:134, ReviewSheet:55, ReaderComments:102, localQueuedGhosts:36, useFindInSession:32, sessionMessage:16, sessionActivityLeases:7, StopSubagentSheet:49, useCoordinatorState:13).
  - The same nine-line `expo-secure-store` studio profile: ReaderScreen:124, ReaderComments:92, useDocument:31, DocumentChip:39, FilesSheet:39.
- **Evidence:** 48 slice files mock `react-native`; 27 of them add nothing to `nativeModuleMock()` (16 one-line, 11 as a spread).
- **Fix:** delete the redundant overrides first. Then put the plain `react-native` and `expo-sqlite` defaults in `vitestSetup.ts`; a suite's own `vi.mock` still replaces them. Keep a local kv-store mock where the test clears or fails it (StopSubagentSheet:50 and :185, useFleet:15 and :75, nativeStopRequests:8). useFindInSession's mock also has a `default` export that the setup fake lacks, so check that import before deleting it.
- **Risk:** a setup-level `react-native` mock reaches suites that import the real module; that needs a full mobile-native run, which this audit did not do.

### 6. Map-backed storage is hand-written beside `memoryStorage()` (duplicate-helpers, medium, about -65, cross-cutting)
- **Where:** ReaderScreen:173, ReaderComments:127, ReviewSheet:108, DocumentChip:59, FilesSheet:72, ReaderBlock:19, readerPosition:21 and :551, NotesSheet:95, nativeConversationSessions:772.
- **Evidence:** ten copies of get/set/remove over a `Map`. `syncStringStorageTestUtils.ts` exists for exactly this and has nine test importers. A grep finds `getItemSync` implemented or called in 54 mobile-native test files, some of them deliberate failure doubles.
- **Fix:** import `memoryStorage`. Leave the throwing doubles alone.

### 7. The 13-key capabilities object is retyped in 13 slice files (duplicate-helpers, medium, about -140, cross-cutting)
- **Where:** sessionControls:68, sessionResume:27, nativeConversationSessions:32, useOlderHistory:40, SessionInfoSheet:49, ModelSheet:571, ReviewSheet:84, StopSubagentSheet:67, sessionMessage:17, ghosts:14, sendAction:6, sendAction.recovery:9, localQueuedGhosts:267.
- **Evidence:** 29 test files under mobile-native/src set `changeVisionModel` with a literal. `ALL_TRUE_CAPS` is at conversation/state/conversationTestUtils.ts:26. A new capability means editing every one.
- **Fix:** add a send-only twin (`send: true`, the rest false, as SessionInfoSheet's `NONE` is) next to `ALL_TRUE_CAPS` and spread from the two. Where a full `Thread` is built, use `wireThread` or `makeThread`.

### 8. Delegate and activity-tree builders are redeclared per file (duplicate-helpers, medium, about -90)
- **Where:** `EvenerDelegateInfo`: session/notificationLine:12, subagentLine:21, sessionState:29, trayLine:37, SessionHeader:240. Activity tree: subagents/ActivityScreen:77-100, ShellJobScreen:36-85, subagentTree:6-25, stopRequests:7, subagentModel:58-71.
- **Evidence:** these are two different types, so two builders, not one. Within each family the fields match apart from ids and timings.
- **Fix:** `delegateInfo(over)` and `activitySession`/`activityDelegate` in `subagents/sessionActivityTestUtils.ts`; the files keep thin local presets such as `failedOne`.

### 9. VoiceControls.test.tsx builds the whole native port six times (missing-kit, medium, about -210)
- **Where:** voice/VoiceControls.test.tsx:16-93, :161-216, :282-332, :397-431, :463-505, :526-571; voice/voiceClient.test.ts:7-85 has its own `state` and `device()`.
- **Evidence:** six 11-method `NativeVoicePort` literals, six `VoiceSnapshot` literals of 12 to 13 fields, five identical `button` finders, four copies of the grant body, seven targets.
- **Fix:** `voice/voiceTestUtils.ts` with `voiceSnapshot(over)`, `nativePort(over)`, `voiceTarget(over)` and `grant`; use the testkit's `pressable`. voiceClient.test.ts is the third real caller family.

### 10. useFindInSession.test.tsx repeats its rows and its hook arguments (duplicate-helpers, medium, about -150)
- **Where:** session/useFindInSession.test.tsx:80 and :475 (the argument object, about 30 lines each); quiet-yield notices at :136, :146, :198, :279, :319, :356; `makeQuiet` at :382 and again at :428.
- **Fix:** lift `makeQuiet` and add `quietGroup(id, entries)`; one `findArgs(over)` for both harnesses. All nine tests stay: each opens a different combination of group, member and thought.

### 11. ActivityScreen.test.tsx pastes literals and mounts its helpers already cover (duplicate-tests, medium, about -150)
- **Where:** subagents/ActivityScreen.test.tsx:436-600, :770-812, :1120-1160, :1190-1222.
- **Evidence:** the 16-line "solo" delegate appears at :498, :543 and :1120. The disconnect render at :467 is written out just above the `disconnect()` helper at :479. Seven tests assert `notices()` after a different read outcome.
- **Fix:** `soloDelegate(over)`; one emptiness table with kind, delegates outcome, jobs outcome, dropped connection and expected notice. Drop the `"No subagents yet."` and `"No shell jobs yet."` assertions (:442, :454, :1199, :1210, :1221), which sit beside `notices() == ["empty"]`.
- **Seed:** make Agents emptiness read the jobs collection's state; clear the tree on disconnect.

### 12. activityHistory.test.tsx runs React Native's private source through `node:vm` (flaky-risk, medium, about -20)
- **Where:** subagents/activityHistory.test.tsx:333-372; used at :454, :544, :571, :582, :605, :616, :637, :674.
- **Evidence:** it reads `node_modules/@react-native/virtualized-lists/Lists/VirtualizedList.js`, cuts out `_maybeCallOnEdgeReached` by string offsets and calls it on hand-built private fields. A React Native upgrade that renames or reformats that method fails eight tests with "installed native edge method not found" and no product change.
- **Fix:** a small local latch that calls `onEndReached` once per content length, which is the platform behavior these tests need. The four demand-retirement tests (:568, :579, :600, :613) share `heldSecondPage` and can be a table.
- **Risk:** the local latch no longer notices a real change in React Native's rule. That needs a device check at upgrade time. Jesse may prefer to keep the current trade.

### 13. Tests that duplicate a neighbour exactly (duplicate-tests, low, about -75)
| Delete | Survivor | Why |
|---|---|---|
| session/trayLine:344 | trayLine:333 | Same two items; `statedIntentOf(blank) ?? described.description` evaluates to the literal at :333 |
| readerPosition:244 | readerPosition:334 | Same rows and anchor; the survivor's first assertion |
| readerPosition:490 | readerPosition:466 | Same throwing read, one save, `writes` is 0 |
| reader/markdownFileReferences:571 | markdownFileReferences:575 | Same trigger; the survivor pins both cells |
| session/SessionInfoSheet:478 | SessionInfoSheet:490 | Same setup; move the text check into the alert assertion |
| session/Composer:196 | Composer:241 | See below |
- Composer:196 checks `minHeight` is 44 when the draft may not rest, but Composer.tsx:99 gives 44 resting or open at normal text size (Composer:107 asserts that), so it cannot fail for `mayRest`. Composer:241 fails if `mayRest` is ignored.
- **Seeds:** accept blank intents; match an anchor by nearest position; write after a failed read; drop the escaped pipe; drop the alert role; `resting = !focused`.

### 14. Pixel, font and spacing assertions (over-testing, medium, about -170)
- **Where:** ReaderScreen:478, :553; ReaderComments:357; ReviewSheet:254; NotesSheet:221, :226, :362, :585, :593; SessionInfoSheet:225, :243, :255, :264, :276, :561; SessionHeader:109, :187, :275; Composer:82, :247, :457; StepEvidence:209. `keyboardDismissMode` is asserted in five files: ActivityScreen:290, NotesSheet:236, ReviewSheet:251, ReaderComments:304, StopSubagentSheet:229.
- **Evidence:** for example `fontSize: 17, lineHeight: 25, borderRadius: 12`. docs/developing-evener/web-testing.md says small visual tweaks get no automated unit test.
- **Fix:** delete the pure style tests and trim style clauses from mixed ones. Keep color that carries state (failed, attention, diff add and delete), 44pt hit targets, large-text clipping (SessionHeader:199, Composer:122-183) and VoiceOver hiding.
- **Note:** several cite a bug seen on the simulator (one-line Send review, the comment pill over text). A style assertion cannot see layout; if those matter they belong in a simulator check. Jesse should see that list before it goes.

### 15. Displayed wording used as the oracle (weak-oracle, medium, about -40)
- **Where:** VoiceControls:105, :240, :257, :261, :366-393, :456-459, :522; SessionInfoSheet:475, :541, :679; QuestionDock:386, :394, :404, :414, :423 ("Options shown"); SessionHeader:133; ghosts:73, :90, :186, :217-221, :228, :344; ActivityScreen:424-425.
- **Evidence:** a regex count of string-literal `toBe`/`toContain` checks containing a space gives 45 in ActivityScreen, 23 in trayLine, 18 in QuestionDock and 13 in VoiceControls. That count includes fixture text, so it is an upper bound. SessionInfoSheet:475 is a negative check on one sentence and passes if the sentence is reworded.
- **Fix:** assert existing structure: markers, `state`, `kind`, alert button roles. Voice needs one `voice-status` marker carrying the presentation kind. For formatter outputs (trayLine, sessionFacts) keep the values and compare against the formatter for the words. QuestionDock and ghosts already do this in places (`state`, `buttons`).

### 16. Review-round labels in test names (organization, low, 0)
- **Where:** session/sessionNotes.test.ts (23 lines with "RoboRev" or a round number, for example :205, :289, :365), session/NotesSheet.test.tsx (5), session/composerSlot.test.ts (1), reader/markdownFileReferences.test.ts:279, :311, :317, :331, :339, :357, :369, :382, :571, :575 ("I1", "I2", "I3", "R1", "review span regressions").
- **Evidence:** AGENTS.md: "No test file or test name carries a sprint, round, pass, or coverage-percentage label."
- **Fix:** strip the labels; the rest of each name already states the behavior.

### 17. sessionNotes.test.ts draft-cleanup cases want one table (duplicate-tests, low, about -70)
- **Where:** session/sessionNotes.test.ts:161, :279, :303, :317, :333, :381, :569, :580.
- **Evidence:** each types a value, lets the hub catch up to it, triggers one event (flush, dispose, sync, blur, settle) and checks the phase and that `evener.native.note-draft.hub-1` is gone. :333 and :580 are the same sequence (hub "A", edit, hub catches up, flush); :333 also checks the snapshot.
- **Fix:** table over trigger and starting phase; delete :580, survivor :333. Name the key once.
- **Seed:** remove the draft-forget call from each trigger in turn; its row must fail.

### 18. useOlderHistory.test.tsx repeats its opening steps (duplicate-helpers, medium, about -120)
- **Where:** session/useOlderHistory.test.tsx:117-181, :185, :193-275 and onward.
- **Evidence:** 35 `await vi.advanceTimersByTimeAsync` calls, each in its own `act` wrapper, though `advanceFakeTimers` exists at conversationScreenTestUtils.tsx:10. `openedReader()` is defined at :185, after three tests that write it out. The three abandoned-render tests (:117, :154, :253) differ only in which input the abandoned render swaps.
- **Fix:** use `advanceFakeTimers`; move `openedReader` up; one table for binding, service and store. Keep all three rows: each guards a different committed value.

### 19. ModelSheet runs 12 full refusal scenarios where 5 cover the same ground (slow, low, about -5)
- **Where:** session/ModelSheet.test.tsx:548-653, :669.
- **Evidence:** four actions times three text scales, three attempts each, all through a real service. `fontScale` only sets the window double, no assertion reads it, and the comment in the test says it does not simulate UIKit geometry. :669 already covers layout at the three scales.
- **Fix:** run the four actions at scale 1 and one action at 3.1.
- **Seed:** skip the scroll-to-error for one action; make the retry stay disabled.

### 20. StepEvidence and transcriptRows setup repeats (duplicate-helpers, low, about -90)
- **Where:** session/StepEvidence.test.tsx:223, :242, :262, :288, :312, :335, :360; session/transcriptRows.test.ts:621, :640, :667, :675, :683.
- **Evidence:** seven `activityDetail({ id, turnId, type, text, toolName: "notes_agent_set", ... })` literals followed by the same step and render; `const texts = (steps) => runSummary(steps).parts.map(...)` declared five times over five one-topic describes.
- **Fix:** `notedStep(over)`; lift `texts` and make the five describes one table.

### 21. `service surface` tests what the compiler checks (over-testing, low, about -37)
- **Where:** session/nativeConversationSessions.test.tsx:497-533.
- **Evidence:** the only assertions are `typeof service[action] === "function"` for methods already typed on `NativeConversationService`; `requiresFullService` reads the fields and discards them.
- **Fix:** delete both. **Survivor:** `tsc` for the shape. Before deleting, confirm in the PR that a screen test drives at least one of the full-service actions through an attached entry; I did not trace that.

### 22. A failed or offline ACP permission choice has no test (coverage-gap, medium, about +35)
- **Where:** session/ACPPermissionDock.tsx:19-33, :40; mounted at screens.tsx:4057. The only test found is ConversationScreen.notesAndBottomBar.test.tsx:2585 (outside this slice).
- **Evidence:** that test sends one option successfully. A search for `ACPPermission` and `acpPermission` in test files finds nothing else. Untested: the catch branch that shows the error and re-enables the options, the guard against a second press, and `decide={null}` while disconnected. If `setSent(false)` were lost, a refused choice would leave the session blocked until the dock remounts.
- **Fix:** `session/ACPPermissionDock.test.tsx` with three cases: rejection shows the alert and allows a retry, two presses send once, no `decide` disables every option. Assert roles and calls, not wording.

### 23. File placement and small splits (organization, low, about -30)
- **Where:** session/sendAction.recovery.test.ts (52 lines) and sendAction.test.ts; sessionControls, sessionResume, sessionDeletion, sessionDeletionNavigation and readerPosition at the `src` root; local `deferred` at nativeConversationSessions:104, sessionResume:67 and reader/documentSummaries:32.
- **Evidence:** sendAction.recovery repeats the caps and session builders, and its resume and send cases (:33, :43) repeat the resume and idle cases in sendAction.test.ts. Its `nativeSendQueueRecovery` mapping and the cold-harness test (:48) are unique. `@evener/appwire-client/testing/deferred` already exists.
- **Fix:** fold the unique cases into sendAction.test.ts; import `deferred`. Leave the root files where their source files are.
- **Leave split:** the two shareDocumentNative files (one records requests, the other uses real files) and subagentTree.bootGeneration.

## Looked at and left alone
- The "asks before losing..." tests in the Review, Stop, Comment and Session info sheets each prove their own wiring.
- localQueuedGhosts runs each case on rows and on the sheet. Those are separate renderers with separate gesture and dismissal code.
- readerPosition's failed-storage cases other than :490 each pin a different repository method.
- No product defect was found. No flake was observed or reproduced; finding 12 is an upgrade hazard.

## Recommended sequence
1. Exact duplicates and labels (13, 16, 21), with the listed mutations.
2. Adopt kits that already exist (5's redundant overrides, 6, 7, and `deferred` from 23).
3. The ACP permission test (22).
4. One PR per harness: reader (4), voice (9), find (10), older history (18), activity (8, 11).
5. sessionControls in two PRs: the builder (1), then the tables (2, 3).
6. Style and copy (14, 15) after Jesse has seen the simulator-bug list.
7. Setup-level `react-native` default (rest of 5) last, with a full mobile-native run.
8. The remainder (12, 17, 19, 20, 23).

Overlapping estimates (ReaderScreen storage is counted in 4 and 6, for example) mean the total is less than the sum.

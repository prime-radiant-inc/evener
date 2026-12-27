# web-session-rest-composer-2: composer, ask dock, attachments and Find tests

Scope: 66 files, 29,704 lines. Paths below are relative to `cmd/evener-hub/frontend/src/panes/session/`; `C/` is `composer/`.
Nothing was run. Every net figure is an estimate in lines.

## Assessment

The suite is mostly behavior tests through real stores, real fake-indexeddb storage and a scripted `FakeClient`. No `vi.mock(`, `.skip`, `.todo` or `.only` appears in the slice. The weight is setup: copied harnesses, fixtures, lifecycle hooks and hand-built IndexedDB holds. The weak spots are assertions that cannot fail (v1 draft key, copy no production file contains, one `expect` with no matcher), absence proved by real sleeps (about 6 seconds in `useFindInSession.test.tsx` alone), and tests that pin exact copy against the repo's own rule. No product defect found.

## Read coverage

- In full (some without imports): find/useFindInSession, find/findNotifications; C/Composer.submit, .slash, .resume, Composer.test; C/askDock/AskDock, AskQuestionCard, askDockTestUtils; C/composerTestUtils; C/queue/pendingTurnsStore, .readCount, .edge, queue/testing/*; C/attachments/useAttachments; C/CurrentWork, composerFocus, quoteInsert, controlTooltips, submissionAvailability, useInlineStopReady, stoplessComposer, retainedComposer, draftUUID, selection; index, liveness, threadTitle; testing/imageEncoding, mobileViewport (+test), composerSource.
- Most or part: C/Composer.recovery, .recoveryRetarget, askDockStore, sourceState, encodeImage, draft.test, SkillEditor, useComposerActions, skillDocument, recovery/recoveryDraft, RepoLocation, submitProtocol, builtinCommand; find/findHits, findToolCalls, findThoughtsActions, findSystemNotices, findSteersMemory, findMarks; tokenFlood, markSeen, sessionTestUtils.
- Test names only: C/repoRemote, attachments/clipboard, ImagePickerInput, AttachControl; find/FindBar; useConversationIdentity.
- Not opened: testing/editor.ts, editorGeometry.ts, activityDiscovery.ts, committedConversation.ts, CommittedSession.tsx.

## Inventory (lines)

| Area | Files | Lines |
|---|---|---|
| Composer.{test,submit,slash,recovery,resume,recoveryRetarget} | 6 | 7,668 |
| find/ | 9 | 6,160 |
| askDock/ | 4 | 2,883 |
| queue/ | 5 | 2,487 |
| attachments/ | 5 | 2,463 |
| sourceState, SkillEditor, skillDocument, useComposerActions, draft, recoveryDraft | 6 | 4,597 |
| Everything else (small units, kits, tokenFlood, markSeen) | 31 | 3,446 |

## Findings

### 1. Four v1 draft-key assertions cannot catch a leftover draft (medium, net 0)
C/Composer.submit:164, :836, C/Composer.slash:1179 (and out of slice C/Composer.integration:1629) assert `localStorage.getItem("evener.composer.draft.v1.<ref>")` is null. `writeComposerDraft` (C/draft.ts:265-285) stores under v2 and removes v1 on every successful write, so v1 is null whether or not the draft was cleared.
- Do: assert `readComposerDraft(ref)` equals the empty draft.
- Mutation: skip the draft clear after a committed submit. The old lines pass; the new ones must fail. If one fails on current code, that is a product bug to report.

### 2. Negative assertions on text no production file contains (medium, about -10)
C/Composer.submit:233, :1332, :1355, :1356 look for "reload before retrying", "accepted...view didn't update", "Recovery drafts", "Recovered message"; each phrase matches only its own test in frontend `src` and `appwire-client/typescript`. C/Composer.resume:225 and :324 look for a "Resume session" button; that string occurs in 18 test lines (2 here, 13 in Session.recovery, 3 in Session.resume) and no production file.
- C/sourceState.test:1091 is `expect(source.persistDraft(text));`: no matcher, on a function returning void (C/sourceState.ts:200).
- Do: delete them, or assert the state meant (no error toast, no recovery row, the sole textbox check that 1354 already makes). Make sourceState:1091 a plain call.

### 3. Absence proved by real sleeps (high, about 0)
find/useFindInSession: 491 (60 ms), 900 (1700), 1020 and 1033 (50), 1096 (100), 1122 (80), 1612 (2000), 1908, 2170, 2178, 2420 (40), 2186 (2000). C/askDock/askDockStore: 785 (60), 803 (40), 903 (100). C/Composer.recoveryRetarget: 389, 470 (150). C/Composer.test:1571 (50).
- Three sleeps wait out `SETTLE_WINDOW_MS = 1500` (find/useFindInSession.ts:163) and cost 5.7 s together.
- askDockStore 785/803/903 are positive waits: they sleep and then assert, so a slow host fails them. Replace with `waitFor` or the hydrator's own completion.
- Do: fake `setTimeout`/`clearTimeout`/`requestAnimationFrame` for the settle-window cases and advance past the window; for recoveryRetarget use `flushPendingTurnsProjectionForTests` plus a fake-clock advance.
- Risk: fake-indexeddb schedules on real tasks; fake named timers only. `useTestDrivenFakeTimers` exists in `src/testing/fakeTimers.ts`.

### 4. The real-renderer Find harness is copied four times (high, about -280)
find/findToolCalls:29-148, findThoughtsActions:26-196, findSystemNotices:29-145, findSteersMemory:33-137 each declare FakeHighlight, registry, rangeRect, painted, turn, modelOf, a 47-line Harness, bar/count and the Highlight/CSS/Range hooks. findMarks:14 has a fifth FakeHighlight.
- Do: `find/findTestHarness.tsx` exporting `FindRowHarness`, `installFindHighlights()`, `painted`, `bar`, `count`, `turn`, `modelOf`. Scope is a prop. Keep `resetFindRevealForTests` and `resetMermaidRenderStateForTests` in the shared reset for all four.
- No test is removed. findHits and these files are complementary: findHits checks which hits exist, these check the words are on screen.

### 5. useFindInSession.test.tsx is 2,590 lines over two subjects (medium, about -60)
Lines from 1284 use `HydrationHarness` and a real `BodyHydrator`; the rest use `Harness`/`ScrollHarness`.
- Do: move the hydration tests whole to `useFindInSession.hydration.test.tsx`, proven with `scripts/ops/test-inventory.sh`. Share the row block repeated in `Harness` and `ScrollHarness`.
- Five popout tests (521, 584, 629, 663, 700) and FindBar:33 hand-build an iframe. `appendPopout` (`widgets/internal/popoutTestUtils`) already exists and liveness.test.tsx uses it. Adopt it and remove the frame with `onTestFinished`; today it leaks if an assertion fails.
- `hydratorClose()` (2588) only clicks a button; rename it.

### 6. IndexedDB read holds are hand-built eight times in one file (medium, about -110)
C/queue/pendingTurnsStore: 182, 235, 275, 326, 405, 465, 1115, 1580 each spy on `IDBObjectStore.prototype.getAll`, filter by store, hold the event, and hand-roll a "reached" promise. C/Composer.integration 1308 and 1482 and Session.recovery 431 do the same.
- Do: `holdStoreReads(store, {first?: boolean})` beside `holdIndexedDBEvent` in `stores/testing/stalledIndexedDB.ts`, returning `{reached, holds, release, restore}`.
- 387-430 and 449-490 are one body with a per-ref or all-targets refresh: make a `test.each`. Mutations: skip invalidation in the ref branch, then in the all-targets branch; each row must fail alone.
- 318, 381 and 446 drain startup discovery by looping `setTimeout(0)` 20 times. Await a signal instead; the comment at 313 says that scan is untracked by projection work, so tracking it is the root fix.

### 7. Durable-row fixture written out about 30 times (medium, about -230)
`enqueueIntent({` appears 16 times in pendingTurnsStore and 13 in sourceState, usually the same `{targetRef, method, payload.input, attachments: [], optimisticDisplay}` with one text. In sourceState it is followed by `transferToRecovery`, `getRecovery` and `throw new Error("missing recovery fixture")`. `seedRejectedRecovery` (C/composerTestUtils:139) already does this.
- Do: adopt `seedRejectedRecovery` in sourceState where the default thread id is not asserted; add `enqueueText(storage, text, overrides)` for pendingTurnsStore, absorbing `allocatePendingRow` and `enqueueRejectedSend`. Move `pendingTurnsStore.edge.test.ts` (one test) into the main file.
- Risk: the helper stamps an owner and thread id; leave rows asserting on ownership explicit.

### 8. Composer lifecycle hooks copied seven times (medium, about -140 for this slice)
The comment "useCommandCatalog is module state the same way" sits in Composer.submit:133, .slash:72, .recovery:138, .resume:71, Composer.test:1387, plus .attachments:71 and .controls:83. It says the catalog is "entirely unused by every OTHER test in this file", which is false in the slash file. In Composer.test the hooks sit below most of the tests.
- Same work as composer-1 finding 6; do it once (`installComposerSuite()` in composerTestUtils). Count the lines there or here, not both.

### 9. iPhone share tests repeat a native-host setup eight times (medium, about -130)
C/Composer.test: 862, 929, 1027, 1053, 1109, 1151, 1188, 1236 repeat path replacement, the userAgent spy, the `ReactNativeWebView` stub and cleanup. The `sharePlaced` message filter is repeated too (1049, 1088, 1095, 1104, 1146, 1232, 1275).
- Do: move to `Composer.share.test.tsx` with `installNativeShareHost(path)` returning `placed()` and `deliver()`. No test removed.

### 10. Resume-fence tests are tables written longhand (medium, about -140)
C/Composer.resume 607, 639, 668, 701: same mount, held resume, typed text, chord, one `thread/resume`, no `turn/start`. Only status, capabilities and authority vary; 701 also checks no `turn/queue`. 820, 839, 859, 890: a typed built-in refused, varying command, forbidden method, queue and an Escape press.
- Do: two `test.each` tables carrying the status, capabilities and forbidden methods; the second check becomes `turn/start` and `turn/queue` for all rows. Keep 911.
- Mutation: arm no obligation for one status; only that row fails.

### 11. Composer.submit and Composer.slash near-duplicates (low, about -150)
- submit:945 ("a wide composer") uses 913's mount and sets no width. Move its two extra checks (Send enabled, Stop not aria-disabled) into 913 and delete it.
- submit:360 and :381 differ only in `mountColdResumedThread("closed")`: table.
- slash:1048 and :1065: move the listbox and active-option checks into 1065. About eight slash tests (871-1065) repeat the catalog setState plus mount: one helper.
- slash:93 on is a comment about a deleted test; delete it.
- Mutation: stop clearing `aria-activedescendant` on Escape; 1065 must fail.

### 12. An empty rejected drain is tested twice (low, about -20)
C/Composer.recovery:734 and C/Composer.test:747 seed the same row. Unique to 734: no active recovery, no persistence, reason shown. Unique to 747: row kept, Edit offered, caret after typing.
- Do: fold 747's checks into 734. Mutation: let mount restore activate an empty row.

### 13. AskDock duplicates and a misnamed test (medium, about -110)
C/askDock/AskDock: 229 (Escape) is contained in 1327; 256 repeats 426's action and 426 asserts more; 585 and 601 differ by metaKey/ctrlKey; 786, 890, 902, 914 are one negative-key table.
- Those four wait one `setTimeout(0)` and then check no `turn/start` was called. The positive tests (585, 601) await a durable write before checking, so a wrongly accepted key may not have reached the wire yet. Have the table call `flushPendingTurnsProjectionForTests` and assert the durable outbox is empty.
- 1180 is named "a dock row remount never re-announces" and never remounts. Make it unmount and remount AskDock and check the region is unchanged, or delete it.
- Mutations: install an Escape handler (1327); announce from the row on mount (1180, rewritten).

### 14. Ask-dock fixtures copied between two files (medium, about -90)
`testThread`, `readResponse` and `startTurn` are in AskDock:30-99 and askDockStore:37-107. `ackAskUserCallWith` (askDockStore:125) duplicates `ackAskUserCall`, which already takes `questions`. The AskDock `startTurn` ignores its ref: it sends `ref: "ref-1"` (AskDock:~92) while the thread is `ref_a`.
- Do: move all three to `askDockTestUtils.ts` with the ref honored. Confirm the AskDock tests still pass with the right ref.

### 15. Local thread fixtures beside the shared one (medium, about -170, cross-cutting)
C/composerTestUtils:59, sessionTestUtils:20, AskDock:30, askDockStore:37, pendingTurnsStore:58, pendingTurnsStore.readCount:36, recoveryRetarget:~43, builtinCommand `seedThread`, useComposerActions `setup`. `src/threadTestUtils` exports `testThread` and `ALL_CAPABILITIES`.
- Do: wrap the shared fixture. Differences to keep explicit: composerTestUtils uses `queue: false` capabilities; the shared one defaults `mutationStateAuthoritative: true`, which sessionTestUtils and the ask-dock copies omit.

### 16. Decode stubs in six variants, some never restored (medium, about -110)
C/composerTestUtils `installCanvasStubs`, `installStalledDecodeStub`, `installGatedDecodeStub` assign canvas, Image and URL globals with no restore. C/attachments/useAttachments:71-150 adds four more classes. `testing/imageEncoding.ts` has a controlled one built on spies that restore.
- Do: one `installImageDecode({mode: "settle" | "stall" | "fail" | "controlled"})` in `testing/imageEncoding.ts`, on `vi.spyOn`/`stubGlobal`. Leave encodeImage.test.ts alone; it probes canvas calls.
- Risk: useAttachments also spies on `encodeImage`; the helper must not wrap it twice.

### 17. useAttachments allocates about 130 MB of real bytes to test size limits (medium, about -20)
C/attachments/useAttachments: 566 (25 MB+1), 1238 (10 MB), 1283 (26 MB), 1608 (8 x 9 MiB) use `makeFile`, though `makeSizedFile` (same file) exists so "a budget test never allocates the megabytes it is only counting".
- Do: use `makeSizedFile`. 560 and 1277 are both the over-25-MB refusal: keep 1277 (text unchanged, no tile, named file, no encode), delete 560.
- Mutation: remove the pre-decode size check; 1277 must fail. Check that 1602 still counts encoded, not source, bytes.

### 18. Tests that pin exact copy (medium, about -40)
- C/controlTooltips.test.ts (27 lines) matches ten literal labels, and imports `STEER_RECOVERY_FENCED_REASON` from the code under test.
- C/Composer.recovery:546-549 matches two toast sentences although `reason` exists on toasts (C/submitProtocol test, recoveryRetarget end). :1144 matches a console sentence naming "kata 5gdv".
- C/Composer.slash 442, 483, 484, 867 match "no longer in this session's ... catalog". AskDock:579 matches "1 of 1 question answered" though `answeredCount()` is in the file. AskQuestionCard:146 and :154 check that long-gone controls are absent.
- Do: assert `toast.reason`, the chip's stale state through a data attribute, and `answeredCount()`. For tooltips keep only distinctness: the four Send labels differ, the chord token appears or not. Submit:749 imports the label functions and can check the same way.
- Risk: a data attribute is a small production change; agree on it first.

### 19. CSS class and geometry assertions (low, about -30)
AskDock:146 (`className` contains "outlined"), Composer.test:523 (`statusRowStyles.rowEnd`), CurrentWork:114 (`styles.statusBlocked`; the test above it already checks `data-state`). `style.minHeight` "1lh"/"3lh" in Composer.recovery 1191-1335.
- Do: drop the class checks. Fold 1297 and 1314 into one test of the minHeight rule (rests at one line, three with content, kept through blur and outside click); that inline style is the behavior, so keep it there.

### 20. tokenFlood folds the same 10,000 deltas four times and gates on wall clock (medium, about -45)
tokenFlood 52 and 66 fold the same stream and check the same item; 86 folds it again to assert elapsed under 5000 ms, which tests host load. The header names a bench as the home of timing.
- Do: merge 66's `items` length and turn status into 52, delete 86, and move the pure-reducer block to the reducer's package tests. Drop "Wave-4", "T5c", "R1" and the plan links.
- Mutation: drop or reorder one delta in the overlay fold; 35 and 52 fail.

### 21. Tests of test-only helpers (low, about -30)
testing/mobileViewport.test.ts (17 lines) and C/Composer.recovery:593 (the mount helper settles). The docs list tests of test-only code as deletion candidates.
- Do: delete both. Keep queue/testing/flushPendingTurnsProjection.test.ts: it pins the stall tripwire that turns a hang into one named failure. pendingTurnsStore's "a flush that can never settle trips" covers the same tripwire through `act`, so one of the two could go later.

### 22. History and review labels (low, about -60)
106 lines across the composer, find and session tests mention kata ids, issue numbers or RoboRev rounds. Titles: AskDock:821 "(the round-2 guard's regression)", readCount:157 and :173 "(#4816)", findSystemNotices:177 "(open finding #1)", askDockStore:371 "(kata 99yf)". AskQuestionCard:9-11 and :318-326 are comments about stylesheet tests that no longer exist.
- Do: strip as each file is touched, not as its own PR.

## Recommended sequence

1. Findings 1 and 2: assertions that cannot fail. Smallest diff, only one that may expose a bug.
2. Finding 3: remove real sleeps, starting with the three settle-window waits and askDockStore.
3. Kits: 4 (Find), 8 with composer-1 finding 6, 14 and 15 (thread fixtures), 6, 7, 16.
4. Folds on top of the kits: 10, 11, 12, 13, 17, 20.
5. Splits: 5 and 9. Tests move whole.
6. 18, 19, 21; 22 alongside whatever file is open.

Estimated total: about -1,975 lines, of which finding 8 (-140) is shared with composer-1.

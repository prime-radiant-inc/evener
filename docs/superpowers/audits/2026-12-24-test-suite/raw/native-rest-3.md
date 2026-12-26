# native-rest-3: mobile-native top-level, newSession, sheet, outbox

Scope: 97 files, 31,267 lines under `mobile-native/src`. Paths below are relative to that directory. No tests were run; every duration quoted is a sleep literal in the source, not a measurement. Line deltas are estimates.

## What was read

- **Read in full:** projectedRows, queuedMessageControls (both), newSession, navigationActions, nativePreferences, transcriptPresentation, transcriptDisplayLevels, subagentRows, systemEventRows, toolStepRows, timeline, questionAnswers, providerSignIn, providerSignInRecovery, providerSurface, useNativeMutationRecovery (both), outbox/outboxFlush, outbox/offlineSend, pinNavigation, pinNavigationRecovery, usePinNavigation.retry, navigationReveal, navigationReadback, organizationNavigation, organizationRecovery, projectBrowser, removeHub, singleFlight, questionBatches, pinAssignmentDrafts, pinSectionDrafts, tasksRead, ui, sheet/{Sheet,SheetStatus,HeaderButton,ModalSheet,Spinner,SearchField}, newSession/{creations,openForm,startGate,useLaunchSchema,useLaunchDefaults,MoreOptions,formFront}, the tooling tests (typecheckGate, vitestResolver, scriptImports, navigationBarrelLoad, projectedRows.reachability), renderNative.test and the testkits.
- **Read in part:** navigationPages (60-1100 of 1,417), NewSessionForm (1-1000 of 1,456), sheet/Grouped (nearly all), nativePreferenceDrafts (1-262, 505-604), notificationRows (1-300 of 406), NewSessionSheet (1-120 of 336), launchSetup (most), sheetPlugins (1-70), PluginChecklist (head).
- **Titles or grep only:** the other small newSession/*, sheet/* and top-level files: BrowseFolders, HostPicker, ModelPicker, AccessPicker, ProjectPicker, launchMemory, nativeLaunchMemory, pluginFacts, sheetLaunchDefaults, useSheet, sheetRoutes, sheetHosts, useScreenInFront, sheetStack, sheetLeave, providerForm, useFocusAfterModal, nativeOrganization, providers/providerStatus, useKeyboardShown, navigationRoutes, pendingDeletedHubs, rootStack, transcriptImageSource, navigationActionRepository, sqliteSync.test. No claim is made about them beyond the greps cited.

## Health

Behaviour coverage is strong: real reducers, real SQLite through a node double, recorded wire corpora. The cost is repetition. The same hydrate-project-group pipeline, thread literal, scripted client and deferred helper are re-declared per file; two areas sleep on the real clock; and a large part of the sheet suites pins pixel values the docs send to visual review. One cache test cannot fail. I found no product defect.

## Findings

### native-rest-3-1 (high, weak-oracle): the row-cache hit test passes with no cache
`projectedRows.test.ts:1536-1549`. The comment says it is "measured so the hit path stays covered", but the assertion is `expect(secondPass).toEqual(firstPass)`. Projecting twice from scratch also gives equal rows. Neighbouring cache tests (:1566, :1583, :1586) use `toBe`.
**Fix:** assert `secondPass[0]` `toBe` `firstPass[0]`. **Proof:** add unrelated asks to the cache key; today it stays green, afterwards it must fail. If the identity assertion fails on current code, that is a finding about the cache; investigate rather than loosen it. Net 0.

### native-rest-3-2 (medium, slow): 28 debounce waits on the real clock
`await debounce()` sleeps 300ms: `newSession/PluginChecklist.test.tsx` 12, `newSession/NewSessionForm.test.tsx` 9, `newSession/sheetPlugins.test.tsx` 7. That is 8.4s of literal sleep. Definitions: PluginChecklist:21-24, NewSessionForm:694-697, sheetPlugins:13-16. NewSessionForm:643-656 also sleeps 30ms twice around a 5ms poll and asserts `toBeGreaterThan(1)`, which a loaded runner can miss.
The debounce is `SCOPED_HOST_READ_DEBOUNCE_MS = 250` (`appwire-client/typescript/scopedHostRead.ts:16`). `docs/developing-evener/testing.md:26` forbids sleeps.
**Fix:** one `previewDebounce()` in `newSessionTestUtils.tsx` that advances fake timers by that constant inside `act`; `settle()` already supports fake timers (`renderNative.testkit.tsx:762`). In the poll test, advance by exactly N intervals and assert N reads. **Proof:** remove the debounce, and remove the poll's stop on unmount. Net -10.

### native-rest-3-3 (medium, missing-kit, cross-cutting): the transcript pipeline is rebuilt in every row suite
hydrate, displayForLevel, projectConversation, projectNativeTranscript, groupTimeline, sessionRows, hideAnswerMessages appears at notificationRows:110-122, systemEventRows:86-102 and :424-436, toolStepRows:41-55 and :76-82, subagentRows:139-151; outside the slice, memoryContextRows:127 and :672. Each file also hand-writes a Thread literal (notificationRows:81, systemEventRows:55, subagentRows:112, transcriptDisplayLevels:48, projectedRows:1384, :2514, :2572) cast `as unknown as Thread`, though `wireThread` exists (`appwire-client/typescript/testing/notifications.ts:31`) and timeline.test and toolStepRows already use it. systemEventRows:433 and memoryContextRows:672 omit `{ config }`, so copies have already drifted from the screen's call.
**Fix:** `transcriptRowsTestUtils.ts` with `transcriptRowsAt(threadOrModel, level, { systemEvents })`; replace literals with `wireThread(ref, { turns })`. No test is removed. Net about -110.

### native-rest-3-4 (medium, organization): queued-message controls run two harnesses in one 2,194-line file
`queuedMessageControls.render.test.tsx`: `mount()` (:238) drives the real screen; `journey()` (:1442-1632) is a near copy of `fixture()` in `queuedMessageControls.test.ts:39-114`. Helpers exist but arrive late and are not used by earlier tests: `reconnect` (:571) is inlined at :1148-1151 and :1405-1408; `enqueue` (:578) while `f.runtime.submit({` occurs 13 times; `queueHosts.get(sheetKey(` 21 times; the `turn/` call filter 16 times. :779 and :877 are the same release test for text and image. The journey test at :1633 repeats the marker scenario of queuedMessageControls.test.ts:887.
**Fix:** (a) lift the fixture into `queuedMessageFixtures.ts` for both files; (b) move the journey tests whole to `queuedMessageControls.journey.test.tsx`, checked with `scripts/ops/test-inventory.sh`; (c) use the existing helpers plus `sheet(f)` and `turnCalls(f)`; (d) fold :779/:877. Keep :1633, since it proves the wiring through the rendered button. **Proof:** stop releasing claims on empty text, then on empty images; each row must fail alone. Net about -260.

### native-rest-3-5 (low, duplicate-tests): copied cases in queuedMessageControls.test.ts
:1449, :1467, :1485 are identical except for how identity goes stale. :1190 and :1211 share an identical two-row table and setup for Edit and Remove.
**Fix:** one `test.each` of three identity breaks; one 2x2 table. Every row survives. **Proof:** drop the threadId check, the instanceId check, the missing-identity check, one at a time. Net -50.

### native-rest-3-6 (medium, duplicate-helpers): newSession.test.ts repeats its own fixture
`memoryDrafts()` (:919) is inlined at :142-151, :749-758, :896-905. The base CreationDraft literal is written out six times (:185, :758, :851, :914, :1028, :1969). `setCwd("/project")` appears 24 times and `createNewSessionService({` 13. :74 ("omits manager") is covered by the exact `toEqual` params at :52. :896 (empty host) is the third row of :749. :1551-1655 walks several key-clearing causes in one test, so the first failure hides the rest. 2,002 lines mix hosts, drafts, idempotency and diagnostics.
**Fix:** hoist `memoryDrafts` and add `draftOf(over)`; fold :896 into :749; delete :74 (survivor :42); split :1551 into a table by cause; then move the idempotency and error blocks (:1314 on) whole to `newSession.idempotency.test.ts`. **Proof:** always send `manager: false` (:42 must fail); treat an empty source as a host. Net about -150.

### native-rest-3-7 (medium, flaky-risk): cleanup skipped when an assertion fails
NewSessionForm.test.tsx calls `form.dispose()` by hand as the last line of most tests (63 matches for `dispose()`, 62 tests; definition at :315-318). A failed assertion skips it, leaving the HostsController and LiveSessionsReader alive in later tests. `outbox/outboxFlush.test.ts` has the same shape: 27 `await outbox.stop()` tails across 28 tests, only one in a `finally` (:721). providerSignIn.test.ts omits `flow.dispose()` in several tests (:138, :425, :444, :459).
**Fix:** register teardown with `onTestFinished` in `mount()`, `runtime()`/`openFlush()` and `boundary()`, as `render` already does (`renderNative.testkit.tsx:750`); delete the tails. Keep the explicit disposals that are the behaviour under test (outboxFlush:136, providerSignIn:307 and :340). Net about -110.

### native-rest-3-8 (medium, weak-oracle): tests pin product copy
Rule: testing.md, "Copy Is Not a Test Oracle". Verified sites:
- navigationActions.test.ts:37, :548, :650, :673, :699 (full error sentences)
- navigationReveal.test.ts:109, :119, :195; organizationNavigation.test.ts (last test); providerSurface.test.ts:244, :260, :290, :508 (`toThrow("progress")` and similar)
- newSession.test.ts:671, :1153, :1185
- newSession/startGate.test.ts and newSession/launchSetup.test.ts (whole messages and notes); newSession/sheetLaunchDefaults.test.tsx:93, :100
- newSession/NewSessionForm.test.tsx:336-338, :371, :380, :397, :716-823, :1427
- systemEventRows.test.tsx:256-334 (approval sentences and ages); toolStepRows.test.tsx:133-147 (thirteen step summaries)
- transcriptPresentation.test.ts usage row labels; ui/sheet label echoes are inputs coming back and are fine
**Fix:** assert codes and state that exist (`uncertain`, `field`, `problem`, `markers`, request counts, the variable inside the sentence). providerSignIn already does this with `problem`. Where no structured value exists (providerSurface refusals), assert that no request was sent, which those tests already do. Do not add test-only product fields. Net about -40.

### native-rest-3-9 (medium, over-testing): sheet suites pin the design
`docs/developing-evener/web-testing.md:7` sends spacing, typography and colour to visual review. `sheet/Grouped.test.tsx` has 50 lines asserting style metrics (grep for padding, margin, fontSize and similar): :90 (padding 12), :187, :196, :219 (margins), :241 (insets 50/16), :544 (tag geometry), :570-586 (flex rules), :625, :805-835, :959. Also Spinner.test.tsx:12 (`padding: 32`), Sheet.test.tsx:80 (`maxWidth: "56%"`), and ui.test.tsx's two palette tables, which copy hex values from the tokens.
**Fix:** delete tests whose only claim is a metric; strip metrics from mixed tests. **Keep:** press, disabled, haptics, VoiceOver names and state, radio semantics, touch minimums (:855-890, SearchField 44pt), contrast (:108), safe-area ownership (:476, :490), Dynamic Type caps, secret-field props. **Caveat:** that rule lives in the web guide. Jesse should confirm it governs native, because several of these cite numbered design audits. Net about -230.

### native-rest-3-10 (medium, duplicate-tests): two provider sign-in suites cover one flow
- providerSignIn:178 and :296 both start a device flow, answer `expired`, advance the clock and check one poll.
- providerSignIn:425 (seven malformed starts) and providerSignInRecovery:49 (five) overlap on provider, flowId, userCode, URL and fallback type.
- providerSignIn:444 (`signedIn: false`) is one row of providerSignInRecovery:64.
- The browser-fallback responder is written out 11 times (`fallback: true`), and `let resolve!` 8 times.
**Fix:** merge the recovery file in; one malformed-start table with the union of rows, including fallback true with a wrong provider; delete :296 and :444; add `browserFlow(over)`; use the shared `deferred`. Survivors: :178 and the status table. **Proof:** re-arm polling after `expired`; accept `signedIn: false`; follow a fallback before validating the provider. Net about -150.

### native-rest-3-11 (low, duplicate-tests): providerSurface repeats a prefix and a filter
:341-360 is the first two thirds of :426-452 (same setup, same `applied` false). The `evener/instance/list` filter is written 22 times. The late-restore client is copied at :524 and :549.
**Fix:** delete :341 (survivor :426), add `reads()` to `boundary()`, share the restore client. **Proof:** return true for a superseded write. Net -55.

### native-rest-3-12 (medium, duplicate-helpers): questionAnswers writes the same wire thread five times
:133-181, :196-252, :265-322 and :339-396 each spell a full Thread; `askConversation` (:607) is a fifth, defined after them. Each is about 45 lines, differing in options, an extra item, or `askPending`.
**Fix:** `askThread({ options, extraItems, askPending })` over `wireThread`, placed first. While there, check :196 against :653: both prove uncut labels, and :653 does so after the store's bound; fold :196 only if a mutation that bounds canonical refs is caught by :653. Net about -140.

### native-rest-3-13 (low, over-testing): a guard for a directory that no longer exists
`projectedRows.reachability.test.ts` (186 lines) forbids imports of `mobile/src/conversation`. There is no `mobile/` directory in the repository. A static import of it cannot resolve, and `npm run check` runs `tsc` over `**/*` (`mobile-native/tsconfig.check.json:32`). Four of the five tests check the guard itself, one by spying on its parser.
**Fix:** delete the file. This is a test, not gate tooling, so the ruling against deleting gate tooling does not cover it. **Proof:** add a relative import of the old path; `npm run check` must report it. `vi.mock` strings are the one form `tsc` does not check, and mocking a missing path has no product effect. Net -186.

### native-rest-3-14 (medium, duplicate-tests): presentation suites repeat inputs and re-prove Chat
- transcriptPresentation:479 and :507 use the same input and the same expected usage; :479 also checks `usageRows`. Delete :507.
- transcriptPresentation:49 and :769 are the same clustered-attachment case for null and undefined; keep :49's metadata checks and give it :769's two attachments.
- transcriptPresentation:546 is contained in :653 (order around members and unkeyed rows).
- transcriptDisplayLevels:212 is contained in :118, :125 and :233; :325 in :274 once :274 also checks the whole projection for the output text.
- subagentRows:420 (delegate card hidden at Chat, shown at Intent) is covered by notificationRows:168 and :192.
**Fix:** delete or fold as listed, and drop `systemEventModel`'s 60-line literal for a `hydrateThread(wireThread(...))` probe. **Proof:** stamp cumulative with the derived scope; put attachments after the last member; ignore level in the row cache; show steering at Chat. Net about -190.

### native-rest-3-15 (medium, duplicate-helpers): navigationPages rebuilds its scene
The three-page load is copied at :350, :397, :436, :474, :550 and the two-page load at :241, :276, :317. The invalidation payload is spelled out throughout (39 `targets: [{ kind: "catalog"` lines). Double `await Promise.resolve()` drains at :427, :517, :593, :610 fix a flush count, which testing.md:179 forbids. :870 and :962 carry "Round 2" and "Round 3" labels.
**Fix:** local `loadPages(n)` and `projectsChanged(sequence, revision)`; replace drains with the `requested(n)` gate already in `boundary()` or `tick()`. No tests removed. Net about -200.

### native-rest-3-16 (low, duplicate-helpers): NavigationActions built positionally 26 times
`navigationActions.test.ts` has 26 `new NavigationActions(` calls, usually no-op callbacks around one interesting argument, and 22 client casts. organizationRecovery and pinNavigationRecovery repeat the shape.
**Fix:** local `actionsWith({ request, readback, current, reconcile, journal })` in navigationActions.test.ts. Net about -120.

### native-rest-3-17 (medium, duplicate-helpers, cross-cutting): FakeClient is patched instead of scripted
`Object.assign(new FakeClient("ready"), { request, onNotification } as Omit<ConversationClientLike, ...>) as ConversationClientLike` occurs 33 times in 19 native files; in this slice navigationReveal 7, providerSurface 4, navigationPages 2, tasksRead 1, providerSignInTestUtils 1. It bypasses `client.on(method, handler)`, `client.calls` and `emitNotification`, which the same package provides and pinNavigation.test.ts uses. Two casts per site hide type drift.
**Fix:** script with `client.on`. No new helper. Start with navigationReveal and providerSurface. Net about -130 in the slice.

### native-rest-3-18 (low, duplicate-helpers, cross-cutting): deferred() redefined
`@evener/appwire-client/testing/deferred` exists and 8 native files import it. 12 local definitions remain in 11 files: newSession.test.ts:11, nativePreferences.test.ts:320, newSession/useLaunchSchema.test.tsx:14, newSession/useLaunchDefaults.test.tsx:12; outside the slice bindNativePreferences:7, sessionResume:67, reader/documentSummaries:32, hub/CredentialPasteSheet:63, hub/ProvidersPage.recovery:491, session/nativeConversationSessions:104, ConversationScreen.readingAndRetry:145 and :894.
**Fix:** import it. Also share the probe `mount()` that useLaunchSchema:24, useLaunchDefaults:24 and sheetPlugins:31 repeat, in newSessionTestUtils. Net about -150.

### native-rest-3-19 (medium, over-testing): a hand-written draft backend with its own tests
`draftBackend.testkit.ts` (73 lines) re-implements compare-and-swap, and nativePreferenceDrafts.test.ts:512-593 tests that fake. testing.md:51 says never to test test-only helpers. The production `rawStringDraftBackend` already runs over an in-memory string store in the same file (`rawBytesBackend`, :34).
**Fix:** in nativePreferences and nativePreferenceDrafts, use `rawStringDraftBackend(memoryStorage(), createId)`; assertions read parsed bytes. Delete the fake and its six tests. **Survivors:** the rawStringDraftBackend tests (:182-262) cover missing keys, null and unparseable identities. **Proof:** make production `replaceIf` match an unreadable record by JSON shape. renderNative.test.tsx is also a test of a testkit; keep its deprecation-output and unmount-order tests because they guard clean output for every suite. Net about -130.

### native-rest-3-20 (low, missing-kit, cross-cutting): module mocks repeat the setup file
`vitestSetup.ts:72` already fakes react-native-safe-area-context with zero insets. 18 native files re-mock it with `{ SafeAreaView: "SafeAreaView" }`, a subset; 18 suites re-mock the same zero insets, including NewSessionForm.test.tsx. Identical one-line mocks also recur for react-native-enriched-markdown (11) and expo-clipboard (7).
**Fix:** delete the safe-area re-mocks; add enriched-markdown and clipboard defaults to `vitestSetup.ts` and delete the identical lines. Leave suites that spy or set insets. Check each file's own `SafeAreaProvider` form before deleting. Net about -110 across native.

### native-rest-3-21 (low, organization): projectedRows.test.ts is over the size guide
2,605 lines against the 2,500-line guide. The memory-context describe (:2511) is nested in "a streamed reply's key once history records its round" (:2287) and hand-writes a thread twice though `wireThread` is at :1384. Subsumed tests: :466 by :1304 (add the duration check there), :995 by the exact `toEqual` with `detail: {}` at :982, :1284 and :1289 by exact rows at :217 and :212. Comments carry review history (:1114, :1569; also transcriptDisplayLevels:354).
**Fix:** move the memory-context block whole to its own file, fold the four, trim history comments. **Proof:** put thought text into the live placeholder's detail; stamp `origin` on plain user rows. Net -70.

### native-rest-3-22 (low, weak-oracle): small oracle and isolation slips
- outbox/outboxFlush.test.ts:766 scripts `thread/start`; every sibling scripts `turn/start`. The test's comment says nothing dispatches, but nothing asserts it. Script `turn/start` and assert it was not called.
- useNativeMutationRecovery.render.test.tsx:277 counts exact reads and subscriptions in module-level arrays that only the later tests reset, so it passes only when it runs first. Reset them in `beforeEach`.
Net +4.

## Not proposed

- Persisted-era and legacy-draft tests (questionAnswers:494, nativePreferences legacy checkpoints, newSession:1427) stay.
- useNativeMutationRecovery's two "detector is armed" tests stay: the main assertion is an empty list and needs them.
- typecheckGate, vitestResolver, scriptImports and navigationBarrelLoad are gate tooling tests and stay.
- The system-event gate sweep (every event kind against seven gate settings) in transcriptPresentation compares against the shared projector and is cheap; keep it.

## Recommended sequence

1. Oracles and flakes: findings 1, 22, 2, 7.
2. Adopt existing kits: 18, 17, 20, 12, 19.
3. Transcript kit, then the overlap it exposes: 3, 14, 21.
4. File-local folding: 10, 11, 5, 15, 16, 6.
5. Queued-message split: 4.
6. Copy and design pruning, after Jesse confirms the native scope of the visual rule: 8, 9. Delete the reachability guard: 13.

Estimated net: about -2,590 lines. Each removal needs its seeded mutation run before merge.

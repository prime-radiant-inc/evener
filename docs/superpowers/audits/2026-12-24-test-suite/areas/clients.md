# Clients: appwire-client, mobile-native, ios

Area plan from ten slice audits, plus the cross-cutting TypeScript/Swift kit report where it touches the same code. Nothing was run. Net lines are estimates after removing overlaps. The web frontend has its own area; web lines are excluded here except where one shared helper replaces copies in both.

Paths: `AC/` = `appwire-client/typescript/`, `MN/` = `mobile-native/src/`, `CS/` = `mobile-native/src/conversation/state/`, `K/` = `ios/Packages/EvenerKit/Tests/EvenerCoreTests/`, `V/` = `ios/Packages/EvenerUI/Tests/EvenerViewTests/`.
Ids: `ts1-3` = appwire-client-ts-1-3, `conv1-1` = native-session-conversation-1-1, `rest2-1` = native-rest-2-1, `ios1-1` = ios-swift-1-1, `kits-6` = x-ts-swift-test-kits-6.

## Health

| Tree | Test files | Lines | State |
|---|---|---|---|
| appwire-client | 175 | 90,049 | Real code over good fakes. Too long, and the biggest suites are fixture text. |
| mobile-native | 428 | 164,477 | Strong behavior coverage. Setup is retyped per file. Part of the conversation store suite tests a model production no longer builds. |
| ios | 268 | 68,380 (includes generated conformance code) | Cleanest of the three. Its gap is execution: 317 of 344 UI tests run in no job. |

No flake was observed in any slice. No confirmed product defect; one strong lead (below). Three things matter more than size:

1. **Some tests cannot fail.** Twenty tests in two suites send live frames the reducer rejects.
2. **iOS UI tests do not run in CI.**
3. **Coverage is invisible.** Native and iOS have no number, and the shared client is merged into the web row.

## High-severity items, checked in the code

### Live-frame tests fold a frame that is rejected (ts2-1, conv1-1). Kept at high.

Same cause in both packages. A fixture hydrated without snapshot identity holds `EMPTY_HISTORY` (boot `""`, epoch 0, `AC/transcriptHistory.ts:76`). `classifySignal` (`AC/transcriptHistory.ts:1029`) then returns `invalidate`, and `applyHistoryUpdated` (`AC/reducer.ts:41`) returns with `turns` untouched. In the client the epoch 1 frame trips it; in native the frame's boot generation `"1"` does.

- Client: `AC/reducer.test.ts:903, 1340, 1843, 2801, 2818, 3058, 3932, 3967, 4003, 4043`, and in part `withActiveRetry` (3212). `testHydrateV6` exists for exactly this, and the comment at `AC/testing/reducerTestKit.ts:67` says a plain hydrate "can only ever invalidate".
- Native: `CS/conversation.drainScheduling.test.ts:1096`, `CS/conversation.notifications.test.ts:146, 369, 1188`, `CS/conversation.pageCaps.test.ts:1205`, `CS/conversation.rereadSnapshots.test.ts:223, 1227, 1508, 2326`, `CS/conversation.rereadScheduling.test.ts:653`. I opened all ten. At `pageCaps:1205` the next test passes `true` for versioned and this one does not.

**Correction to the slice plan.** Setting `versioned=true` will not repair `rereadScheduling:399` and `:653`. Both start by expecting a warning row in the active turn. `AC/reducer.ts:706` drops a warning for any model with a boot generation, so a versioned fixture fails at that first expectation. They test a state only an old hub's model reaches, and then send it a frame that model never merges. Handle them with the warning question below, not the flag flip.

### Hub warning is lost on current models (ts2-19). Lead, medium.

Reachable path, traced and not reproduced: `thread/start` succeeds, the relay fails to attach, the hub sends "Live updates unavailable" (`cmd/evener-hub/app_rpc.go:1853`). The shared reducer drops it when the model has a boot generation. The phone only records its own notice when there is no active turn or the active turn is outside the window (`CS/conversation.ts`, `unplacedWarningNotice`), so with a loaded active turn it is lost there too. Its comment says the reducer folds that case, which is no longer true. The native warning tests do not catch this because their fixtures are unversioned.

Unknown: whether the subscribing `thread/read` that follows restores live updates, which would make the loss harmless. Trace that first.

### 317 of 344 iPhone UI tests run in no job (ios2-1, x-never-run-5). Kept at high.

Recounted 344. `ios-swift.yml` names one UI test, `ios-board-nightly.yml` names `BoardTests` (26). Five of the rest are live opt-ins, leaving 312. `TestIOSBoardRunsOnlyNightly` in `ios_workflow_test.go` pins the cron and the exact selectors, so it must change in the same PR.

## Findings by root cause

| Root cause | Members |
|---|---|
| A. Fixtures build a model production does not | ts2-1, conv1-1, conv1-2, ts2-19 |
| B. Assertion cannot fail for its claim | ts1-6, ts3-14, conv1-3, rest2-6, rest3-1, rest3-22, rest1-10, ios2-13, x-oracles-10 |
| C. Tests that never run, or have no number | ios2-1, ios1-3, rest1-22, ts3-18, rest2-15, ios1-4, ios2-17, x-coverage-tracking-8 and -10, kits-17 |
| D. Shared value not in a kit, so retyped | kits-1, kits-2, conv2-7, conv2-8, rest1-16, rest3-3, rest3-12, ts3-1, ts3-3, ts3-8, ts2-8, ts2-9, ts2-10 |
| E. Kit exists and is not used | ts1-2, ts1-9, conv1-10, conv1-11, conv2-5, conv2-6, conv2-23, rest1-14, rest1-15, rest1-18, rest1-24, rest2-11, rest3-17, rest3-18, rest3-20, kits-6, ios1-2, ios1-5, ios1-6, ios1-7, ios1-12, ios1-14, ios2-3, ios2-4 |
| F. File-local setup never extracted | conv1-6, conv2-1, conv2-4, conv2-9, conv2-10, conv2-18, conv2-20, rest1-1, rest1-2, rest1-3, rest1-9, rest1-12, rest1-13, rest1-17, rest2-4, rest2-9, rest3-4, rest3-6, rest3-7, rest3-11, rest3-15, rest3-16, ios1-8, ios1-13, ios2-8, ios2-9, ios2-10, ios2-14 |
| G. Same scenario told more than once | ts1-3, ts1-4, ts1-5, ts1-7, ts1-10, ts1-14, ts2-6, ts2-11, ts2-12, ts2-14, ts2-17, ts3-2, ts3-4, ts3-9, ts3-11, ts3-12, ts3-13, conv1-7, conv1-8, conv1-9, conv1-14, conv2-2, conv2-3, conv2-11, conv2-13, conv2-17, conv2-19, rest1-5, rest1-6, rest1-7, rest1-11, rest1-23, rest2-1, rest2-12, rest3-5, rest3-10, rest3-14, ios1-9, ios2-5, ios2-6, ios2-7 |
| H. Logic tested through the wrong layer | ts2-2, ts2-7, ts2-13, conv1-4, rest2-2, rest2-3, rest2-5 |
| I. Test of dead code, a test helper, or what the compiler checks | ts1-1, ts1-11, ts1-15, ts2-20, ts3-10, ts3-17, conv1-12, conv1-13, conv2-21, rest3-13, rest3-19, ios1-16, ios2-12 |
| J. Oracle is copy, pixels or implementation | ts1-8, ts2-3, ts2-15, ts3-5, ts3-16, conv1-15, conv1-16, conv2-14, conv2-15, rest1-19, rest2-8, rest2-13, rest3-8, rest3-9 |
| K. Real time or counted ticks | ts3-6, rest2-7, rest3-2, conv2-12, ios1-1, ios1-15, ios2-11, ios2-15, ios2-16 |
| L. File too big, mixed, or full of history | ts1-12, ts1-13, ts2-4, ts2-5, ts2-18, ts3-7, conv1-5, conv1-17, conv2-16, rest1-4, rest1-8, rest1-20, rest1-21, rest2-10, rest2-14, rest3-21, ios1-11, ios2-2, ios2-18 |
| M. Real coverage gap | conv2-22, ios1-10 |
| N. Lane setting | ts2-16, ts3-15 |

## Conflicts settled

- **warningFold tests.** ts2-2 moves tables into `warningFold.test.ts`, ts2-3 rewrites its spy, ts3-16 deletes the file. Result: delete the one regex-spy test and put the reducer's fold tables in that file, in one PR. ts3-16's survivors are the tests being moved, so it cannot land alone.
- **Deferred promises.** conv1-10 wants `Promise.withResolvers`; four others want `AC/testing/deferred.ts`. Use the kit, since existing kits come first. Leave current `withResolvers` uses alone.
- **Outbox storage.** x-cross-layer-duplication-1 deletes `mutationOutboxStorage.test.ts:689`; rest2-2 keeps it. Keep it: `fromRow` omits `attempted` for accepted rows, so only the raw-column read can see the bug. Tests 1217 and 1296 go only after the shared conformance suite is widened.
- **Outbox scan tests.** Extend native 995 before deleting 1026 and 1043 (rest2-3). If the web area adds a `scanTargetRefs` contract to the conformance suite first, use that instead.
- **Pixel assertions on native.** conv2-14 says `web-testing.md` forbids them; rest3-9 says that document does not cover native. Its opening line names only the web frontend and the shared client. This is Jesse's call, so those cuts (about -235) are outside the total.
- **Swift helper tests.** ios1-2 adds one, ios2-12 deletes the file. `testing.md` says never test helpers, so the plan deletes and adds none. See the questions.
- **Swift coverage.** ios1-4, ios2-17 and x-coverage-tracking-10 are one change.
- **jsdom default.** ts2-16 and ts3-15 are one change to 56 files. `vmThreads` loads jsdom once per worker, so the gain may be nil. Time one large file both ways; drop the idea if it is small. Not in the total.
- **Web credentials tests** (ts2-13, about -85) belong to the web area.
- **Split order.** Ruling W2-19 says splits go first as pure moves. For the files here I recommend the opposite: fold first, then split what is still too big. Folding changes the boundaries, and splitting first moves text that is about to be deleted. This departs from the ruling and needs Jesse's agreement.

## Target organization and kits

Existing kits, extended. The only new shared files are the few named here.

- **`AC/testing/` is the one home for wire and model fixtures**, imported by the web and native too.
  - `notifications.ts`: `ALL_CAPABILITIES`, `NO_CAPABILITIES`. Replaces 45 client and native literals (9 and 36 by script).
  - `reducerTestKit.ts`: `threadModel(overrides)` moved from `AC/state/mutation/testing.ts`, `quotaRetry`, `testHydrateV6`.
  - `fakeSocket.ts`: `dialer`, `socketAt`, `latestSocket`, `sentFrames`, `connectReady`.
  - One microtask `flushUntil` that throws at its bound. `macrotask.ts` and `deferred.ts` stay as they are.
  - `navigation.ts`: a typed row builder. Coordinate the name with the web area.
- **Client suites**: one topic per file. `reducer.<topic>.test.ts` for quota wait, delegates, escalations and images. Pure functions (`warningFold`, `stableDelegate`) are tested in their own files, with one wiring test per consumer.
- **Native**: `vitestSetup.ts` owns default module mocks. `renderNative.testkit.tsx` owns mounting, `withPlatform`, `styleOf`, `symbols`, button and press. `conversationTestUtils.ts` builds versioned models by default. New area helpers: `nativeMutationTestUtils.ts`, `reader/readerScreenTestHarness.tsx`, `voice/voiceTestUtils.ts`, `transcriptRowsTestUtils.ts`.
- **iOS**: shared fixtures leave topical files for `BoardFixtures.swift`, `AppTestSupport.swift`, `MutationTestSupport.swift` and `Support/`. One clock (`ManualClock`), `until` and `eventually` for waits, one hookable `FlakyPersistence`. The view tests get one `DemoConversation` and one `HostedView`.

## Steps

Each row is one PR unless it says otherwise. Every deletion or fold carries the named mutation, a `scripts/ops/test-inventory.sh` diff, and unchanged coverage for the touched production file. That script has no Swift mode, so for Swift compare sorted test names.

### Phase 0: truth first

| # | PR | Files | Net | Proof |
|---|---|---|---|---|
| 1 | Coverage rows: shared client split by path from the web summary; native and EvenerKit report-only. Exclude generated Swift. Label EvenerUI "not measured". Baseline before any cut. | `scripts/coverage/coverage-floor.sh`, `mobile-native/package.json`, its lockfile and `vitest.config.mts`, `ios/scripts/test-kit.sh`, `ios-swift.yml` | +75 | Client and web rows add up to the old total |
| 2 | Client live-frame tests use `testHydrateV6`. Fold the two escalation cases. Delete 1843 (survivor: `reducer.history.test.ts:1454`). Correct the stale comments at `reducer.test.ts:4275` and `MN/liveImages.test.ts:153`. | `AC/reducer.test.ts` | -90 | Clear `pendingEscalations`, then `askPending`, then item images in the merged path; each rebased test fails where today's passes |
| 3 | Native live-frame tests: `versioned=true` at nine of the ten and the partly empty ones, each first asserting that the row landed. Leave `rereadScheduling:399` and `:653` for step 5. | `CS/*.test.ts` | +25 | `applyThreadNotification` returns the old model for `history/updated`; every listed test fails |
| 4 | Make `items` and `turns` exclusive in `makeConversation`; seed real rows at `retainedPageTurns:1300` and `2453`; capture read counts before the switch at `drainScheduling:87, 148, 169, 433`. Second PR: flip the versioned default (about 250 call sites) and name the legacy cases. | `CS/conversationTestUtils.ts`, `CS/*.test.ts` | -150 | `boundRetainedTurns` drops the retained turn; remove `isBindingCurrent` in `requestRehydrate` |
| 5 | Warning path: trace, then decide the surface. Add one client test for exposed state; delete or keep-as-legacy the two warning tests. | `AC/reducer.ts`, `CS/conversation.ts`, tests | about +40, not in total | A versioned model with an active turn exposes the warning |
| 6 | Small oracle repairs and missing tests: ts1-6, ts3-14, rest2-6, rest3-1, rest3-22, x-oracles-10. ACP permission dock failure cases (conv2-22). | `AC/currentTranscript.test.ts`, the outbox conformance suite, `HubHome`, `projectedRows`, `outboxFlush`, `useNativeMutationRecovery`, `transcriptDisplayStore`, new `MN/session/ACPPermissionDock.test.tsx` | +34 | Seeds in each finding: drop `setSent(false)`; include unrelated asks in the row-cache key; make restart compare versions only |
| 7 | iOS: three failure tests for `AcpPermissionStore`; assert which steps fall to `.other` | `K/Composer/AcpPermissionStoreTests.swift`, `K/Transcript/ToolSummaryTests.swift` | +63 | Delete each `guard !disposed`; clear `unconfirmed` in the reread catch |
| 8 | iOS CI. Run `EvenerUITests` once by hand and record results and time per class, then a nightly matrix of green classes. Separately, split the update check (it calls GitHub's API) out of the live administration test and drop the live filter. | `ios-board-nightly.yml`, `ios-swift.yml`, `ios_workflow_test.go`, `ios-build-distribution.md`, `ios/README.md`, `AppModelLiveTests.swift` | +43 | A deliberately failing test in a newly added class turns the job red |

### Phase 1: kits (before folds, so folds use them)

| # | PR | Files | Net | Proof |
|---|---|---|---|---|
| 9 | Capability constants and `threadModel`. Then migrate client and native literals by directory. Existing `ALL_TRUE_CAPS` is not all true (`sharedNotes` false, `pageBefore` true): do not spread it blindly. | `AC/testing/*`, 9 client and 36 native literal sites | -465 | Inventory unchanged; hydrated defaults that differ are passed explicitly |
| 10 | Socket, wait and deferred helpers. The wait at `client.test.ts:1576` expects a condition that never holds, so give it a fixed drain. Never use `nextMacrotask` under fake timers. | `AC/testing/fakeSocket.ts`, `client`, `reconnect`, `revalidator`, navigation store, 8 web copies | -240 | Point one wait at a false condition; it fails by name |
| 11 | Native mock defaults. First delete the 36 redundant safe-area mocks, then move the plain forms of the others. | `MN/vitestSetup.ts`, about 200 suites | -470 | Full native run; suites with distinct mocks keep them |
| 12 | Native query and platform helpers | `MN/renderNative.testkit.tsx`, component suites | -145 | Inventory unchanged |
| 13 | Native mutation kit; storage and deferred adoption. Keep `readerPosition:551`, whose storage must throw. | new `nativeMutationTestUtils.ts`, `nativeMutation*.test.ts`, `sendAction*`, reader and new-session suites | -580 | Inventory unchanged; drop the resume-fence mapping, and the moved case fails |
| 14 | Swift: pure moves (ios1-11) as one PR, then clock, waits, persistence, scope and dependency helpers | `K/Support/*`, the fixtures files, their callers | -215 | Turn each persistence hook into a no-op; its suite fails |

### Phase 2: client folds

| # | PR | Files | Net | Proof (mutation, survivor) |
|---|---|---|---|---|
| 15 | Warning fold tables, delegate table, image-source table, near-copies; then split by topic | `AC/reducer.test.ts`, `warningFold.test.ts`, new `stableDelegate.test.ts`, `sessionActivityStore.frames.test.ts`, `codec.test.ts` | -880 | Remove each text cap; flip `activityAfter`; flip each consumer's revision check; remove each method's thread guard. Keep every drain-hold test |
| 16 | Quota retry builder, item-field table, wire-turn builder; then split | `AC/transcriptHistory.test.ts`, `turnHistoryMerge.test.ts` | -870 | Drop each mapped field; drop the runtime-change guard; reverse one merge precedence per family |
| 17 | Activity store builders; move release and hold tests | `AC/sessionActivityStore*.test.ts`, `sessionActivityTestUtils.ts` | -520 | Inventory shows only the two folded names |
| 18 | Compact send-gate matrix, single-row suites to tables | `AC/sendQueueGate`, `sendQueueAvailability`, `slashCompletion`, `skillInput`, `queuedMessages` | -970 | Unify browser and native `sendRequiresCapability`; `BASE_MATRIX` fails. `restartRequired` falls through; `TRANSITIONS` fails |
| 19 | Pending messages, codec flags, extension lifecycle contract | `AC/state/mutation/pendingMessages`, `navigation/codec`, `extensions/*` | -520 | Drop the consumed-entry check; allow depth 2 (survivor `codec:954`); bypass one store's revision check |
| 20 | Handshake, budget and backoff tables; split `client.test.ts` | `AC/client.test.ts`, `reconnect.test.ts` | -353 | Skip one optional key; redial after a terminal handshake; fire backoff 1 ms early (survivor `reconnect:392`) |
| 21 | Round-trip and reject tables | `AC/currentTranscript.test.ts`, `activityData.test.ts` | -490 | Remove each field guard; raise the depth cap to 65 (survivor `activityData:1465`) |
| 22 | Contained tests and tables, two or three PRs by file | `AC/steeringNotifications`, `threadSubscription`, `transcriptProjector`, `navigation/store`, `revalidator`, `transcriptDisplayStore`, `testing/fakeClient.test.ts` | -1,041 | Decode twice (970); snapshot overrides false (413); drop the reconnect fence (840); accept an old generation (500). Keep the fake client's unknown-method checks: nothing else covers them |
| 23 | Keybindings, draft port, export list, reset seam | `AC/keybindingsStore`, `draftCheckpointPort`, `publicExports`, `credentials/instances` | -282 | Unreadable draft always readable; test 1136 must fail, so keep it |
| 24 | Literal builders in `fileReferences`, `fileMention`, `askShared`; small duplicates; ansi tables | those files and the mid-size ones in ts1-14 | -525 | Case list unchanged; one mutation per file |
| 25 | Copy oracles. No new production codes just for tests. | the ts1-8, ts2-15 and ts3-5 sites | -250 | Swap two outcomes: fails. Change wording: passes |
| 26 | Delete the chunk view, **after Jesse approves the production deletion** (about 200 of these lines are production) | `AC/chunkview.ts` and test, `testing/reducerHooks.ts`, web `reasoningFormat.test.ts` | -470 | `pendingTextJoined` drops the last chunk; `trayLine` and `projectedRows` fail |

### Phase 3: native folds

| # | PR | Files | Net | Proof (mutation, survivor) |
|---|---|---|---|---|
| 27 | Port the twelve merge tests to a package table, **then** delete them. No current package test covers this branch. | `CS/conversation.retainedPageTurns.test.ts`, `AC/turnHistoryMerge.test.ts` | -460 | Revert each per-field rule in `turnHistoryMerge.ts`; its new row fails first |
| 28 | Scheduler, stale-binding and mutation-ownership tables; absent-thing and helper tests; orphan comments. Three PRs. | `CS/*.test.ts` | -1,190 | Drop coalescing, stale-binding suppression, draft restore, pending clear, one at a time |
| 29 | Service tables. The fail-closed table must open thread A first in every row. | `MN/conversation/services/conversation.test.ts` | -510 | Remove each operation's guard; its row fails |
| 30 | Screen suites onto the platform kit, one PR each, `recovery` first. Check that a local `react-native` mock can win before moving `sheets` and `memoization`. | `MN/ConversationScreen.*.test.tsx`, `MarkdownResponse.test.tsx` | -495 | Remove the row memo wrapper; `memoization` still fails |
| 31 | `controlsWith` helper, then tables | `MN/sessionControls.test.ts`, `nativeConversationSessions.test.tsx` | -420 | Retire during a running turn; drop the second write's fence |
| 32 | Reader harness, voice port, find, history, activity and small duplicates. Two or three PRs. | `MN/reader/*`, `voice/*`, `session/*`, `subagents/*` | -942 | Seeds per finding; inventory unchanged for harness-only PRs |
| 33 | Board: `mountBoard`, redundant unmounts, clones; then split by topic | `MN/board/*` | -779 | Remove the active-hub check per action; ignore scope on screen (the folded 823 fails) |
| 34 | Connection display, demo hub, recovery panel, marketplace removal helper, hub settings, preference fakes. One PR per file group. | those suites, `MN/dev/demoFleet.test.ts` | -1,024 | Delete the `everReady` reset, the pairing gate, the trusted check, the generation bump |
| 35 | Marketplace fence, page mounts, restart recovery, fake timers | `MN/hub/*` | -735 | One shared baseline for all names (945); do not report the add's answer (1675); treat any reconnect as success (`hubUpdates:101`) |
| 36 | Outbox storage and draft tables | `MN/mutationOutboxStorage.test.ts`, `nativeMutationRuntime`, `goalCommand`, `draftRepository` | -410 | Drop the `onlyAttempted` guard; ignore an earlier blocked row; skip setup unwinding. Every persisted-state era stays as a row |
| 37 | Row pipeline helper, question threads, presentation overlaps, the guard for a removed directory | `MN/*Rows.test.tsx`, `questionAnswers`, `transcriptPresentation`, `projectedRows*` | -636 | Attachments emitted after the first member (strengthened 653); display bound applied to refs (653 in `questionAnswers`) |
| 38 | New session, sign-in, queued messages, navigation, draft backend. One PR per suite. | `MN/newSession*`, `providerSign*`, `queuedMessageControls*`, `navigation*`, `nativePreferenceDrafts`, `outbox/outboxFlush` | -1,035 | Remove the debounce; re-arm polling after expiry; drop the thread and instance checks. Teardown order: flush, runtime, database |
| 39 | Copy oracles where structured state already exists | the conv2-15, rest1-19, rest2-8 and rest3-8 sites | -80 | Wording change passes, outcome swap fails |

### Phase 4: iOS folds

| # | PR | Files | Net | Proof |
|---|---|---|---|---|
| 40 | Refresher tests on `ManualClock` (removes most of 6.13 s of real sleep). `settle()` alone is too weak a drain for the cache actor. | `K/App/ConversationRefresherTests.swift` | -10 | Drop the clear hold; retry a failed history read |
| 41 | Launch, presentation and mutation helpers | `LaunchStoreTests`, `TranscriptPresentationTests`, `MutationRuntimeTests` | -165 | Drop the diagnostic at `LaunchStore.swift:1305`; test 1554 fails |
| 42 | Transcript duplicates and builders; one benchmark switch; empty file | `K/Transcript/*`, `K/Thread/ThreadStoreTests.swift`, markdown tests | -112 | Stop counting a failed hook; patch-delete returns zero |
| 43 | View test fixtures | `V/*` | -70 | Inventory unchanged |
| 44 | Split `TranscriptTests.swift` into five files, then the `-verbosity` launch argument for setup-only sites. Do this before giving it a nightly entry. | `ios/UITests/*`, `DebugLaunch`, `ios/README.md` | +12 | A preset that does not reach the transcript fails the long-session test |
| 45 | Delete `TestSupportTests.swift` (subject to the question below) | that file | -189 | Remove the backstop report from `eventually` |

Comment and label cleanup (ts2-18, conv2-16, rest1-8, rest2-14 and similar) rides with the PR that opens the file. No separate sweep.

## Totals

| Part | Net lines |
|---|---|
| Client package (includes the shared kit PRs) | -7,976 |
| Native | -9,992 |
| iOS | -643 |
| Coverage rows | +75 |
| **Total** | **-18,536** |

The slice reports sum to -18,740. Overlaps, web-owned lines and unproven items came out, and the wider kit savings on client and native literals and mocks went in. Two pieces depend on an answer: chunk view (-470) and Swift helper tests (-189). Left out: native pixel tests (-235), jsdom docblocks (+56), the warning fix (+40), web credentials (-85). At about 6% of the area's lines, this is a trim, not a rewrite.

## Leave alone

- `FakeClient` name checks, the storage and queued-message conformance suites, the draft and SQLite doubles, and Go-recorded wire fixtures.
- Persisted-state eras in `draftRepository` and the outbox. Older-hub fallback tests for phone and local-hub code.
- The demo hub fixture. Only its tests' repeated setup shrinks.
- Drain-hold tests in the reducer and activity store: separate ordering code per consumer.
- Routing, traversal and precedence families in `turnHistoryMerge.test.ts`: they differ in which side is wire and which is model.
- Thread-level hydrate tests at `transcriptHistory.test.ts:2589-2860`: already short.
- `nativeEndBoundary` in `activityHistory.test.tsx`: a deliberate check of a pinned React Native version.
- Sleeps and relaunch loops in `TranscriptTests.swift` (they hunt faults that vary by launch), the demo pacing sleep, and the two ordering stress loops until timed.
- `ConversationCache` fakes `StalledWrites`, `HeldManifestWrites` (it blocks writes) and `FailedReplacement`. This overrides ios1-5 for `HeldManifestWrites`, as the kit report advises.
- `allowFontScaling`, `calmCopy` and `holdingModal` rules. Sharing their file walker is optional.
- The wake-word converter test: add a README line saying it is manual.
- Splitting `ProvidersPage.test.tsx`: under the guide, and it shrinks in step 35.

## Questions for Jesse

1. Fold before splitting for these files, against W2-19's order? Recommended: yes.
2. Delete the chunk view production code? Recommended: yes. It has no production caller.
3. Does the "no pixel assertions" rule cover native? Recommended: yes, but keep touch targets, Dynamic Type, wrap rules and contrast.
4. Swift helper tests: delete all, or keep the two backstop tests (lines 27 and 89)? I would keep those two as an exception, because 34 test files rely on waits reporting a timeout.
5. Add `@vitest/coverage-v8` to mobile-native as a dev dependency? Recommended: yes, report-only.
6. If the warning really is lost, where should it show?

## Limits

Slice auditors did not read everything: about 70 native session files, much of `hubWeb`, `newSession` and `ConversationScreen.paging`, and most UI tests were seen by name only. More duplication may exist there. I opened the code behind the high-severity items and the conflicts above, and relied on the verified findings for the rest.

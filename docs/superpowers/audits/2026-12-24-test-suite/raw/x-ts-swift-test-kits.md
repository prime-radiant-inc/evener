# x-ts-swift-test-kits: TypeScript and Swift test support

Cross-cutting. Prefixes: W = `cmd/evener-hub/frontend/src/`, P = `appwire-client/typescript/`, N = `mobile-native/src/`, K = `ios/Packages/EvenerKit/Tests/EvenerCoreTests/`, U = `ios/Packages/EvenerUI/Tests/EvenerViewTests/`.
Counts come from read-only grep and AST scans. No suite, build or benchmark was run. Line savings are estimates.

## Health

The transport layer is in good shape. `FakeClient` is constructed 963 times in 153 web files, and the draft, IndexedDB and storage-conformance kits are widely used. The data layer has no kit: thread models, capabilities, wire threads and navigation rows are retyped in nearly every suite. Native repeats module mocks its own setup file could own. Swift support is mostly well factored, with one duplicate clock and too many wait helpers.

## Inventory

| Lane | Test files | Test lines |
|---|---|---|
| web | 708 | 375,577 |
| appwire-client | 172 | 89,737 |
| native | 427 | 164,279 |
| iOS | not counted | 68,380 |

| Kit | Importing files (web / client / native) |
|---|---|
| P testing/fakeClient.ts | 191 / 22 / 85 |
| P testing/navigation.ts | 98 / 8 / 111 |
| P testing/notifications.ts | 53 / 13 / 17 |
| P testing/deferred.ts | 76 / 12 / 9 |
| P testing/fakeSocket.ts | 7 / 6 / 1 |
| W testing/connectionTestUtils.ts | 109 |
| W storageTestUtils.ts | 97 |
| W threadTestUtils.ts | 67 (its `testThread`: 16) |
| W stores/testing/stalledIndexedDB.ts | 29 |
| N renderNative.testkit.tsx | 195 |
| N markerTestUtils | 59 |

Clone scan (comments stripped): 290 exact clone groups with 3,798 excess lines, plus 95 exact lifecycle-hook groups with 2,073 excess lines.

## Findings

| # | Severity | Finding | Canonical home | Net lines |
|---|---|---|---|---|
| 1 | high | 25 hand-written `ThreadModel` literals | P testing/reducerTestKit.ts `threadModel(overrides)` | -650 |
| 2 | high | about 70 `ThreadCapabilities` literals, three inside the SDK kit itself | P testing/notifications.ts, `ALL_CAPABILITIES`, `NO_CAPABILITIES` | -600 |
| 3 | medium | 66 wire `Thread` builders, 7 byte-identical | existing `wireThread` | -350 |
| 4 | medium | 44 navigation row builders | P testing/navigation.ts `navigationSession` | -420 |
| 5 | medium | about 12 navigation-store resource seeders | W stores/navigation test kit `seedNavigationResource` | -250 |
| 6 | medium | native module mocks repeated in 203 files | N vitestSetup.ts | -500 |
| 7 | medium | hand-cast native clients skip FakeClient's method-name check | `FakeClient` | -150 |
| 8 | medium | request-generation echo contradicts the kit, and the doc is stale | FakeClient's stamp | -60 |
| 9 | medium | connection store reset by hand, `features` left behind | `resetConnectionStoreForTests` | -40 |
| 10 | medium | lifecycle hooks pasted across split suites | each area's kit | -600 |
| 11 | medium | MemoryStorage installed in 93 files whose window is already isolated | delete | -250 |
| 12 | medium | 33 matchMedia stubs, three of them "shared" | W testing/viewport.ts | -220 |
| 13 | medium | `flushUntil` copied 16 times, most give up silently | P testing/ | -50 |
| 14 | medium | small helpers copied beside their kit | existing kits | -400 |
| 15 | medium | scripted sockets rebuilt, one with a dead red-proof switch | `FakeSocket.on` | -110 |
| 16 | medium | session activity kit written three times | P testing/ | -90 |
| 17 | medium | web coverage counts about 5,000 lines of test rigging; native and iOS have no number | vite.config.ts exclude list | +12 |
| 18 | medium | Swift `SteppedClock` is a subset of `ManualClock` | K Support/ManualClock.swift | -54 |
| 19 | medium | five Swift wait helpers, one bounded by yields; fixed sleeps | `until`, `eventually` | -40 |
| 20 | low | demo app setup pasted 12 times in EvenerView tests | U support file | -90 |
| 21 | low | five persistence fakes repeat a refusal hook | `FlakyPersistence` | -70 |
| 22 | low | tests of test helpers, one dead helper file | delete | -115 |

### 1. ThreadModel fixtures
25 literals of about 36 lines each. Examples: W panes/session/chrome/DetailsPanel.test.tsx:19, StatusRow.test.tsx:22, TasksPanel.test.tsx:20, W shell/palette/CommandPalette.test.tsx:71, P deriveAskQuestions.test.ts:55, N transcriptPresentation.test.ts:905. A literal can describe a state `hydrateThread` never produces, and every new model field touches all of them. Build `threadModel(overrides)` from `hydrateThread` plus `wireThread`. Migrate one directory first, because hydrated defaults may differ from what a literal set.

### 2. Capabilities
20 all-false literals, 20 all-true, about 34 mixed. P testing/ alone holds three copies: notifications.ts:13, reducerTestKit.ts:16, tokenFlood.ts:244. Export two constants. Mixed sets become `{ ...NO_CAPABILITIES, send: true }`.

### 3. Wire Thread
Seven 17-line `testThread` functions are identical to each other and field for field to `wireThread` (P testing/notifications.ts:31). Delete and import. Keep W threadTestUtils.ts `testThread`, which adds instance identity.

### 4 and 5. Navigation rows and seeding
Rows: `completeSession` (P testing/navigation.ts:36) takes and returns an untyped record, so suites write their own typed builder. Seeding: the 11-field resource record is retyped each time. `seedLocation` is an exact clone in NotificationCard.test.tsx:34 and openTranscript.test.tsx:38, and `installNeedsYouRows` exists in W shell/appShellTestUtils.tsx:356, keybindingsMigration.test.tsx:130 and Zoom.test.tsx:210. keybindingsMigration.test.tsx:74 also copies `navClient`. Move the general form of `needsYouPage` (needsYouTestUtils.ts:23) into one seeder.

### 6. Native mocks
166 files mock `react-native`; 102 use the plain `nativeModuleMock()` form. 36 of 54 safe-area mocks equal or are a subset of the setup default. vitestSetup.ts already states that a suite's own mock replaces its defaults, so adding `react-native`, gesture-handler, Swipeable, enriched-markdown, secure-store and clipboard is an established pattern.

### 7. Hand-cast clients
97 `as unknown as` client casts. `clientFixture` at N KeybindingPreferencesScreen.render.test.tsx:83 and N NativePreferencesProvider.test.tsx:43 are near clones. These objects accept any method name; FakeClient rejects unknown ones, a check added after a renamed RPC shipped broken past a green suite. Some casts wrap a real FakeClient and are only noise.

### 8. Request generation
FakeClient stamps each response with its own request's generation (P testing/fakeClient.ts:101, :343) when the handler leaves it out. docs/developing-evener/testing.md:926 still says handlers must echo it. 89 echo lines remain in 23 files. `readResponse` (W stores/threadsSessionActionsTestUtils.ts:12) is worse than redundant: it stamps the latest matching call's generation, so an older overlapping read passes the stale-read discard. Suites answering through a real FakeSocket must keep the echo.

### 9. Connection reset
55 hand-written idle resets, 29 of them one-line forms with no `features` field. `resetConnectionStoreForTests` (W stores/connection.ts:91) clears `features` and `client` too. A previous test's feature flags can therefore reach the next test in the same file. No failing order was demonstrated.

### 10. Lifecycle hooks
Composer 7 files x 28 lines, Session 7 x 18 plus 7 x 14, AppShell 5 x 30, 6 x 20 and 7 x 12, threads 5 x 24 plus 8 x 8. Export one `use<Area>Lifecycle()` from each existing area kit. The slice reports for web session, shell and stores list the same hooks; land this once, and do not add the savings twice.

### 11. MemoryStorage
122 install sites in 93 files, 40 the same three-line `beforeAll`. The helper's own comment says jsdom's localStorage works and that the install is for isolation, which the per-file VM window already gives. Delete the plain installs instead of moving them into testSetup.ts, since testing.md:847 warns against new globals there. Keep installs that subclass, spy on or swap storage. Pilot on one directory.

### 12. matchMedia
437 lines in 24 files. Five exact 11-line `installMobileViewport` copies and four exact `stubMatchMedia` copies.

### 13. TypeScript waits
Ten `flushUntil` copies are identical. They return after 20 microtask turns whether or not the condition held, so a later assertion fails without naming the wait. The two that throw show the right form. Calls with a never-true predicate become `flushMicrotasks`.

### 14. Small helpers
`deferred` 16 local copies; native in-memory storage about 17 although `syncStringStorageTestUtils.ts` exists; `appliedReceipt` in 10 or more native files; `fixtureDescriptor` 7; `resetRegistryToDefaults` 5 identical; host rows 8 with opposite connection defaults, which must stay explicit.

### 15. Sockets
W stores/threads.retirement.test.tsx:76 and N sessionResume.test.ts:73 each implement `WebSocketLike` in about 75 lines. The first also carries `RED_SUPPRESS_REPLACEMENT = false` (:68) with branches at :248 and :291 that never take the suppressed path.

### 16. Session activity kits
Same filename in P root, W stores/ and N subagents/. The P and W copies define the same builders with different refs. The P copy sits outside `testing/`, so it also escapes the coverage exclude.

### 17. Coverage tracking
vite.config.ts:317 includes all of `src/**`. The exclude list says rigging must not be scored, yet names only `testSetup.ts`, `storageTestUtils.ts` and `resizeObserverTestUtils.ts`. 69 other support files, 5,463 lines, remain in scope, including spawnTestUtils.tsx (568) and appShellTestUtils.tsx (502). These include the five guard modules, which have their own tests. scripts/coverage/coverage-floors.txt has a `web` row and no native or iOS row, and no native coverage script exists. Fix the exclude globs first, then re-measure. Whether native and iOS should have a tracked number is Jesse's call.

### 18. Swift clock
`SteppedClock` (K Demo/DemoTestSupport.swift:10) and `ManualClock` (K Support/ManualClock.swift:15) live in one target with the same `advance(by:)`. `SessionClock` refines `ConnectionClock`, so ManualClock fits every use site.

### 19. Swift waits
`settled(_:) -> Bool` (K Mutation/MutationTestSupport.swift:179) stops after 500 yields, which does not bound work that leaves the main actor. ConversationRefresherTests.swift sleeps 1.5s at :231 and 2s at :276 to prove absence; with a manual clock these need no real time if the refresher takes one, which must be checked first. UITests also use fixed `Thread.sleep`, for example TranscriptTests.swift:1281.

### 20. EvenerView harness
The same `AppModel(dependencies: ...)` block appears 12 times in 10 files. One `withDemoSession` helper replaces it. Three `height(...)` helpers can join it.

### 21. Persistence fakes
`FlakyPersistence` (K Launch/LaunchHarness.swift:159) already takes a refusal hook. Let the hook see the key and fold in four refusing wrappers and `CountingPersistence`. Blocking fakes (`HeldManifestWrites`, `StalledWrites`) stay.

### 22. Tests of helpers and dead code
testing.md:51 says never to test test-only helpers. Delete mobileViewport.test.ts (17), accessibleNameTestUtils.test.tsx (54) and tooltipTestUtils.test.tsx (33). `detailLine.testFixture.ts` has no importer. Keep the setup-guard tests and the FakeClient fidelity tests. The 211-line geometry helper test is a judgment call: it guards a 225-line layout fake.

## Rejected

- One clock for all Swift targets: the other clocks serve different targets or the standard `Clock` protocol.
- One Swift gate or hub fake: they serve different protocols.
- A mass rename of kit files. Correct the names in testing.md:1861 to match the common `*TestUtils` convention instead.

## Sequence

1. Fixtures in the SDK kit: capabilities, `wireThread`, `threadModel`, navigation rows (2, 3, 1, 4). Then the seeder and activity kit (5, 16).
2. Native setup defaults (6), then native clients (7).
3. Doc and generation echo (8), connection reset (9), lifecycle hooks (10).
4. Coverage exclude globs (17). Independent, can land first.
5. Storage, viewport, waits, small helpers, sockets (11 to 15).
6. Swift: clock, waits, persistence, view harness (18 to 21).
7. Helper tests and dead code (22).

## Reading record

Read closely: FakeClient, FakeSocket, notifications, reducerTestKit, both setup files, the three activity kits, the session and composer kits, the connection and storage kits, and the main Swift support files. Sampled: appShellTestUtils, renderNative.testkit, native mocks, and clone groups. Counted or listed only: spawnTestUtils, native conversationTestUtils, boardScreenHarnessTestUtils, stalledIndexedDB, cascadeTestUtils, transcriptReaderTestUtils, ThreadTestKit.swift, most UITests. No product defect was found.

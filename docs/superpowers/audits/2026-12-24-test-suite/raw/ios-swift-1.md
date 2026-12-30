# ios-swift-1: EvenerKit wire, launch, app, board, composer, mutation, activity, hubs and demo tests

Paths are relative to `ios/Packages/EvenerKit/Tests/` unless they start at the repository root. "T/" means `EvenerCoreTests/`. Nothing was run; all counts come from grep, wc and reading.

## Health

The tests are in good shape. Names state behavior, oracles are typed values and recorded wire frames, and nearly every wait names the fact it waits for. The cost is in setup: the same hub scope, app dependencies, wait loop, fake storage and manual clock are written out many times. Three things deserve attention first: about six seconds of fixed sleeping inside a serial run, nine live tests that CI builds a hub for and then filters out, and the absence of any coverage number for the Swift package.

## Inventory

118 files, 34,787 lines, 1,438 `@Test` declarations (arguments expand to more cases).

| Directory | Files | Lines | @Test |
|---|---|---|---|
| AppWireTests | 6 | 1254 | 70 |
| AppWireTests/Support | 5 | 412 | 0 |
| AppWireTypesTests | 5 | 542 | 27 |
| AppWireTypesTests/Generated | 1 | 2906 | 0 |
| EvenerCoreTests (root) | 5 | 1073 | 73 |
| T/Activity | 11 | 3136 | 165 |
| T/App | 33 | 8797 | 298 |
| T/Board | 12 | 5226 | 230 |
| T/Composer | 10 | 2930 | 189 |
| T/Demo | 7 | 1466 | 51 |
| T/Hubs | 7 | 1548 | 85 |
| T/Hubs/Support | 4 | 299 | 0 |
| T/Launch | 8 | 3326 | 144 |
| T/Model | 1 | 64 | 5 |
| T/Mutation | 3 | 1808 | 101 |

### What was read

- In full: LaunchStoreTests, LaunchHarness, AppTestSupport, ConversationRefresherTests, RefresherSendBeforeReadTests, BackgroundRefreshTests, SessionNotificationTests, MutationRuntimeTests, AcpPermissionStoreTests, AppModelLiveTests, LiveHubTests, ConformanceTests, RecordedFrameTests, CatalogTests, WireTestSupport, ConnectionHarness, SteppedClock, PairingTestClock, and the eight persistence fakes.
- Mostly read: AppModelTests, TranscriptPresentationTests, OfflineConversationTests.
- Sampled: BoardStoreTests, BoardManagementTests, SessionActivityStoreTests, SavedCopyNoticeTests, SendBeforeReadTests, NavigationPageReaderTests, ManifestReaderTests, HubConnectionTests, HubSessionTests, MutationTestSupport, QuestionAndApprovalStoreTests.
- Names and grep only: the other files, including AttentionTests, DemoHubTests, DemoSettingsTests, ComposerStoreTests, WaitingMessageTests, PairingFlowTests, BoardSearchTests, ActivityRowsTests, HubsStoreTests, JobOutputTests, NotesControllerTests, TasksStoreTests. Only the first 60 lines of the generated codecs were opened. More local duplication may exist in these.

## Findings

### ios-swift-1-1 (high, slow): "nothing was saved" is proved by sleeping in real time

`T/App/ConversationRefresherTests.swift`: 227-231 (10 x 50 ms, then 1.5 s), 243 (1.5 s), 276 (2 s), 498-501 (60 x 10 ms), 543-546 (3 x 10 ms). That is at least 6.1 s of fixed sleep in three tests plus one short loop, and `ios/scripts/test-kit.sh` runs with `--no-parallel`, so all of it lands on the run. The windows are also weak: on a loaded host, a wrong save arriving after 1.5 s passes.

Cause: `AppHarness` defaults to `appClock: SystemSessionClock()` (`T/App/AppTestSupport.swift:72,117`), so the refresher's one-second `writeDelay` (`Sources/EvenerCore/App/ConversationRefresher.swift:49`) is real. BackgroundRefreshTests already passes `ManualClock()` (lines 56, 82, 98, 124, 153).

Fix: pass a `ManualClock` as `appClock` in the two clearing tests (213, 259), advance it well past `writeDelay` and the next pass, settle, then assert empty. In the two rig loops replace the sleep with a settle after each advance. Keep every assertion.

Proof: drop the hold that `clearDownloadedHistory` places on the refresher; both clearing tests must fail. Make a failed history read retry; `aHistoryTheHubKeepsFailingIsNotPolled` must fail.

### ios-swift-1-2 (medium, duplicate-helpers): four wait helpers and thirteen hand-written deadline checks

- `eventually` (`T/Support/SessionHarness.swift:86`), 297 awaits
- `settled(_ what:)`, throws (`T/App/AppTestSupport.swift:16`), 468
- `until` (`T/Board/BoardFixtures.swift:285`), 194
- `settled { } -> Bool` (`T/Mutation/MutationTestSupport.swift:179`), 65

The last one gives up after 500 yields whatever the time limit, so host load can decide the result; `waitBackstop()` says in its comment that wall time must never do that. It also shares a name with a helper that behaves differently.

All four take synchronous conditions, so tests asking an actor a question write their own loop with a 5 s or 30 s deadline: ConversationRefresherTests 135, 172, 218, 239, 253, 264, 282, 396; RefresherSendBeforeReadTests 29, 51; BackgroundRefreshTests 249; AppModelTests 446; SendBeforeReadTests 38.

Fix: add one async-condition wait beside `settled(_ what:)`, bounded by `waitBackstop()`, and delete the loops. Then move the 65 yield-bounded calls to `settled(_ what:)` and delete that helper. Do not merge `eventually` with the polling helpers: it deliberately reports a condition that became true with no observable change. `until` and `settled(_ what:)` can merge later.

### ios-swift-1-3 (medium, never-runs): CI builds a live hub and runs two of the eleven live tests

`.github/workflows/ios-swift.yml:87` passes a `--filter` naming two AppModelLiveTests. `ios/scripts/test-live.sh:34` defaults to every live suite. Skipped in CI: seven AppModelLiveTests (`T/App/AppModelLiveTests.swift`: directory browser 69, transcript defaults and stale patch 112, shortcuts 146, administration screens 167, editors round trip 193, background stay 229, wrong token 244) and both LiveHubTests (`AppWireTests/LiveHubTests.swift:46,65`). These are the only checks of the Swift client against the real Go hub for those methods. No other workflow names them.

Fix: remove the filter. The step already has a 15 minute limit and every live suite has its own one or two minute limit per test. Run the full set several times first; `theAppModelConnectsAndLoadsTheHubsEmptyBoard` needs a hub with no sessions, and none of the others starts one.

### ios-swift-1-4 (medium, coverage-tracking): no coverage number exists for the Swift package

`ios/scripts/test-kit.sh` runs `swift test` without `--enable-code-coverage`, and a grep for `enable-code-coverage`, `xccov` and `llvm-cov` over `ios`, `scripts`, `.github`, the Makefile and `docs/developing-evener` finds nothing. The installed toolchain supports `--enable-code-coverage` and `--show-codecov-path` (checked with `swift test --help`).

Fix: add `--coverage` to test-kit.sh. It enables coverage, reads the exported JSON, and prints line coverage per source target with `Generated/` left out. Report only, no floor.

### ios-swift-1-5 (medium, duplicate-helpers): eight persistence fakes wrap InMemoryPersistence

`T/App/TranscriptDisplayStoreTests.swift:192`, `T/App/OfflineConversationTests.swift:182`, `T/App/ConversationCacheTests.swift:289` and `:327`, `T/App/ConversationRefresherTests.swift:763`, `T/Launch/LaunchHarness.swift:159`, `T/Mutation/MutationOutboxStoreTests.swift:488`, `T/Launch/LaunchFormGuardTests.swift:9`. Each forwards load, save and remove and differs in one hook.

Fix: move `FlakyPersistence` to `T/Support/`, and give it one `beforeSave: (key, value) throws` closure. Refusing, first-write-fails, counting and blocking become closures at the call site. Preserve three details: `FailingPersistence` also refuses removes; `FailedReplacement` tracks the live key set; `CountingPersistence` counts attempts. Leave `StalledWrites` if its release logic does not get shorter.

### ios-swift-1-6 (medium, missing-kit): HubScope over a BoardHarness is written out 29 times

ConversationDecisionTests 104; TranscriptPresentationTests 796, 1058, 1082; PendingQuestionBodyTests 55; SessionCommandsTests 21, 88, 129, 187, 218, 276; SavedWorkRecoveryTests 12, 56; SessionNotificationTests 292; WorkspaceFileTests 102, 133; WorkingFileTests 261, 289, 315; SessionRepositoryTests 51, 72; AwaitingAnswerTests 15; DelegateConversationIdentityTests 20, 50; AppModelTests 614 (all `T/App`); `T/Board/BoardManagementTests.swift` 452, 491, 516; `T/Activity/NotesControllerTests.swift:229`. FoldStateTests 140 in the sibling slice is another.

Fix: `BoardHarness.scope(hub:persistence:)` with defaults for the hub, settings and conversation cache. Sites that pass something unusual keep the full call.

### ios-swift-1-7 (medium, missing-kit): AppDependencies is hand-built at 13 sites outside the harness

ConversationDecisionTests 39; AppModelLiveTests 102, 249; ConversationRefreshBenchmark 30; OfflineConversationTests 47, 107; AppModelTests 16, 38, 122, 221; SavedCopyNoticeTests 54; BackgroundRefreshTests 180, 354. They repeat the in-memory credentials, the `hubs.installed` marker and the client info that `AppHarness.init` builds at `T/App/AppTestSupport.swift:88`.

Fix: one `testDependencies(saved:keyValues:persistence:http:)` in AppTestSupport, used by AppHarness.init too. A first-run test must still be able to omit the installed marker.

### ios-swift-1-8 (medium, organization): LaunchStoreTests repeats its fixture 77 times

`T/Launch/LaunchStoreTests.swift`, 2,109 lines, 82 tests. 77 `await hub.connect()`, 77 `hub.shutDown()`, 55 `let store = makeStore(hub)`. A `try` that throws skips the shutdown. The draft key is spelled as a literal 12 times (970, 1239, 1297, 1313, 1333, 1362, 1390, 1636, 1657, 1683, 1740, 1841) although `LaunchStore.draftKey(hubID:)` exists.

Fix: `withLaunch(features:auto:) { hub, store in }`, which connects and always shuts down; use `draftKey(hubID:)`, with one test keeping the literal because the key is persisted. Then split into starting, hosts and drafts files. Move the file-scope helpers other suites use into LaunchHarness.

### ios-swift-1-9 (low, duplicate-tests): two diagnostic tests are one table

`aRefusedStartKeepsTheHarnessDiagnostic` (1414) and `anUncertainStartKeepsTheHarnessDiagnostic` (1437) differ only in the error envelope and expected problem. Fold into one test with two rows. `aBlockedUncertainStartKeepsItsHarnessDiagnosticWhenTheSourcesRefresh` (1554) stays: it covers the source refresh.

Proof: drop the diagnostic from `.notStarted`, then from `.uncertain`; each must fail its own row.

### ios-swift-1-10 (medium, coverage-gap): the harness permission store lacks three tests its twin has

`Sources/EvenerCore/Composer/AcpPermissionStore.swift` has the same decide, reread and dispose states as ApprovalStore. AcpPermissionStoreTests has five tests (38, 61, 76, 85, 103). ApprovalStore also has `aFailedRereadStaysUnconfirmedUntilARereadSucceeds` (`T/Composer/QuestionAndApprovalStoreTests.swift:332`), `aCardTheRereadRemovedIsNotSent` (345) and `lateAnswersAfterDisposalChangeNothing` (356). So the `catch` in `reread()` and the `guard !disposed` after each await have no direct test.

Fix: add the three tests to AcpPermissionStoreTests with the existing fakes. Two callers do not justify merging the stores.

### ios-swift-1-11 (medium, organization): shared fixtures live inside topical test files

`BoardHarness` is in `T/Board/BoardStoreTests.swift:12` and used by 20 other files. `RecordingNotifications` is in `T/App/SessionNotificationTests.swift:13` and used by AppTestSupport. `FakeThreadSource` is in `T/Mutation/MutationRuntimeTests.swift:906` and used by four Composer suites. `textIntent` (`T/Mutation/MutationOutboxStoreTests.swift:15`), `threadModel` (`T/Composer/ComposerStoreTests.swift:7`), `hubError` (`T/Thread/HistoryPagingTests.swift:9`) and `wireJSON` (`T/Thread/ThreadOrderingTests.swift:182`) follow the same pattern. testing.md asks for helpers in a helpers file.

Fix: pure moves into BoardFixtures, AppTestSupport, MutationTestSupport and `T/Support/`. Do it before the fixes above touch the same helpers.

### ios-swift-1-12 (low, duplicate-helpers): SteppedClock is a subset of ManualClock

`T/Demo/DemoTestSupport.swift:10-63` implements sleep, cancel and advance as `T/Support/ManualClock.swift` does. `SessionClock` refines `ConnectionClock`, so ManualClock fits every place. Replace the 11 uses in 10 files and delete the class. Separately, `PairingTestClock.sleeper()` (`T/Hubs/Support/PairingTestClock.swift`) waits on a continuation that ignores cancellation, so a missing sleeper hangs past the suite's time limit. Give it the cancellation handler ManualClock's wait has.

### ios-swift-1-13 (low, duplicate-helpers): repeated submit and open-the-long-demo blocks

MutationRuntimeTests repeats `submit(.send, to: testTarget, input: text(...), barrier: runtime.stopBarrier(for: testTarget.ref))` about 26 times. TranscriptPresentationTests has `longConversation()` (8) but inlines open, set detail level and wait at 100, 140, 273, 1164, 1237 and 1283; the set-and-wait pair appears 13 times. Fix: file-local `send(_:)` and `longConversation(at:)`.

### ios-swift-1-14 (low, duplicate-helpers): BoardManagementTests repeats the started-board preamble

About seven tests hand-write harness, store, start, connect, boot answer and wait, which `started()` in BoardStoreTests already does. Move `started()` beside BoardHarness and use it.

### ios-swift-1-15 (low, slow): demo time is paced with 10 ms sleeps

`AppHarness.advancing` (`T/App/AppTestSupport.swift:153`) and `T/App/SessionNotificationTests.swift:144,186` sleep 10 ms for every simulated step because nothing says when the demo hub has finished one. Try a settle in place of the sleep first, as in finding 1. Add a signal to the demo hub only if that proves unreliable.

### ios-swift-1-16 (low, dead-code): empty file and three benchmark switches

`T/EvenerCoreTests.swift` holds two imports and no test; delete it. ConversationRefreshBenchmark (261 lines) runs only with `EVENER_BENCHMARKS=1`, while TranscriptBenchmarks in the sibling slice uses `EVENER_TRANSCRIPT_BENCHMARKS=1`. No document or script mentions either. Use one variable and add a line to the iOS testing notes.

## Considered and left alone

- Conformance and recorded-frame suites: generated or data-driven, each axis (round trip, empty, null, unknown, mistyped) catches a different decoder fault.
- ApprovalStore and AcpPermissionStore tests: near clones of near-clone production code. Both sets are needed.
- `SentFrame` and a manual clock exist in both AppWireTests and EvenerCoreTests. Sharing needs a support target in Package.swift, and there are two callers.
- LiveHubTests and AppModelLiveTests both check a wrong token, at the connection and at the app model.
- No product defect was found.

## Recommended sequence

1. Remove the sleeps (1) and drop the CI filter (3). Independent, small.
2. Move shared fixtures (11, 16). Pure moves.
3. Waits (2), fakes (5), clocks (12).
4. Scope and dependency builders (6, 7), then the local folds (13, 14).
5. LaunchStoreTests fixture, table and split (8, 9).
6. Permission store tests (10), coverage option (4), demo pacing (15).

Estimated net change: about -590 lines, with 45 added for coverage tooling and 60 for new tests included.

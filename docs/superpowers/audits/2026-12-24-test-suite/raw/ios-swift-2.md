# ios-swift-2: transcript, thread, markdown, view and UI tests

Slice: 151 files, 33,774 lines. Paths are relative to `ios/`. `Core` is `Packages/EvenerKit/Tests/EvenerCoreTests`, `Views` is `Packages/EvenerUI/Tests/EvenerViewTests`. Nothing was run: every number is a source count, and no speed was measured.

## Health

The package tests are good. They share real kits (`ThreadTestKit.Kit`, `FakeThreadWire`, `ManualClock`, `TranscriptFixtures`, `RecordedThread`), read wire fixtures recorded by Go, name one rule per test and use parameters well. The big problem is outside the packages: 317 of the 344 UI test functions run in no CI job. After that come an oversized `TranscriptTests.swift` and setup repeated across the view tests.

## Inventory

| Area | Size | Runs in CI |
|---|---|---|
| `UITests` | 9,248 lines, 344 test functions | 1 per PR, 26 nightly |
| `UITests/TranscriptTests.swift` | 4,017 lines, 128 tests | none |
| EvenerKit tests (thread, transcript, markdown, pairing) | largest: TranscriptBlockTests 1,664, ThreadStoreTests 1,203 | `ios-swift.yml` kit job |
| `Views` and ShareTests | simulator targets | `ios-swift.yml` simulator job |

What I read:

- **In full:** EvenerUITestCase, TranscriptRowsTests, ActionStretchDemoTests, ToolSummaryTests, TestSupportTests, ThreadOrderingTests, ThreadResumeRecoveryTests, FakeThreadWire, the fixtures, the three benchmarks in the slice, StreamingTests, LiveObjectTapsTests, SettingsTests.
- **Nearly all:** ThreadStoreTests, MarkdownStreamTests.
- **In part:** TranscriptTests (about half), TranscriptBlockTests, ThreadHistoryTests, NotificationRowFactsTests, InlineToolDetailsTests, DockTests, BoardTests, EvidenceTests, FoldStateTests, ThreadSubscriptionTests, ToolEvidenceTests, SteeringNotificationTests.
- **Setup excerpts and grep only:** most other `Views` files.
- **Counts only or not opened:** HubPairingTests, ShareTests, SessionRows, TranscriptEndWatch, AgentLink, SystemNotice, ThreadReducer, HistoryPaging, and the remaining UITests files.

## Findings

### ios-swift-2-1. 317 of 344 UI tests run in no CI job (high, never-runs)
- Where: `.github/workflows/ios-swift.yml:120`, `.github/workflows/ios-board-nightly.yml:22`, `UITests/TranscriptTests.swift:1`.
- Evidence: a grep for `EvenerUITests` under `.github` returns two lines: `ShellTests/testOpeningASessionAndSendingALine` and nightly `BoardTests` (26 tests). `grep 'func test' UITests/*.swift` counts 344. Five of the missing tests are live opt-in checks (`LiveObjectTapsTests`), which leaves 312 demo-hub tests run only by hand through `ui-test.sh`.
- Plan: extend the nightly to a matrix of classes through the existing `test-ci-simulator.sh`. Expect old failures: run the target once by hand, then fix or delete each failure. Add classes as they go green. The README should say which UI tests CI runs.
- Net: +25.

### ios-swift-2-2. `TranscriptTests.swift` holds 13 topics in 4,017 lines (medium, organization)
- Where: MARKs at `UITests/TranscriptTests.swift:9, 194, 538, 1114, 2367, 2584, 2692, 2741, 2787, 3538, 3691, 3773, 3978`.
- Evidence: the testing guide's size guide is about 2,500 lines. Find alone is 751 lines (2787-3538).
- Plan: move whole sections to `TranscriptFindTests`, `TranscriptNotificationTests`, `TranscriptFoldTests`, `TranscriptScrollTests` and `TranscriptHeadingTests`. Shared private helpers go to an `EvenerUITestCase` extension in one file. Move only: the set of test names stays identical. This also gives the nightly matrix even shards.
- Net: about +30.

### ios-swift-2-3. The demo app setup is copied 12 times in 10 view-test files (medium, missing-kit)
- Where: `Views/ApprovalInViewTests.swift:34`, `CardButtonLayoutTests.swift:67`, `CompletionStripTests.swift:16`, `ErrorEventRowTests.swift:46`, `InlineToolDetailsTests.swift:65`, `NotificationFindPassageTests.swift:59, 105, 161`, `OpenedStepTextTests.swift:122`, `StepIntentTests.swift:35`, `TranscriptEndRoomTests.swift:18`, `TurnGapTests.swift:65`.
- Evidence: each builds the same `AppModel(dependencies: AppDependencies(...))` with in-memory stores and client name `evener-ios-tests`, then explores the demo, opens a session and releases it. `ApprovalInViewTests:43` and `CardButtonLayoutTests:76` also copy a 500-round, 10 ms poll for a pending approval. EvenerKit's `AppHarness` is in another package's test target, so it cannot be imported.
- Plan: one `withDemoConversation(_ scenario:, _ session:, body:)` in `Views`, grown from the private `demo()` in `OpenedStepTextTests`. It owns leave and release.
- Net: -60.

### ios-swift-2-4. Hosted-window and fixed-count run-loop pumps are copied (medium, flaky-risk)
- Where: `Views/ApprovalInViewTests.swift:52`, `ComposerQuoteCaretTests.swift:66`, `LiteralTypingTests.swift:13`, `NotificationFindPassageTests.swift:173`, `OpenedStepTextTests.swift:149`, `PassageLineTests.swift:36`, `TimePullTests.swift:23`, `TranscriptEndRoomTests.swift:49`, `MermaidBlockTests.swift:70`.
- Evidence: these build a `UIHostingController` in a `UIWindow` and pump the main run loop a fixed 10 or 20 times for 0.01 s. A count is a time window, so a loaded runner can assert before layout settles. No failure was observed.
- Plan: one `HostedView` helper that owns the window and offers `settle(until:)` with a condition and a backstop. Tests with no natural condition keep a plain `settle()`.
- Net: -50.

### ios-swift-2-5. A Chat hook test repeats one arm of a parameterized test (low, duplicate-tests)
- Where: `Core/Transcript/ActionStretchDemoTests.swift:11-39` and `41-54`.
- Evidence: `atChatAFailedHookIsAMemberAndACountedFailure` checks tallies 5/2 and 1/0 and `memberOf == first.id`. The `.chat` argument of `aFailedHookIsACountedFailureInsideItsStretch` checks the same three facts plus `isLastMember`.
- Plan: delete the Chat test, and have the survivor use `transcriptRows(at:)` (line 215) in place of its inline setup.
- Proof: stop counting a failed hook in the tally at Chat; the survivor's `.chat` case must fail.
- Net: -20.

### ios-swift-2-6. An apply-patch test is nearly covered by the table below it (low, duplicate-tests)
- Where: `Core/Transcript/TranscriptRowsTests.swift:438-452` and `456-482`.
- Evidence: the table already has "patch, delete", "patch, arguments left out" and "patch, no arguments". Only `bodyOmitted = true` with nil arguments, and with a deletion, are new in the separate test, because the table sets `bodyOmitted` only for empty arguments.
- Plan: add an `omitted` column and those two rows, then delete the test.
- Proof: count a deleted file as zero lines when the body is omitted; the new row must fail.
- Net: -12.

### ios-swift-2-7. A Markdown prefix test is contained in the identity test (low, duplicate-tests)
- Where: `Packages/EvenerKit/Tests/EvenerMarkdownTests/StreamingTests.swift:196` (`everyPrefixOfARealisticReplyParses`) and `:209` (`earlierBlockIdentitiesNeverChangeWhileStreaming`).
- Evidence: the first parses every prefix of `StreamingCorpus.reply` and checks that the full streaming parse equals the plain parse. The second runs over `[StreamingCorpus.reply] + shortReplies`, parses the same prefixes with checks on each, and ends with the same equality.
- Plan: delete the first.
- Proof: make the streaming parse of a finished reply differ from the plain parse; the identity test's last line must fail.
- Net: -10.

### ios-swift-2-8. Watch and job notification frames are written out by hand (medium, duplicate-helpers)
- Where: `Core/Transcript/NotificationRowFactsTests.swift:245, 277, 309, 333, 351, 376, 395, 420, 441, 470, 889`, `Core/Transcript/TranscriptBlockTests.swift`, `Core/Transcript/SteeringNotificationTests.swift`.
- Evidence: 11 `watch_send` frames in NotificationRowFactsTests and 2 in TranscriptBlockTests repeat an 8 to 9 line header (watch, delivery and job ids, trigger, note, provenance). `<job-notification` appears 31 times in NotificationRowFactsTests, 15 in SteeringNotificationTests and 6 in TranscriptBlockTests.
- Plan: a `watchSend(job:trigger:note:body:)` builder beside `TranscriptFixtures`. Keep at least one frame literal per kind, so a builder mistake cannot hide a parser change. Tests that pin malformed or unusual headers stay literal. `anOutputMatchShowsTheMatchedLineFromItsReason` (45) and `anOutputMatchWithNoExcerptShowsTheMatchedText` (119) become two rows of one table.
- Net: -80.

### ios-swift-2-9. The full `Notice` value is hand-built at seven sites (low, duplicate-helpers)
- Where: `Core/Transcript/TranscriptBlockTests.swift:548, 580, 600, 621`, `Core/Transcript/SystemNoticeTests.swift:74, 93`, `Views/TurnGapTests.swift:20`.
- Evidence: the four TranscriptBlockTests sites are local functions spelling out all 13 fields to vary one or two.
- Plan: `makeNotice(...)` with defaults in `TranscriptFixtures.swift` for the six EvenerKit sites. TurnGapTests is in another package and keeps its own. I saw the SystemNoticeTests sites only by grep.
- Net: -40.

### ios-swift-2-10. `ThreadStoreTests` repeats its reopen setup and holds presentation tests (medium, organization)
- Where: `Core/Thread/ThreadStoreTests.swift:73, 96, 131, 152` (reopen preamble), `98, 166, 187, 889, 986, 1020` (the same long `WireMethod` spelling), `830, 927, 979` (presentation tests).
- Evidence: four delta-reopen tests start with save, release and wait for unsubscribe. The six-times-repeated `evenerThreadHistoryItemsFetch` type is also written in ThreadResumeRecoveryTests and `App/TranscriptPresentationTests`. Lines 830-1070 are mostly about `TranscriptPresentation`, with five of its constructions there.
- Plan: add `reopenedFromCheckpoint()` to the suite and a typed `historyItemsFetch` constant to `ThreadTestKit`. Move the Find, fold and passage tests to the presentation tests.
- Net: -50.

### ios-swift-2-11. Ordering stress loops run 2,500 rounds on every kit run (medium, slow)
- Where: `Core/Thread/ThreadOrderingTests.swift:92-127` and `135-150`; `Core/Thread/ThreadStoreTests.swift:288`.
- Evidence: `for round in 1...2000` and `for round in 1...500`, in a suite `test-kit.sh` runs with `--no-parallel`. `aReadIsFoldedBeforeTheFrameThatFollowsItsAnswer` checks the read-then-frame order deterministically.
- Plan: time both tests first. If they matter, find the smallest count that still catches the seeded bug reliably, and keep that. Do not delete them: they cover real scheduling, which the deterministic test does not.
- Proof: apply a read off the ordered path; both the reduced loop and the deterministic test must fail.
- Net: 0.

### ios-swift-2-12. `TestSupportTests` tests test-only helpers (low, over-testing)
- Where: `Core/Support/TestSupportTests.swift:20-177`, sleep at 71.
- Evidence: 14 tests, 189 lines, whose subjects are `eventually`, `until` and `ManualClock`. The testing guide says never to test test-only helpers. One test sleeps 300 ms.
- Plan: delete the file, as the guide directs. The cost is real: a helper that stops reporting a timeout would weaken many tests unnoticed. If Jesse wants an exception, keep only the two backstop tests (27, 89).
- Net: -189.

### ios-swift-2-13. A test over every recorded step asserts nothing (low, weak-oracle)
- Where: `Core/Transcript/ToolSummaryTests.swift:151-156`.
- Evidence: the loop body only discards `ToolSummary(step, cwd:)` and `ToolEvidence(step, cwd:)`, so it fails only on a crash.
- Plan: assert a rule that holds for every step, such as non-empty shown text. Check the rule against the fixtures first.
- Net: +2.

### ios-swift-2-14. The long-notice opening is copied into three UI tests (low, duplicate-helpers)
- Where: `UITests/TranscriptTests.swift:1337, 1383, 1433`.
- Evidence: the same launch, wait, filter and count check (about seven lines) precede each test, and all three take the second-to-last notice.
- Plan: a private `lastTurnNotices()` returning the long and short notices.
- Net: -10.

### ios-swift-2-15. UI tests set transcript detail by driving Settings (medium, slow)
- Where: `UITests/TranscriptTests.swift:3571-3578`.
- Evidence: `setTranscriptVerbosity` is called 28 times. Each call opens a screen, scrolls, taps, waits and closes two levels. The README's launch-argument table has no argument for it, and `DebugScreen.swift` has no match for verbosity. The setting itself is tested in `UITests/SettingsTests.swift` (`testVerbositySelectionSurvivesClosingSettings`).
- Plan: a debug launch argument beside the existing ones that calls `TranscriptDisplayStore.setLocal`. Tests that change the level mid-run keep the Settings route. This is debug-only app code, so it should land with its callers.
- Net: -30.

### ios-swift-2-16. Fixed sleeps and relaunch loops in `TranscriptTests` (low, flaky-risk)
- Where: `UITests/TranscriptTests.swift:68, 1281, 1323, 2048, 2534` (sleeps), `486-500, 1262-1299, 1304-1328, 2071` (repeat loops).
- Evidence: five `Thread.sleep` calls of 0.5 to 4 s, and loops that repeat a scenario three to six times to catch an intermittent fault. Comments justify some: querying the screen lays the list out and hides the fault. `README.md` says UI tests wait "without sleeping".
- Plan: keep each justified sleep. For each loop, look for a kit or view test that reproduces the fault once; if one exists, cut the loop to one pass.
- Net: -15.

### ios-swift-2-17. No Swift coverage is collected (medium, coverage-tracking)
- Where: `ios/scripts/test-kit.sh`, `ios/scripts/test-ci-simulator.sh`, `ios/project.yml`.
- Evidence: a grep over `ios`, `.github`, `scripts`, `Makefile` and `docs/developing-evener` for `code-coverage`, `enableCodeCoverage`, `gatherCoverage`, `llvm-cov`, `xccov` and `codecov` finds no Swift use, and `project.yml` has no coverage setting.
- Plan: collect coverage in the existing kit job with Swift Package Manager's own coverage option and print one total per target. No new floor and no new gate script. Simulator coverage can wait.
- Net: +10.

### ios-swift-2-18. Benchmarks use three opt-in names (low, organization)
- Where: `Core/Transcript/TranscriptBenchmarks.swift:12`, `Packages/EvenerKit/Tests/EvenerMarkdownTests/StreamBenchmarks.swift:13`, `Core/Thread/ThreadDeltaCostBenchmark.swift:17`, `Core/App/ConversationRefreshBenchmark.swift:19`.
- Evidence: `EVENER_TRANSCRIPT_BENCHMARKS`, `EVENER_MARKDOWN_BENCHMARKS`, and `EVENER_BENCHMARKS` twice. No CI job sets them.
- Plan: use `EVENER_BENCHMARKS` for all four and pick a suite with the test filter.
- Net: 0.

## Look-alikes to keep

- `findReadsARealOutputMatchWatchFrameAndShowsTheMatchingLine` (TranscriptBlockTests) and `findReadsARealOutputMatchFrameAndItsNoteOnce` (NotificationRowFactsTests) share a frame. One pins the passage shown, the other the search text.
- The 600 seeded cases in `MarkdownStreamTests` compare the incremental parser with the pure one. They are deterministic and check a different component from `StreamingTests`.
- Demo content strings in UI tests are mostly fixture data, not UI copy.

## Order

1. Delete the three duplicates (5, 6, 7) and strengthen the empty oracle (13).
2. Add the view-test kit (3, 4).
3. Split `TranscriptTests` (2) with its helper (14).
4. Run the UI target by hand, fix it, and grow the nightly (1), adding the launch argument (15) if the run is slow.
5. Fixture builders and `ThreadStoreTests` (8, 9, 10).
6. Coverage output (17), benchmark names (18), measured ordering loops (11), sleeps (16).
7. Ask Jesse about `TestSupportTests` (12).

import XCTest

/// The conversation's transcript, header and toolbar, on the demo hub.
///
/// The transcript is a lazy list, which keeps rows it has prepared beyond
/// the edges of the screen. Such a row exists for a test without being seen
/// by a person, so these tests ask for rows that are on screen.
final class TranscriptTests: EvenerUITestCase {
    // MARK: Helpers

    /// The elements matching `predicate` that are on screen now, top first.
    /// The transcript runs under its bars, so an element counts only where
    /// it starts below the bars at the top and above the dock: there a tap
    /// reaches it and a person sees it.
    private func onScreen(_ predicate: NSPredicate) -> [XCUIElement] {
        let area = readableArea()
        return app.descendants(matching: .any).matching(predicate).allElementsBoundByIndex
            // By frame, not by isHittable: asking a row that is moving
            // (a scroll, a rotation) whether it can be tapped fails the test.
            .filter {
                $0.exists && !$0.frame.isEmpty && $0.frame.minY >= area.minY && $0.frame.minY < area.maxY
                    && $0.frame.maxX > area.minX && $0.frame.minX < area.maxX
            }
            .sorted { $0.frame.minY < $1.frame.minY }
    }

    /// The part of the transcript no bar covers.
    private func readableArea() -> CGRect {
        var area = waitFor("transcript").frame
        // The bar across the top; on a Duo's cover the system's vertical bar
        // beside the content is a navigation bar too, and covers nothing.
        let bars = app.navigationBars.allElementsBoundByIndex.filter { $0.exists && $0.frame.width > area.width / 2 }
        // The live status can extend below the compact title.
        let headings = [element("conversation.heading"), element("conversation.status")].filter(\.exists)
        let top = (bars.prefix(1) + headings).map(\.frame.maxY).max() ?? area.minY
        if top > area.minY {
            area = CGRect(x: area.minX, y: top, width: area.width, height: max(0, area.maxY - top))
        }
        let dock = element("dock.field")
        if dock.exists, dock.frame.minY < area.maxY {
            area.size.height = max(0, dock.frame.minY - area.minY - 40)
        }
        return area
    }

    /// The topmost element with `identifier` that is on screen, if any.
    private func onScreen(_ identifier: String) -> XCUIElement? {
        onScreen(NSPredicate(format: "identifier == %@", identifier)).first
    }

    /// The topmost row of the transcript that is on screen.
    private func topRow(file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let rows = onScreen(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.row."))
        XCTAssertFalse(rows.isEmpty, "no row of the transcript is on screen", file: file, line: line)
        return rows[0]
    }

    /// The topmost row on screen that says something, to find it again by
    /// what it says: a code block or a table is a row with no label.
    /// It waits for a fling to come to rest first, so the row is the one the
    /// person stopped on.
    private func readingRow(file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let predicate = NSPredicate(format: "identifier BEGINSWITH %@ AND label != ''", "transcript.row.")
        var rows = onScreen(predicate)
        for _ in 0..<10 {
            Thread.sleep(forTimeInterval: 0.5)
            let again = onScreen(predicate)
            let settled = again.first.map { $0.label == rows.first?.label && $0.frame == rows.first?.frame } ?? false
            rows = again
            if settled { break }
        }
        XCTAssertFalse(rows.isEmpty, "no row of the transcript with a label is on screen", file: file, line: line)
        return rows[0]
    }

    /// The row on screen that reads `label`, if it is still there.
    private func row(reading label: String) -> XCUIElement? {
        onScreen(NSPredicate(format: "identifier BEGINSWITH %@ AND label == %@", "transcript.row.", label)).first
    }

    /// Scrolls the transcript toward its beginning until an element with
    /// `identifier` is on screen, and returns it.
    @discardableResult
    private func scrollBack(
        to identifier: String, swipes: Int = 16, file: StaticString = #filePath, line: UInt = #line
    ) -> XCUIElement {
        let transcript = waitFor("transcript", file: file, line: line)
        for _ in 0..<swipes {
            if let found = onScreen(identifier) { return found }
            // A fling can carry a short transcript past every match to its
            // top. Once one is prepared, drag by less than a screen instead,
            // fast: a slow drag can become a touch and hold.
            if element(identifier).exists {
                drag(transcript, by: readableArea().height * 0.75, velocity: .fast)
            } else {
                transcript.swipeDown()
            }
        }
        guard let found = onScreen(identifier) else {
            XCTFail("never scrolled into view: \(identifier)", file: file, line: line)
            return element(identifier)
        }
        return found
    }

    /// Sends the draft once the keyboard is up. Send rises with the keyboard,
    /// and a tap on its way up misses it.
    private func sendOnceTheKeyboardIsUp() {
        waitForKeyboard()
        tap("dock.send")
    }

    /// Opens the demo's long conversation and waits for its transcript.
    /// `measuring` has the transcript measure its own scrolling.
    private func openLongConversation(measuring: Bool = false) {
        if measuring {
            launch("-demo", "-session", "long", "-transcriptMeasure", "YES")
        } else {
            launch("-demo", "-session", "long")
        }
        waitFor("transcript")
        waitFor(first("transcript.row."))
    }

    /// Opens the Board's first session at rest, and returns its row's
    /// identifier, to find the same session on the Board again.
    private func openARestingSession(verbosity: String? = nil, textSize: UIContentSizeCategory? = nil) -> String {
        if let verbosity {
            if let textSize {
                launch("-demo", "idle", "-sheet", "settings",
                       "-UIPreferredContentSizeCategoryName", textSize.rawValue)
            } else {
                launch("-demo", "idle", "-sheet", "settings")
            }
            setTranscriptVerbosity(verbosity)
        } else {
            launch("-demo", "idle")
        }
        let session = waitFor(first("board.row.", in: waitFor("board.section.recent"))).identifier
        // By its identifier: the query for the first row answers again at
        // the tap, and the Board may have reordered by then, so tapping
        // the query can open another session than the one this test follows.
        tap(session)
        waitFor(first("transcript.row."))
        return session
    }

    private func backToTheBoard() {
        // Back is in the navigation bar, or in the system's vertical bar on
        // a Duo's cover.
        waitFor(app.buttons["BackButton"].firstMatch).tap()
        let title = waitFor("board.title")
        waitUntilGone(element("transcript"))
        waitUntilStill(title, "the Board came to rest")
    }

    /// The most recent session can fit on one screen. Leave a place in
    /// the long conversation, then find that same session by its title.
    private func leaveAndReopenHistory() -> String {
        openLongConversation()
        let title = waitFor("conversation.title").label
        let transcript = element("transcript")
        transcript.swipeDown()
        transcript.swipeDown()
        waitFor("transcript.jumpToLatest")
        let reading = readingRow().label
        shot("transcript-place-left")
        backToTheBoard()
        openBoardPalette()
        waitFor("palette.query").typeText(title)
        waitFor(first("palette.session.")).tap()
        waitFor("transcript.jumpToLatest")
        return reading
    }

    /// Opens the command palette from the Board. Focusing its search field
    /// attaches the simulator's hardware keyboard so Cmd-K reaches the app.
    private func openBoardPalette() {
        let field = app.searchFields.firstMatch
        if !field.exists {
            waitFor("board.newSession")
            let bars = [app.navigationBars, app.toolbars].map {
                $0.containing(.button, identifier: "board.newSession").firstMatch
            }
            let bar = bars.first(where: \.exists) ?? bars[0]
            bar.buttons.matching(NSPredicate(format: "identifier == ''")).firstMatch.tap()
        }
        waitFor(field).tap()
        pressShortcut("k", modifiers: .command)
    }

    // MARK: Reading

    private func openFullWorkingTranscript() {
        launch("-demo", "idle", "-session", "working", "-sheet", "settings")
        tap("settings.verbosity")
        tap("settings.verbosity.full")
        tapBack(inSheet: "sheet.settings")
        tap("sheet.settings.done")
    }

    func testWhiteboardAndOutgoingMessageKeepTheirContentAndDestination() {
        openFullWorkingTranscript()
        let note = revealRecordedCall("notes_agent_set")
        waitFor(first("transcript.agentNote", in: note))
        waitFor(first("whiteboard.next.1", in: note))
        XCTAssertFalse(first("transcript.toolOutput", in: note).exists)
        shot("inline-whiteboard")
        waitFor(first("transcript.step.evidence", in: note)).tap()
        waitFor(first("whiteboard.now", in: waitFor("evidence.agentNote")))
        shot("evidence-whiteboard")
        tap("BackButton")

        // A message to an agent is a row that goes to the agent; its full
        // record, the agent and what was said, is on its details page.
        let send = recordedLinkRow("delegate_send")
        waitFor(first("transcript.go.agent.", in: send))
        shot("inline-agent-message")
        launch("-demo", "idle", "-session", "working", "-push", "evidence:delegate_send")
        waitFor(first("evidence.go.agent."))
        waitFor("evidence.outgoingMessage")
        XCTAssertFalse(element("evidence.output").exists)
        shot("evidence-agent-message")
    }

    /// A job list names no file or command, so its opened call shows the
    /// filter it was called with beside the jobs it found. The preview lists
    /// both of the filter's types, so nothing marks it as cut.
    func testAnOpenedJobListShowsItsFilterAndItsJobs() {
        openFullWorkingTranscript()
        let list = revealRecordedCall("job_list")
        waitFor(first("transcript.go.agent.", in: list))
        let arguments = first("transcript.toolInput", in: list)
        XCTAssertTrue(arguments.waitForExistence(timeout: Self.patience), "the opened list does not show its filter")
        let types = arguments.descendants(matching: .any)["tool.field.type"].firstMatch
        XCTAssertTrue(types.exists)
        shot("inline-job-list-filter")
        for type in ["shell", "delegate"] {
            XCTAssertTrue(types.staticTexts[type].exists, "the filter does not list \(type)")
        }
        XCTAssertFalse(arguments.descendants(matching: .any)["tool.more"].firstMatch.exists,
                       "a filter that all fits is marked as cut")
    }

    /// A job's status holds more fields than a preview lists. One line marks
    /// what the result leaves out; the one argument fits.
    func testAnOpenedJobStatusMarksWhatItsPreviewLeavesOut() {
        openFullWorkingTranscript()
        let status = revealRecordedCall("job_status")
        let result = first("transcript.toolOutput", in: status)
        XCTAssertTrue(result.waitForExistence(timeout: Self.patience), "the opened check does not show its result")
        let marks = result.descendants(matching: .any).matching(identifier: "tool.more")
        XCTAssertEqual(marks.count, 1, "the result does not mark the fields it leaves out")
        visibleTranscriptAction(marks.firstMatch, named: "tool.more", searchEarlier: true)
        shot("inline-job-status")
        XCTAssertFalse(first("transcript.toolInput", in: status).descendants(matching: .any)["tool.more"].firstMatch.exists,
                       "an argument that fits is marked as cut")
    }

    func testACallsFileLinkKeepsAWholeTargetUnderTheIntentRow() {
        openFullWorkingTranscript()
        let write = revealRecordedCall("write_file")
        let link = waitFor(first("transcript.step.file.", in: write))
        waitUntilStill(link, "the opened write is in place")
        // The block starts inside the intent row's own space, and the row
        // takes the touches at the top of the link. The link's target runs
        // on below its frame by as much, so a touch just under the link
        // still opens the file, and leaves the step open.
        app.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: link.frame.midX, dy: link.frame.maxY + 2)).tap()
        waitFor("file.contents")
        tap("BackButton")
        waitFor(first("transcript.step.file.", in: element(write.identifier)))
        XCTAssertTrue(first("transcript.step.evidence", in: element(write.identifier)).exists)
    }

    func testRecordedWriteFitsTheTranscriptAndOpensItsCompleteEvidence() {
        openFullWorkingTranscript()

        let source = scrollBack(to: "transcript.writeSource")
        let readable = readableArea()
        XCTAssertGreaterThanOrEqual(source.frame.minX, readable.minX)
        XCTAssertLessThanOrEqual(source.frame.maxX, readable.maxX + 1)
        let sourceText = source.staticTexts.firstMatch
        XCTAssertTrue(sourceText.exists)
        let sourceLeading = sourceText.frame.minX
        shot("inline-write-source")

        let file = scrollBack(to: "transcript.step.file.retry-budget.md")
        let record = waitFor(first("transcript.call.write_file."))
        // The kind glyph holds its own column, and everything a step shows
        // stands in the column beside it: the submitted source shares the
        // reading edge of the step's own lines.
        XCTAssertEqual(sourceLeading, file.frame.minX, accuracy: 2)
        waitFor(first("transcript.step.evidence", in: record)).tap()
        waitFor("evidence.writeSource")
        waitFor("evidence.writeReceipt")
        tap("BackButton")
        waitFor("transcript")
    }

    func testAnExchangeSharesOneReadingEdgeAndAgentBylineWithoutAnInlineTime() throws {
        // One request, with a tool call between the two replies, all on one page.
        launch("-demo", "-session", "local:b22fa69c10793c91ac3f60")
        let call = waitFor("transcript.step")
        let sent = waitFor("transcript.row.user")
        XCTAssertFalse(element("transcript.row.time").exists)
        shot("exchange-reading-edge", wholeScreen: true)
        XCTAssertEqual(sent.frame.minX, call.frame.minX, accuracy: 3)
        let text = waitFor(sent.staticTexts.firstMatch)
        XCTAssertFalse(text.label.isEmpty)
        XCTAssertEqual(text.frame.minX, call.frame.minX, accuracy: 3)
        let count = waitFor("transcript.actionGroup")
        XCTAssertFalse(count.label.isEmpty)
        XCTAssertEqual(count.frame.minX, call.frame.minX, accuracy: 3)
        let replies = onScreen(NSPredicate(format: "identifier == 'transcript.row.assistant'"))
        XCTAssertEqual(replies.count, 2)
        for reply in replies { XCTAssertEqual(reply.frame.minX, call.frame.minX, accuracy: 3) }
        let bylines = onScreen(NSPredicate(format: "identifier == 'transcript.byline.agent'"))
        XCTAssertEqual(bylines.count, 1)
        let byline = try XCTUnwrap(bylines.first)
        XCTAssertFalse(byline.label.isEmpty)
        XCTAssertGreaterThan(byline.frame.minY, text.frame.maxY)
        XCTAssertLessThanOrEqual(byline.frame.maxY, try XCTUnwrap(replies.first).frame.minY)
    }

    /// Resolve deep targets before starting the timer. The window follows
    /// the unfolded display's orientation even when the app frame does not.
    private func windowCoordinate(x: CGFloat, y: CGFloat) -> XCUICoordinate {
        let window = app.windows.firstMatch
        let origin = window.frame.origin
        return window.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: x - origin.x, dy: y - origin.y))
    }

    /// A deep element can still be resolving when XCTest fires the timer.
    /// Target the same point on the window so we sample during the hold.
    private func pullLeft(from point: CGPoint, whileHeld check: @escaping @MainActor () -> Void) {
        let start = windowCoordinate(x: point.x, y: point.y)
        let end = start.withOffset(CGVector(dx: -160, dy: 0))
        let sample = Timer.scheduledTimer(withTimeInterval: 2, repeats: false) { _ in
            MainActor.assumeIsolated { check() }
        }
        defer { sample.invalidate() }
        // Finding the matching clock and capturing its pixels can span several snapshots.
        start.press(forDuration: 0.04, thenDragTo: end, withVelocity: .default, thenHoldForDuration: 4)
        XCTAssertFalse(sample.isValid)
    }

    /// The clock stays in the accessibility tree. Look for contrasting
    /// pixels in its otherwise empty gutter in either appearance.
    private func clockContrast(_ clock: XCUIElement) -> Int {
        guard let image = clock.screenshot().image.cgImage else { XCTFail(); return 0 }
        let pixels = grayscale(image)
        return Int(pixels.max() ?? 0) - Int(pixels.min() ?? 0)
    }

    private func grayscale(_ image: CGImage) -> [UInt8] {
        var pixels = [UInt8](repeating: 0, count: image.width * image.height)
        pixels.withUnsafeMutableBytes { buffer in
            let context = CGContext(data: buffer.baseAddress, width: image.width, height: image.height,
                                    bitsPerComponent: 8, bytesPerRow: image.width,
                                    space: CGColorSpaceCreateDeviceGray(), bitmapInfo: CGImageAlphaInfo.none.rawValue)
            context?.draw(image, in: CGRect(x: 0, y: 0, width: image.width, height: image.height))
        }
        return pixels
    }

    func testPullingForTimesLeavesActionsFoldedAndTappable() throws {
        launch("-demo", "-session", "local:b22fa69c10793c91ac3f60")
        let sent = waitFor("transcript.row.user")
        let transcript = waitFor("transcript")
        let step = waitFor("transcript.step")
        let folded = try XCTUnwrap(step.value as? String)
        let group = waitFor("transcript.actionGroup")
        let groupState = try XCTUnwrap(group.value as? String)
        let clocks = app.descendants(matching: .any).matching(identifier: "transcript.timestamp")
        // A sent message, two replies and the count line over one call.
        // VoiceOver can reach their times without the pull.
        waitUntil("the recorded times are readable without a pull") { clocks.count == 4 }
        let clock = try XCTUnwrap(clocks.allElementsBoundByIndex.first { group.frame.contains($0.frame) })
        let spoken = clock.label
        XCTAssertFalse(spoken.isEmpty)
        XCTAssertEqual(clock.elementType, .staticText)
        XCTAssertGreaterThanOrEqual(clock.frame.minX, transcript.frame.minX)
        XCTAssertLessThanOrEqual(clock.frame.maxX, transcript.frame.maxX + 1)
        let before = sent.frame
        XCTAssertLessThan(clockContrast(clock), 10)
        let frame = step.frame
        pullLeft(from: CGPoint(x: frame.minX + frame.width * 0.85, y: frame.midY)) {
            XCTAssertLessThan(sent.frame.minX, before.minX)
            XCTAssertGreaterThan(self.clockContrast(clock), 40)
        }
        XCTAssertLessThan(clockContrast(clock), 10)
        XCTAssertEqual(step.value as? String, folded)
        XCTAssertEqual(clock.label, spoken)
        XCTAssertEqual(group.value as? String, groupState)
        XCTAssertEqual(sent.frame, before)
        // The clock is no target of its own: a tap on it reaches its line.
        clock.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        waitUntil("the count line folded") { group.value as? String != groupState }
    }

    func testAtToolsALaterMemberPullsOutItsOwnClockAndItsRailMovesWithIt() throws {
        let header = try openThoughtfulActionGroup("tools")
        let calls = machinery(below: header).filter { $0.identifier.hasPrefix("transcript.call.") }
        XCTAssertGreaterThanOrEqual(calls.count, 2, "the stretch's calls are not on screen")
        let clocks = app.descendants(matching: .any).matching(identifier: "transcript.timestamp").allElementsBoundByIndex
        // The count line carries the first call's clock; the first call does
        // not repeat it, and the call after it has its own.
        XCTAssertTrue(clocks.contains { header.frame.contains($0.frame) }, "the count line has no clock")
        XCTAssertFalse(clocks.contains { calls[0].frame.contains($0.frame) }, "the first call repeats the count line's clock")
        let later = calls[1]
        let clock = try XCTUnwrap(clocks.first { later.frame.contains($0.frame) }, "the second call has no clock")
        XCTAssertLessThan(clockContrast(clock), 10)
        let before = later.frame
        pullLeft(from: CGPoint(x: before.minX + before.width * 0.85, y: before.midY)) {
            XCTAssertGreaterThan(self.clockContrast(clock), 40)
            // The call slides with the pull, and with it the mark column the
            // rail is drawn down.
            XCTAssertLessThan(later.frame.minX, before.minX)
        }
        XCTAssertLessThan(clockContrast(clock), 10)
        XCTAssertEqual(later.frame, before)
    }

    /// The hub leaves a long output out of the history it sends, and the row
    /// being on screen is what asks for it.
    func testAnOpenedStepLoadsTheOutputTheHistoryLeftOut() {
        launch("-demo", "-session", "long")
        let step = element("transcript.step", holding: "Check a replay trace")
        let transcript = waitFor("transcript")
        for _ in 0..<16 where !(step.exists && step.isHittable) {
            transcript.swipeDown()
        }
        waitUntilStill(waitFor(step), "the step came to rest")
        step.tap()
        // The last line of the command's own output.
        waitFor(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "replay-checkpoint: signatures verified")).firstMatch)
        shot("transcript-loaded-output")
    }

    func testTheLongConversationReadsAsAPage() {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("full")
        // With "Open at unread" on, it opens at the first finished reply the
        // person has not seen, or else at the live end: a reply is on screen.
        XCTAssertNotNil(onScreen("transcript.row.assistant"))
        shot("transcript-opened")

        // Every kind of row is somewhere up the page.
        scrollBack(to: "transcript.go.agent")
        shot("transcript-notification")
        // A fast page fling can pass the single short thought between two viewports.
        let transcript = waitFor("transcript")
        for _ in 0..<48 {
            if onScreen("transcript.row.thought") != nil { break }
            drag(transcript, by: transcript.frame.height * 0.38)
        }
        shot("long-page-after-drags")
        XCTAssertNotNil(onScreen("transcript.row.thought"))
        shot("transcript-thought")
        scrollBack(to: "transcript.row.user")
        scrollBack(to: "transcript.step")
    }

    func testWatchNoticeOpensItsDetailsAndThroughThemItsJob() {
        readBackFromLiveWatch()
        visibleTranscriptAction("transcript.watch.progress", searchEarlier: true).tap()
        let detail = waitFor("overview.watch.detail")
        waitFor("overview.watch.summary")
        // The notice's watch is this session's own, so its details say whom it notifies.
        waitFor("overview.watch.notifies")
        XCTAssertFalse(detail.descendants(matching: .any)["overview.watch.removed"].exists)
        // The hub's record of the watch, not the note its notification carried.
        XCTAssertFalse(detail.descendants(matching: .any)["overview.watch.note"].exists)
        shot("watch-notice-detail")
        tap("overview.watch.go.job")
        waitFor("jobLog.output")
        XCTAssertEqual(waitFor("jobLog.command").label, "go test ./internal/dispatch/... -race -count=5")
    }

    private func readBackFromLiveWatch() {
        launch("-demo", "-session", "working")
        // The live turn follows its arriving output until the reader scrolls back.
        // Both notifications have arrived once the match is present.
        waitFor("transcript.watch.match")
        drag(waitFor("transcript"), by: 90)
    }

    /// A reader who scrolls back a little from the live end of a turn that
    /// is still arriving stays where they put it: the heading hiding as they
    /// read back does not bring the end into sight and set them following.
    /// The live turn's timing varies from launch to launch, so the read back
    /// is tried a few times, each from a fresh launch.
    func testAShortScrollBackFromTheLiveEndKeepsTheReadersPlace() {
        for attempt in 0..<4 {
            readBackFromLiveWatch()
            // The turn goes on arriving after the match. A reader who kept
            // their place is offered the way back once it pushes the end
            // out of sight; a follower never is.
            let newBelow = element("transcript.newBelow")
            let jumpToLatest = element("transcript.jumpToLatest")
            waitUntil("attempt \(attempt): the way back to the live end is offered") {
                newBelow.exists || jumpToLatest.exists
            }
            shot("short-scroll-back-\(attempt)")
            XCTAssertNotNil(onScreen("transcript.watch.match"),
                            "attempt \(attempt): the row read back to left the screen")
        }
    }

    func testWatchRowsAreNamedByTheirNoteAndAMatchShowsItsLine() {
        readBackFromLiveWatch()
        let notice = visibleTranscriptAction("transcript.watch.match", searchEarlier: true)
        // The demo's watch has a note saying why the agent watches, and it
        // watches the race run. Its match and its progress update are both
        // named by the note; the job is one step further, in its details.
        let note = "Tell me if the race run fails"
        let job = "Run the dispatcher tests under the race detector"
        let progress = waitFor("transcript.watch.progress")
        for row in [notice, progress] {
            XCTAssertTrue(row.label.contains(note), "a watch's row is not named by its note")
            XCTAssertFalse(row.label.contains(job), "a watch's row is named by its job")
        }
        // The match shows the line that matched; the update shows nothing more.
        XCTAssertTrue(notice.label.contains("--- FAIL: TestRetryBudget/endpoint_07"))
        XCTAssertLessThan(progress.frame.height, notice.frame.height)
        shot("watch-match-notice")
        notice.tap()
        let rule = waitFor("overview.watch.outputRule")
        XCTAssertTrue(rule.label.contains("WARNING: DATA RACE"))
        shot("watch-match-rule")
    }

    /// A watch's note can be a whole sentence. The conversation's row for it
    /// is still one line: as tall as the row of a watch named in a few words.
    func testAWatchRowNamedByASentenceIsNoTallerThanOneNamedBriefly() {
        readBackFromLiveWatch()
        let brief = visibleTranscriptAction("transcript.watch.match", searchEarlier: true).frame.height

        launch("-fresh", "-demo", "transcript-rows", "-session", "transcript-rows")
        let sentence = visibleTranscriptAction("transcript.watch.match", searchEarlier: true)
        shot("watch-match-named-by-a-sentence")
        XCTAssertEqual(sentence.frame.height, brief, accuracy: 0.5, "a long note makes its row taller")
    }

    // MARK: Notifications

    /// What a delegate, a job and a watch delivered sit as rows at the
    /// transcript's reading edge, each one full-width target. The long
    /// session's audit turn holds a routine delegate update, a finished job,
    /// a failed job and a delegate report with a concern; the working session
    /// holds a watch's progress and its output match.
    func testNotificationsAreRowsAtTheReadingEdge() {
        launch("-demo", "-session", "long")
        scrollBack(to: "transcript.go.agent")
        // The audit's own calls are just above its reports.
        let transcript = waitFor("transcript")
        for _ in 0..<4 where onScreen("transcript.step") == nil {
            drag(transcript, by: 160)
            waitUntilStill(transcript, "the transcript is at rest")
        }
        let edge = readingEdge()
        var rows = readNotifications("notifications-delegates-and-jobs", from: "transcript.go.agent")
        readBackFromLiveWatch()
        _ = visibleTranscriptAction("transcript.watch.progress", searchEarlier: true)
        rows += readNotifications("notifications-watch", from: "transcript.watch.progress")

        XCTAssertGreaterThanOrEqual(rows.count, 6, "not every kind of notification was seen")
        for row in rows {
            XCTAssertEqual(row.leading, edge, accuracy: 3, "\(row.name) does not start at the reading edge")
            XCTAssertGreaterThanOrEqual(row.target.height, 43.5, "\(row.name)'s target is under 44 points")
            XCTAssertEqual(row.buttons, 1, "\(row.name) goes to more than one place")
        }
    }

    /// The reminder about quiet shell jobs goes nowhere and is the system
    /// talking, so it folds like any notice: one line, its listing beneath
    /// once opened.
    func testTheRemindersListingFoldsLikeANotice() throws {
        launch("-demo", "-session", "long")
        let transcript = waitFor("transcript")
        // The failed job is just above the reminder.
        scrollBack(to: "transcript.go.job")
        // The reminder's one button is its fold line, which goes nowhere.
        let isNotice = { (row: XCUIElement) in
            row.buttons.count == 1 && !row.buttons.firstMatch.identifier.hasPrefix("transcript.")
        }
        var reminder: XCUIElement?
        for _ in 0..<8 where reminder == nil {
            waitUntilStill(transcript, "the transcript is at rest")
            reminder = onScreen(NSPredicate(format: "identifier == %@", "transcript.notification"))
                .first { isNotice($0) && $0.frame.maxY <= readableArea().maxY - 200 }
            if reminder == nil { drag(transcript, by: -160) }
        }
        let row = try XCTUnwrap(reminder, "no notification folds as a notice")
        let line = row.buttons.firstMatch
        XCTAssertFalse(row.descendants(matching: .any)["transcript.opened"].exists, "the reminder opens unasked")
        shot("notice-reminder-folded")
        line.tap()
        let opened = waitFor(row.descendants(matching: .any)["transcript.opened"].firstMatch)
        // Text that can be selected reports a frame that starts above its
        // first line, inside the line's own slot. So the listing is held
        // to starting under the line's top and ending under its end.
        XCTAssertGreaterThan(opened.frame.minY, line.frame.minY, "the listing is not under its line")
        XCTAssertGreaterThan(opened.frame.maxY, line.frame.maxY, "the listing is not under its line")
        XCTAssertGreaterThan(opened.frame.height, line.frame.height, "the listing is cut short")
        shot("notice-reminder-open")
        line.tap()
        waitUntilGone(row.descendants(matching: .any)["transcript.opened"].firstMatch)
    }

    func testNotificationsKeepTheirTargetsAtTheLargestTextSize() {
        launch("-demo", "-session", "long",
               "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        // At this size the transcript is many screens long, and a fling can
        // carry the notifications past between two looks; held drags cannot.
        let transcript = waitFor("transcript")
        var report = onScreen("transcript.go.agent")
        for _ in 0..<160 where report == nil {
            drag(transcript, by: 480)
            report = onScreen("transcript.go.agent")
        }
        XCTAssertNotNil(report, "no delegate's report came into view")
        let rows = readNotifications("notifications-largest-text", from: "transcript.go.agent")
        XCTAssertFalse(rows.isEmpty)
        for row in rows {
            XCTAssertGreaterThanOrEqual(row.target.height, 43.5, "\(row.name)'s target is under 44 points")
            XCTAssertGreaterThan(row.title.height, 0, "\(row.name)'s title is not shown")
        }
    }

    private struct NotificationRow {
        let name: String
        let leading: CGFloat
        let height: CGFloat
        let target: CGRect
        let title: CGRect
        let buttons: Int
    }

    /// Reads the notification rows a few steps down from the topmost
    /// element on screen with the identifier `first`, keeping each once its
    /// first line is on screen, and saves each step as `<name>-<step>.png`.
    /// Prints every row's height.
    private func readNotifications(_ name: String, from first: String) -> [NotificationRow] {
        let transcript = waitFor("transcript")
        // The first row to read starts near the top, so the steps down pass
        // every row after it. It is found again after each drag: the
        // transcript lets go of rows that leave the screen, and an element
        // found by its place among them is then another row or none.
        for _ in 0..<3 {
            waitUntilStill(transcript, "the transcript is at rest")
            guard let row = onScreen(first) else { break }
            let rise = row.frame.minY - (readableArea().minY + 24)
            if abs(rise) < 30 { break }
            drag(transcript, by: -max(-260, min(260, rise)))
        }
        var seen: [String: NotificationRow] = [:]
        var order: [String] = []
        for step in 0..<5 {
            waitUntilStill(transcript, "the transcript is at rest")
            let area = readableArea()
            for row in onScreen(NSPredicate(format: "identifier == %@", "transcript.notification")) {
                // A row that goes somewhere is one button; one that goes
                // nowhere has none and is not read here.
                let buttons = row.buttons.allElementsBoundByIndex.filter { $0.exists && !$0.frame.isEmpty }
                // A row is read once its first line is on screen; its frame
                // is whole however much of it is below.
                guard let target = buttons.first, target.frame.minY + 44 <= area.maxY else { continue }
                let key = target.label
                guard seen[key] == nil else { continue }
                let title = row.staticTexts.firstMatch
                seen[key] = NotificationRow(
                    name: key, leading: target.frame.minX, height: row.frame.height, target: target.frame,
                    title: title.exists ? title.frame : target.frame, buttons: buttons.count)
                order.append(key)
                let whole = row.frame.maxY <= area.maxY ? "" : " (taller than the screen)"
                print("NOTIFICATION HEIGHT \(name): \(Int(row.frame.height.rounded())) pt\(whole) · \(key)")
            }
            shot("\(name)-\(step)")
            drag(transcript, by: -min(200, area.height * 0.5))
        }
        return order.compactMap { seen[$0] }
    }

    /// Where the tool call rows on screen start, which is the edge every
    /// row of the transcript shares.
    private func readingEdge() -> CGFloat {
        let calls = onScreen(NSPredicate(format: "identifier == %@", "transcript.step"))
        XCTAssertFalse(calls.isEmpty, "no tool call is on screen")
        return calls.first?.frame.minX ?? 0
    }

    func testChatVerbosityShowsConversationRowsInTheLongSession() {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("chat")

        scrollBack(to: "transcript.row.user")
        XCTAssertNotNil(onScreen("transcript.row.assistant"))
        let conversationRows: Set<String> = [
            "transcript.row.user", "transcript.row.assistant", "transcript.row.note",
        ]
        XCTAssertTrue(onScreen(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.row."))
            .allSatisfy { conversationRows.contains($0.identifier) })
        XCTAssertNil(onScreen("transcript.step"))
        XCTAssertNil(onScreen("transcript.row.thought"))
        shot("transcript-chat-only")
    }

    // This finished demo conversation fits on one screen and has one recorded shell call.
    private func openRoundingConversation(_ preset: String) {
        launch("-demo", "-session", "local:b22fa69c10793c91ac3f60", "-sheet", "settings")
        setTranscriptVerbosity(preset)
        waitFor("transcript.row.assistant")
    }

    func testChatDisclosesAndHidesItsActions() throws {
        openRoundingConversation("chat")
        let group = waitFor("transcript.actionGroup")
        let action = element("transcript.step")
        XCTAssertFalse(action.exists)
        let closed = try XCTUnwrap(group.value as? String)
        shot("chat-actions-folded")
        group.tap()
        waitFor(action)
        XCTAssertNotEqual(group.value as? String, closed)
        XCTAssertFalse(element("transcript.step.input").exists)
        XCTAssertFalse(element("transcript.step.evidence").exists)
        group.tap()
        waitUntilGone(action)
        XCTAssertEqual(group.value as? String, closed)
    }

    func testOpeningChatActionsAtTheLiveEndKeepsTheCountAndFirstActionInView() {
        // The idle export session has two adjacent actions followed by a short answer.
        launch("-demo", "idle", "-session", "local:0f654b7f568197ceae4e53", "-sheet", "settings",
               "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.medium.rawValue)
        setTranscriptVerbosity("chat")
        rotate(to: .landscapeLeft)
        let group = waitFor("transcript.actionGroup")
        let area = readableArea()
        let top = max(area.minY, element("conversation.heading").frame.maxY)
        let initialCenter = group.frame.midY
        XCTAssertFalse(element("transcript.jumpToLatest").exists)
        XCTAssertTrue(group.isHittable)
        XCTAssertGreaterThanOrEqual(initialCenter, top)
        group.tap()
        let firstAction = waitFor("transcript.step")
        waitUntilStill(firstAction, "the expanded group is in place")
        XCTAssertEqual(group.frame.midY, initialCenter, accuracy: 1)
        XCTAssertGreaterThanOrEqual(group.frame.midY, top)
        XCTAssertGreaterThan(firstAction.frame.midY, group.frame.midY)
        XCTAssertLessThan(firstAction.frame.midY, area.maxY)
        XCTAssertTrue(firstAction.isHittable)
    }

    func testIntentOpensTheTappedCallInlineFromTheTrailingSpace() {
        openRoundingConversation("intent")
        let action = waitFor("transcript.step")
        // A lone call at Intent sits under its stretch's count line, which
        // arrives open, on the count line's edge.
        let group = waitFor("transcript.actionGroup")
        XCTAssertEqual(action.frame.minY, group.frame.maxY, accuracy: 0.5)
        XCTAssertEqual(action.frame.minX, group.frame.minX, accuracy: 0.5)
        XCTAssertFalse(element("transcript.step.input").exists)
        XCTAssertFalse(element("transcript.step.evidence").exists)
        XCTAssertGreaterThanOrEqual(action.frame.height, 44)
        shot("intent-actions")
        action.coordinate(withNormalizedOffset: CGVector(dx: 0.95, dy: 0.5)).tap()
        let input = waitFor("transcript.step.input")
        waitFor("transcript.toolOutput")
        let evidence = waitFor("transcript.step.evidence")
        XCTAssertFalse(element("evidence").exists)
        // What the call opens stands under its words, past the mark column.
        XCTAssertEqual(input.frame.minX - action.frame.minX, Self.markColumn, accuracy: 0.5)
        shot("intent-action-open")
        // The call's row leaves the details button its whole tap target: a
        // touch near the top of it opens the details and does not fold the
        // call.
        evidence.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5))
            .withOffset(CGVector(dx: 0, dy: -18)).tap()
        waitFor("evidence")
        tap("BackButton")
        waitFor(action).tap()
        waitUntilGone(evidence)
        XCTAssertFalse(element("transcript.step.input").exists)
    }

    func testAnOpenedCallEndsInARowToItsFullDetails() {
        openRoundingConversation("intent")
        waitFor("transcript.step").tap()
        let input = waitFor("transcript.step.input")
        let output = waitFor("transcript.toolOutput")
        let details = waitFor("transcript.step.evidence")
        waitUntilStill(details, "the opened call is in place")
        // The call's line, then what it returned, then the way to all of it.
        XCTAssertLessThanOrEqual(input.frame.maxY, output.frame.minY + 1)
        XCTAssertGreaterThanOrEqual(details.frame.minY, output.frame.maxY - 1)
        shot("opened-call-block")
        // The way to the details is a whole row: a touch at the start of
        // its words opens them, as one at its trailing edge does.
        app.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: input.frame.minX + 10, dy: details.frame.midY)).tap()
        waitFor("evidence")
        tap("BackButton")
        let transcript = waitFor("transcript")
        app.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: transcript.frame.maxX - 30, dy: waitFor(details).frame.midY)).tap()
        waitFor("evidence")
    }

    func testAnOpenedImageReadShowsItsImageInsideTheBlockAboveItsDetailsRow() {
        // The launch-time session's first call is a read of an image.
        launch("-demo", "-session", "local:56cebc86a2563f2e8ba968", "-sheet", "settings")
        setTranscriptVerbosity("intent")
        waitFor("transcript.row.assistant")
        let step = waitFor("transcript.step")
        step.tap()
        let image = waitFor("transcript.image")
        let details = waitFor("transcript.step.evidence")
        waitUntilStill(details, "the opened call is in place")
        // Under the call's row, then the way to all of it, on the block's
        // own edge.
        XCTAssertGreaterThanOrEqual(image.frame.minY, step.frame.maxY - 1)
        XCTAssertLessThanOrEqual(image.frame.maxY, details.frame.minY + 1)
        XCTAssertGreaterThanOrEqual(image.frame.minX, details.frame.minX - 1)
        shot("opened-image-read")
        image.tap()
        waitFor("imageViewer.done")
        tap("imageViewer.done")
        waitUntilGone(element("imageViewer.done"))
    }

    func testToolsShowsTheCallsLineAsARowUnderItsIntent() {
        openRoundingConversation("tools")
        let step = waitFor("transcript.step")
        let input = waitFor("transcript.step.input")
        // Rows in a run touch: the call's line takes its own slot right
        // under the intent's, on the edge the intent's words keep.
        XCTAssertEqual(input.frame.minY, step.frame.maxY, accuracy: 1)
        XCTAssertEqual(input.frame.height, Self.rowSlot, accuracy: 0.5)
        XCTAssertEqual(input.frame.minX - step.frame.minX, Self.markColumn, accuracy: 0.5)
    }

    func testAnOpenedEditShowsSixChangedLinesEachOnOneLine() {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("full")
        let changes = scrollBack(to: "transcript.toolChanges")
        let lines = changes.descendants(matching: .any).matching(identifier: "transcript.preview.line")
        waitFor(lines.firstMatch)
        shot("opened-edit-six-lines")
        // A preview is a glance: six lines of a longer change.
        XCTAssertEqual(lines.count, 6)
        // Code is cut at the block's edge and never wraps, so a line that
        // is longer than the screen is as tall as a short one.
        let heights = lines.allElementsBoundByIndex.map(\.frame.height)
        for height in heights {
            XCTAssertEqual(height, heights[0], accuracy: 0.5)
        }
    }

    func testAnOpenedEditsFileLinkKeepsItsTargetBesideItsChangedLines() {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("full")
        // The edit's own link: a read of the same file, earlier in the
        // conversation, has a link with the same identifier. Scrolling back
        // can stop at either, and the edit is then brought into view.
        let file = "transcript.step.file.replay.go"
        scrollBack(to: file)
        let call = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.edit_file."))
            .containing(.any, identifier: file).firstMatch
        let link = call.descendants(matching: .any)[file].firstMatch
        // The way back to the end floats over the rows just above the dock
        // and takes the touches there, so the touch below must miss it. The
        // drags start beside the words: one that starts on them can become a
        // touch and hold, which opens a menu over the transcript.
        let low: CGFloat = 18
        let jumpToLatest = element("transcript.jumpToLatest")
        let inReach = {
            guard link.exists else { return false }
            let area = self.readableArea()
            let touch = CGPoint(x: link.frame.midX, y: link.frame.midY + low)
            return link.frame.minY >= area.minY && area.contains(touch)
                && !(jumpToLatest.exists && jumpToLatest.frame.contains(touch))
        }
        for _ in 0..<16 where !inReach() {
            let isAbove = link.exists && link.frame.minY < readableArea().minY
            drag(waitFor("transcript"), by: isAbove ? 240 : -240)
        }
        XCTAssertTrue(inReach(), "the edit's link never came into reach")
        let changed = waitFor(first("transcript.preview.line", in: call))
        waitUntilStill(link, "the opened edit is in place")
        // The changed lines start right under the call's line and can be
        // selected. A touch low in the link's target, just above them,
        // still opens the file.
        XCTAssertLessThan(changed.frame.minY - link.frame.midY, 30)
        link.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5))
            .withOffset(CGVector(dx: 0, dy: low)).tap()
        waitFor("file.contents")
    }

    func testAFailedCallIsOneRowThatItsMarkOpens() {
        launch("-demo", "transcript-rows", "-session", "transcript-rows")
        readOnFromTheFirstMessage(until: "transcript.actionGroup")
        let identifier = waitFor(first("transcript.call.memory_write.")).identifier
        let call = visibleTranscriptAction(identifier, searchEarlier: true)
        let step = call.buttons["transcript.step"].firstMatch
        let details = first("transcript.step.evidence", in: call)
        XCTAssertFalse(details.exists)
        // Folded, the call is one row like its neighbours: its failure mark
        // stands ahead of its words, inside the row's tap target.
        XCTAssertEqual(step.frame.minY, call.frame.minY, accuracy: 1)
        XCTAssertEqual(step.frame.maxY, call.frame.maxY, accuracy: 1)
        XCTAssertEqual(call.frame.height, Self.rowSlot, accuracy: 0.5)
        shot("failed-call-inside-group")
        // The mark, in the column at the row's leading edge.
        step.coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 0.5))
            .withOffset(CGVector(dx: Self.markColumn / 3, dy: 0)).tap()
        waitFor(details)
        // The two-line schema error is short, so it is shown whole: both of
        // its lines, as code, each cut at the block's edge and a line tall.
        let lines = call.descendants(matching: .any).matching(identifier: "transcript.preview.line")
        let errorEnd = lines.matching(NSPredicate(format: "label CONTAINS %@", "when (string)")).firstMatch
        XCTAssertTrue(errorEnd.waitForExistence(timeout: Self.patience), "the full error is cut short")
        XCTAssertEqual(lines.count, 2)
        let heights = lines.allElementsBoundByIndex.map(\.frame.height)
        XCTAssertEqual(heights[0], heights[1], accuracy: 0.5, "an error's line wraps")
        // The tool names no file or command, so the block shows the
        // arguments it was called with, above what went wrong.
        let arguments = first("transcript.toolInput", in: call)
        XCTAssertTrue(arguments.exists, "the opened call does not show its arguments")
        XCTAssertTrue(arguments.descendants(matching: .any)["tool.field.scope"].firstMatch.exists)
        XCTAssertFalse(arguments.descendants(matching: .any)["tool.more"].firstMatch.exists,
                       "arguments that all fit are marked as cut")
        shot("failed-call-open-with-arguments")
        XCTAssertLessThan(arguments.frame.minY, lines.firstMatch.frame.minY)
    }

    /// Opens the idle working session at `preset` with its first turn's
    /// action group, which holds thoughts among its calls, at the top of
    /// the reading area, and returns the group's header.
    private func openThoughtfulActionGroup(_ preset: String) throws -> XCUIElement {
        launch("-demo", "idle", "-session", "working", "-sheet", "settings")
        setTranscriptVerbosity(preset)
        return try firstActionGroupNearTheTop()
    }

    /// Opens the transcript-rows conversation at `preset` with its first
    /// action group, whose calls end in one that failed and a hook that
    /// failed, at the top of the reading area, and returns the group's
    /// header.
    private func openFailingActionGroup(_ preset: String) throws -> XCUIElement {
        launch("-demo", "transcript-rows", "-session", "transcript-rows", "-sheet", "settings")
        setTranscriptVerbosity(preset)
        return try firstActionGroupNearTheTop()
    }

    /// Reads on from the first message to the first action group and stops
    /// with its header near the top of the reading area, so its members are
    /// on screen under it. Returns the header.
    private func firstActionGroupNearTheTop() throws -> XCUIElement {
        readOnFromTheFirstMessage(until: "transcript.actionGroup")
        let header = try XCTUnwrap(onScreen("transcript.actionGroup"))
        // Scrolling toward later messages brings the conversation's heading
        // back over the top of the transcript, so the group stops below it.
        let area = readableArea()
        let heading = element("conversation.heading")
        let top = max(area.minY + area.height * 0.3, heading.exists ? heading.frame.maxY + 12 : area.minY)
        // A drag shorter than the scroll threshold taps the disclosure instead.
        let distance = top - header.frame.minY
        guard abs(distance) >= Self.rowSlot / 2 else { return header }
        let start = header.coordinate(withNormalizedOffset: CGVector(dx: 0.1, dy: 0.5))
        start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: 0, dy: distance)),
                    withVelocity: .slow, thenHoldForDuration: 0.2)
        waitUntilStill(header, "the group came to rest")
        return header
    }

    /// Scrolls back to the conversation's first message, then
    /// reads on a little at a time until an element with `identifier` shows:
    /// on a small screen the message fills it.
    private func readOnFromTheFirstMessage(until identifier: String) {
        scrollBack(to: "transcript.row.user")
        for _ in 0..<10 where onScreen(identifier) == nil {
            let point = waitFor("transcript").coordinate(withNormalizedOffset: CGVector(dx: 0.1, dy: 0.6))
            point.press(forDuration: 0.05, thenDragTo: point.withOffset(CGVector(dx: 0, dy: -150)),
                        withVelocity: .slow, thenHoldForDuration: 0.2)
        }
    }

    /// The thought lines and calls on screen below `header`, top first.
    private func machinery(below header: XCUIElement) -> [XCUIElement] {
        onScreen(NSPredicate(format: "identifier == 'transcript.row.thought' OR identifier BEGINSWITH 'transcript.call.'"))
            .filter { $0.frame.minY >= header.frame.maxY - 1 }
    }

    /// How wide the column ahead of a row's words is at the default text
    /// size, and how tall a row of one line is.
    private static let markColumn: CGFloat = 20
    private static let rowSlot: CGFloat = 44

    /// The size the app draws text at when the system's is larger:
    /// `ReadingPreferences.largestSize`, accessibility size 3, which these
    /// tests cannot import.
    private static let largestDrawnSize = UIContentSizeCategory.accessibilityExtraLarge

    func testAnOpenGroupsRowsTouchOnOneEdge() throws {
        let group = try openThoughtfulActionGroup("intent")
        let lines = machinery(below: group)
        XCTAssertGreaterThanOrEqual(lines.count, 3, "the group's thoughts and calls are not on screen")
        shot("group-rows")
        var above = group
        for line in lines {
            // No member stands in from the count line: one edge for all.
            XCTAssertEqual(line.frame.minX, group.frame.minX, accuracy: 0.5, "\(line.identifier) stands in")
            // Each is one slot, and the slots touch.
            XCTAssertEqual(line.frame.minY, above.frame.maxY, accuracy: 0.5, "\(line.identifier) stands apart")
            XCTAssertEqual(line.frame.height, Self.rowSlot, accuracy: 0.5, "\(line.identifier) is not one slot")
            above = line
        }
    }

    func testAnActionGroupListsTheThoughtsAmongItsCalls() throws {
        let chat = try openThoughtfulActionGroup("chat")
        shot("thoughts-chat-folded")
        // Chat shows no thoughts, folded or open.
        XCTAssertNil(onScreen("transcript.row.thought"))
        chat.tap()
        waitFor(first("transcript.call.grep."))
        shot("thoughts-chat-open")
        XCTAssertNil(onScreen("transcript.row.thought"))

        let group = try openThoughtfulActionGroup("intent")
        let opened = try XCTUnwrap(group.value as? String)
        shot("thoughts-intent-open")
        let lines = machinery(below: group).map(\.identifier)

        group.tap()
        waitUntil("the group folds") { group.value as? String != opened }
        shot("thoughts-intent-folded")
        // Folded, the group hides its thoughts with its calls.
        XCTAssertFalse(first("transcript.call.grep.").exists)
        XCTAssertFalse(machinery(below: group).contains { $0.identifier == "transcript.row.thought" })

        // Open, a thought is the group's first line and another stands
        // between its calls.
        XCTAssertEqual(lines.first, "transcript.row.thought")
        let calls = lines.indices.filter { lines[$0].hasPrefix("transcript.call.") }
        let between = try XCTUnwrap(calls.first).advanced(by: 1)..<(try XCTUnwrap(calls.last))
        XCTAssertTrue(between.contains { lines[$0] == "transcript.row.thought" })

        group.tap()
        waitFor(first("transcript.call.grep."))
        XCTAssertEqual(machinery(below: group).first?.identifier, "transcript.row.thought")
    }

    func testAStretchArrivesOpenUnderItsCountLineAtToolsAndFull() throws {
        for preset in ["tools", "full"] {
            let header = try openFailingActionGroup(preset)
            shot("stretch-open-\(preset)")
            // With no tap, the stretch's calls are listed under its count
            // line: the first one right under it, on its edge.
            let calls = machinery(below: header).filter { $0.identifier.hasPrefix("transcript.call.") }
            XCTAssertGreaterThanOrEqual(calls.count, 2, "the stretch's calls are not listed at \(preset)")
            let first = try XCTUnwrap(calls.first)
            XCTAssertEqual(first.frame.minY, header.frame.maxY, accuracy: 0.5, "the first call stands apart at \(preset)")
            XCTAssertEqual(first.frame.minX, header.frame.minX, accuracy: 0.5, "the first call stands in at \(preset)")
        }
    }

    /// The notices, thoughts and calls on screen under `header` and above
    /// the first reply under it, which ends its group. A reply's frame
    /// reaches above its first line into the slot of the row over it, so a
    /// reply is under the header, and a row above the reply, by their middles.
    private func rows(inGroupUnder header: XCUIElement) -> [XCUIElement] {
        let reply = onScreen(NSPredicate(format: "identifier == 'transcript.row.assistant'"))
            .first { $0.frame.midY >= header.frame.maxY }
        let rows = onScreen(NSPredicate(format: "identifier BEGINSWITH 'transcript.row.notice'")) + machinery(below: header)
        return rows.filter {
            $0.frame.minY >= header.frame.maxY - 1 && $0.frame.midY <= (reply?.frame.minY ?? .infinity)
        }
    }

    private func notices(inGroupUnder header: XCUIElement) -> [XCUIElement] {
        rows(inGroupUnder: header).filter { $0.identifier.hasPrefix("transcript.row.notice") }
    }

    func testAFailedHookIsTheLastMemberOfItsStretch() throws {
        let header = try openFailingActionGroup("intent")
        shot("failed-hook-in-its-stretch")
        // The hook that failed after the failed call is the last row listed
        // under the same count line, touching that call, on the members' edge.
        let members = rows(inGroupUnder: header)
        let hook = try XCTUnwrap(
            members.first { $0.identifier == "transcript.row.notice.failedHook" }, "the failed hook is not inside the group")
        XCTAssertEqual(members.map(\.frame.midY).max(), hook.frame.midY, "a member stands under the failed hook")
        let failedCall = try XCTUnwrap(members.last { $0.identifier.hasPrefix("transcript.call.memory_write.") })
        XCTAssertEqual(hook.frame.minY, failedCall.frame.maxY, accuracy: 0.5)
        XCTAssertEqual(hook.frame.minX, header.frame.minX, accuracy: 0.5)
        // Folding the count line folds the hook with the calls.
        header.tap()
        waitUntilGone(first("transcript.call.memory_write."))
        XCTAssertTrue(notices(inGroupUnder: header).isEmpty, "the hook stays when its group folds")
    }

    /// A hook that failed carries the failed mark in the column ahead of its
    /// words, as the failed call above it does, and still opens to what its
    /// command printed.
    func testAFailedHookCarriesTheFailedMark() throws {
        let header = try openFailingActionGroup("intent")
        let hook = try XCTUnwrap(notices(inGroupUnder: header).first, "the failed hook is not inside the group")
        shot("failed-hook-mark")
        let failed = hook.descendants(matching: .any)["transcript.mark.failed"]
        XCTAssertTrue(failed.exists, "the failed hook has no failed mark")
        XCTAssertTrue(mark(failed.frame, isOn: hook.frame), "the failed mark is not in the hook's mark column")
        XCTAssertEqual(hook.frame.height, Self.rowSlot, accuracy: 0.5, "the failed hook is not one row")

        hook.buttons.firstMatch.tap()
        waitFor(hook.descendants(matching: .any)["transcript.opened"].firstMatch)
        // The mark stays on the hook's line as it opens.
        XCTAssertLessThan(failed.frame.midY, hook.frame.minY + Self.rowSlot, "the failed mark left the hook's line")
    }

    // MARK: What stays open

    /// Opens the first call of the transcript-rows conversation's first
    /// stretch at Chat, where the stretch arrives closed. Returns the
    /// stretch's count line and the call.
    private func openACallInAClosedStretch() throws -> (header: XCUIElement, call: XCUIElement) {
        let header = try openFailingActionGroup("chat")
        header.tap()
        let call = element(waitFor(first("transcript.call.")).identifier)
        call.buttons["transcript.step"].firstMatch.tap()
        waitFor(first("transcript.step.evidence", in: call))
        return (header, call)
    }

    /// Leaves the conversation for the Board and opens it again from its row.
    private func leaveAndReturn() {
        let title = waitFor("conversation.title").label
        backToTheBoard()
        openFromTheBoard(titled: title)
    }

    /// Opens the session titled `title` from its row on the Board.
    private func openFromTheBoard(titled title: String) {
        let row = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@ AND label CONTAINS %@", "board.row.", title)).firstMatch
        // An older conversation's row is further down the Board.
        waitFor("board")
        for _ in 0..<8 where !(row.exists && row.isHittable) { app.swipeUp() }
        waitFor(row).tap()
        waitFor("transcript")
    }

    func testClosingAStretchKeepsWhatWasOpenInsideIt() throws {
        let (header, call) = try openACallInAClosedStretch()
        let details = first("transcript.step.evidence", in: call)
        header.tap()
        waitUntilGone(call)
        header.tap()
        // The call comes back open, its details under it.
        waitFor(details)
        shot("stretch-reopened-with-its-call-open")
    }

    func testWhatTheReaderOpenedStaysThroughLeavingUntilTheyPickALevel() throws {
        let (_, call) = try openACallInAClosedStretch()
        let identifier = call.identifier
        let title = waitFor("conversation.title").label
        leaveAndReturn()
        // The stretch and the call inside it are open as they were left.
        waitFor(first("transcript.step.evidence", in: element(identifier)))

        backToTheBoard()
        tap("board.settings")
        setTranscriptVerbosity("intent")
        openFromTheBoard(titled: title)
        // A level picked on the phone sets every row to its defaults: at
        // Intent the stretch is open and its calls are closed.
        let reset = waitFor(element(identifier))
        waitUntilStill(reset, "the transcript is at rest")
        XCTAssertFalse(first("transcript.step.evidence", in: reset).exists, "the call stayed open under a new level")
    }

    /// The steer on screen that delivers a job's ending and a notification
    /// that folds, read back to from the live end.
    private func steerOfAnEndingAndAFold() throws -> XCUIElement {
        let transcript = waitFor("transcript")
        let folds = { (row: XCUIElement) in
            row.buttons.count == 1 && !row.buttons.firstMatch.identifier.hasPrefix("transcript.")
        }
        for _ in 0..<16 {
            waitUntilStill(transcript, "the transcript is at rest")
            let room = readableArea().maxY - 200
            let steer = onScreen(NSPredicate(format: "identifier == %@", "transcript.notifications")).first { steer in
                let rows = steer.descendants(matching: .any).matching(identifier: "transcript.notification")
                    .allElementsBoundByIndex
                return rows.count == 2 && rows.contains(where: folds)
                    && steer.descendants(matching: .any)["transcript.go.job"].exists && steer.frame.maxY <= room
            }
            if let steer { return steer }
            drag(transcript, by: 160)
        }
        return try XCTUnwrap(nil as XCUIElement?, "no steer delivers a job's ending beside a notification that folds")
    }

    func testAReminderDeliveredWithAJobsEndingFoldsOnItsOwn() throws {
        // The launch-time conversation, which no other test counts.
        launch("-demo", "transcript-rows", "-session", "local:56cebc86a2563f2e8ba968")
        let steer = try steerOfAnEndingAndAFold()
        let reminder = steer.descendants(matching: .any).matching(identifier: "transcript.notification")
            .allElementsBoundByIndex.first { !$0.descendants(matching: .any)["transcript.go.job"].exists }
        let fold = try XCTUnwrap(reminder).buttons.firstMatch
        let opened = steer.descendants(matching: .any)["transcript.opened"].firstMatch
        XCTAssertFalse(opened.exists)

        // The job's ending still goes to its job's log. It is checked first:
        // at the live end the opened reminder pushes the ending up, under
        // the conversation's heading.
        first("transcript.go.job", in: steer).tap()
        waitFor("jobLog.command")
        tap("BackButton")
        waitFor(fold)
        XCTAssertFalse(opened.exists)

        fold.tap()
        waitFor(opened)
        XCTAssertEqual(steer.descendants(matching: .any).matching(identifier: "transcript.opened").count, 1,
                       "opening the reminder opened another row")
        shot("reminder-open-beside-a-jobs-ending")
        // At the live end the opened words push the reminder's line up,
        // under the conversation's heading; reading back brings it into view.
        drag(waitFor("transcript"), by: 160)
        fold.tap()
        waitUntilGone(opened)
        shot("reminder-folded-beside-a-jobs-ending")
    }

    func testAGrownPreviewStaysGrownAfterLeavingAndReturning() {
        // The docs-move conversation, which no other test counts.
        launch("-demo", "transcript-rows", "-session", "local:03d57ca6c08a971992a95c", "-sheet", "settings")
        setTranscriptVerbosity("intent")
        // The refused message is longer than a preview shows.
        let call = revealRecordedCall("delegate_send")
        let message = first("transcript.outgoingMessage", in: call)
        let more = first("tool.showMore", in: call)
        // Read on to the end of what the preview shows.
        let transcript = waitFor("transcript")
        for _ in 0..<40 where !(more.exists && more.frame.maxY < readableArea().maxY - 40 && more.isHittable) {
            drag(transcript, by: -400)
        }
        waitUntilStill(waitFor(more), "the transcript is at rest")
        let before = message.frame.height
        more.tap()
        waitUntil("the preview grows") { message.frame.height > before }
        let grown = message.frame.height
        shot("preview-grown")

        leaveAndReturn()
        let returned = first("transcript.outgoingMessage", in: element(call.identifier))
        waitFor(returned)
        XCTAssertEqual(returned.frame.height, grown, accuracy: 1, "the preview went back to its first length")
        shot("preview-grown-after-returning")
    }

    /// A failed call opens to a short form of its report, however long the
    /// report is, with nothing in it that grows. The transcript still shows
    /// the call and the row after it. A list that loses rows can do so in
    /// some launches only, so the call is opened three times, each in a
    /// fresh launch.
    func testOpeningALongFailedCallKeepsItAndTheRowAfterItOnScreen() throws {
        for opening in 0..<3 {
            // The docs-move conversation ends with the long link check and
            // the reply after it.
            launch("-demo", "transcript-rows", "-session", "local:03d57ca6c08a971992a95c", "-sheet", "settings")
            setTranscriptVerbosity("intent")
            let transcript = waitFor("transcript")
            let call = element(waitFor(first("transcript.call.docs__check_all_links.")).identifier)
            visibleTranscriptAction(call, named: call.identifier, searchEarlier: true)
            waitUntilStill(call, "the transcript is at rest")
            let details = first("transcript.step.evidence", in: call)
            XCTAssertFalse(details.exists, "opening \(opening): the call is already open")
            // The closed call's tap area reaches over the top of the row after it.
            let after = onScreen(NSPredicate(format: "identifier BEGINSWITH %@ AND label != ''", "transcript.row."))
                .first { $0.frame.minY >= call.frame.midY }
            let next = try XCTUnwrap(after, "opening \(opening): no row follows the call on screen").label
            call.buttons["transcript.step"].firstMatch.tap()
            // Unasked while it opens: a query of the screen lays the list
            // out, which a person's reading does not.
            Thread.sleep(forTimeInterval: 3)
            shot("long-failed-call-open-\(opening)", wholeScreen: true)
            let area = readableArea()
            XCTAssertTrue(call.exists && call.frame.intersects(area), "opening \(opening): the call is not on screen")
            XCTAssertTrue(details.exists, "opening \(opening): the call did not open")
            XCTAssertFalse(first("tool.showMore", in: call).exists, "opening \(opening): the result can grow in place")
            XCTAssertLessThan(call.frame.height, area.height, "opening \(opening): the call is taller than the screen")
            // What the call opened to can push the row after it under the
            // dock. Reading on to the end brings the row back. Flicked: a slow
            // drag can become a touch and hold, which selects a word.
            if call.frame.maxY > area.maxY - 60 {
                transcript.swipeUp()
                waitUntilStill(call, "the transcript is at rest after reading on")
            }
            XCTAssertTrue(call.exists && call.frame.intersects(area), "opening \(opening): the call left the screen")
            XCTAssertNotNil(row(reading: next), "opening \(opening): the row after the call is not on screen")
        }
    }

    /// Show more on a long report adds several screens to the call's details
    /// page, whose content is a lazy list. The page still shows the report.
    /// Whether a list loses rows varies from launch to launch, so the report
    /// is grown three times, each in a fresh launch.
    func testShowMoreOnALongResultKeepsTheDetailsPageOnScreen() {
        for growing in 0..<3 {
            launch("-demo", "transcript-rows", "-session", "local:03d57ca6c08a971992a95c",
                   "-push", "evidence:docs__check_all_links", "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.large.rawValue)
            let page = waitFor("evidence")
            let report = waitFor("evidence.error")
            waitUntilStill(report, "the report is drawn")
            let window = app.windows.firstMatch.frame
            // Flicked: a slow drag can become a touch and hold, which opens
            // the report's menu.
            for _ in 0..<40 where report.frame.maxY > window.maxY - 80 { page.swipeUp() }
            waitUntilStill(report, "the page is at rest")
            let before = report.frame
            XCTAssertLessThan(before.maxY, window.maxY - 40, "growing \(growing): the report's end is not on screen")
            XCTAssertLessThan(before.minY, -window.height, "growing \(growing): the report starts too near the screen")
            // The report is one element to VoiceOver, so its Show more is
            // tapped by its place: above the two lines of the file's link
            // that end the report.
            report.coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 1)).withOffset(CGVector(dx: 40, dy: -61)).tap()
            Thread.sleep(forTimeInterval: 3)
            shot("long-details-grown-\(growing)", wholeScreen: true)
            XCTAssertTrue(report.exists && report.frame.contains(CGPoint(x: window.midX, y: window.midY)),
                          "growing \(growing): the report is not on screen")
            XCTAssertGreaterThan(report.frame.height, before.height + window.height, "growing \(growing): the report grew by too little")
        }
    }

    /// The transcript-rows conversation's last turn holds a system notice too
    /// long for one line, then a short one, then an error and a warning. The
    /// long one is a row that folds
    /// behind its own first words and opens in its own line, with nothing
    /// opened under it. The short one is a plain row with nothing to open.
    func testALongNoticeOpensInItsOwnLineAndAShortOneHasNothingToOpen() throws {
        launch("-demo", "transcript-rows", "-session", "transcript-rows")
        let warning = waitFor("transcript.row.warning")
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        let notices = onScreen(NSPredicate(format: "identifier == 'transcript.row.notice'"))
            .filter { $0.frame.maxY <= warning.frame.minY + 0.5 }
        XCTAssertGreaterThanOrEqual(notices.count, 2, "the last turn's notices are not on screen")
        let long = notices[notices.count - 2]
        let short = notices[notices.count - 1]
        shot("notices-long-and-short")

        // The short one: one plain row, no button, never cut.
        XCTAssertEqual(short.frame.height, Self.rowSlot, accuracy: 0.5, "the short notice is not one row")
        XCTAssertEqual(short.buttons.count, 0, "the short notice opens")

        // The long one: one row folded, its line a button.
        XCTAssertEqual(long.frame.height, Self.rowSlot, accuracy: 0.5, "the long notice is not folded to one row")
        let line = long.buttons.firstMatch
        XCTAssertTrue(line.exists, "the long notice does not open")
        let folded = try XCTUnwrap(line.value as? String)
        // The transcript keeps its end in view, so what grows near the end
        // moves up the screen; the notice's place is measured from the quiet
        // note above it.
        let above = waitFor("transcript.row.quietNote")
        let top = long.frame.minY - above.frame.maxY
        line.tap()
        waitUntil("the long notice opens") { line.value as? String != folded }
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        shot("notice-long-open")
        // It opens in place: the same top, taller, its line holding all it
        // says, with nothing opened under the line.
        XCTAssertEqual(long.frame.minY - above.frame.maxY, top, accuracy: 0.5, "the notice moved as it opened")
        XCTAssertEqual(line.frame.minY, long.frame.minY, accuracy: 0.5, "the notice opened below its line")
        XCTAssertGreaterThan(line.frame.height, Self.rowSlot, "the opened line does not show the rest of the notice")
        XCTAssertFalse(long.descendants(matching: .any)["transcript.opened"].exists, "the notice opens to text under its line")

        line.tap()
        waitUntil("the long notice folds") { line.value as? String == folded }
        XCTAssertEqual(long.frame.height, Self.rowSlot, accuracy: 0.5, "the notice does not fold back to one row")
    }

    /// The long notice, open in its own line, offers on touch and hold the
    /// menu a message offers: Quote in reply, Select text…, Copy and Share.
    /// Holding it does not fold it, and a tap folds it after the menu has
    /// been put away unused and after Copy. It stays one button for
    /// VoiceOver.
    func testALongNoticeOpenInItsLineOffersCopyAndStillFoldsOnATap() throws {
        launch("-demo", "transcript-rows", "-session", "transcript-rows")
        let warning = waitFor("transcript.row.warning")
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        let notices = onScreen(NSPredicate(format: "identifier == 'transcript.row.notice'"))
            .filter { $0.frame.maxY <= warning.frame.minY + 0.5 }
        XCTAssertGreaterThanOrEqual(notices.count, 2, "the last turn's notices are not on screen")
        let long = notices[notices.count - 2]
        let line = long.buttons.firstMatch
        let folded = try XCTUnwrap(line.value as? String)
        let open = {
            line.tap()
            self.waitUntil("the long notice opens") { line.value as? String != folded }
            self.waitUntilStill(self.waitFor("transcript"), "the transcript is at rest")
        }
        let fold = {
            line.tap()
            self.waitUntil("the long notice folds") { line.value as? String == folded }
            XCTAssertEqual(long.frame.height, Self.rowSlot, accuracy: 0.5, "the notice does not fold back to one row")
        }

        // Held, then the menu put away unused.
        open()
        XCTAssertEqual(long.buttons.count, 1, "the open notice is not one button for VoiceOver")
        let opened = try XCTUnwrap(line.value as? String)
        line.press(forDuration: 1.2)
        let copy = waitFor("transcript.menu.copy")
        waitFor("transcript.menu.share")
        shot("notice-long-open-menu")
        XCTAssertEqual(line.value as? String, opened, "holding the notice folded it")
        // Put the menu away with a tap beside it, on the conversation's
        // heading, which the menu's backdrop covers.
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.27)).tap()
        waitUntilGone(copy)
        XCTAssertEqual(line.value as? String, opened, "putting the menu away folded the notice")
        fold()

        // Held again, and copied. The test runner is not allowed to read the
        // app's pasteboard, so what Copy took is checked by hand.
        open()
        line.press(forDuration: 1.2)
        tap("transcript.menu.copy")
        waitUntilGone(element("transcript.menu.copy"))
        XCTAssertEqual(line.value as? String, opened, "copying folded the notice")
        XCTAssertEqual(long.buttons.count, 1, "the open notice is not one button for VoiceOver")
        fold()
    }

    /// Select text… on the long notice opens the selection sheet with the
    /// notice's words as its row draws them, Markdown punctuation and all.
    func testSelectTextOnALongNoticeShowsTheWordsItsRowDraws() throws {
        launch("-demo", "transcript-rows", "-session", "transcript-rows")
        let warning = waitFor("transcript.row.warning")
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        let notices = onScreen(NSPredicate(format: "identifier == 'transcript.row.notice'"))
            .filter { $0.frame.maxY <= warning.frame.minY + 0.5 }
        XCTAssertGreaterThanOrEqual(notices.count, 2, "the last turn's notices are not on screen")
        let line = notices[notices.count - 2].buttons.firstMatch
        let drawn = line.label
        line.press(forDuration: 1.2)
        tap("transcript.menu.select")
        let words = waitFor("quote.text")
        XCTAssertEqual((words.value as? String) ?? words.label, drawn, "the sheet does not show the notice's words")
    }

    /// At the largest text size the long notice, folded, keeps at most three
    /// lines of its words; open, it shows all of them.
    func testAtTheLargestSizeALongNoticeFoldsToThreeLines() throws {
        let size = UIContentSizeCategory.accessibilityExtraExtraExtraLarge
        launch("-demo", "transcript-rows", "-session", "transcript-rows",
               "-UIPreferredContentSizeCategoryName", size.rawValue)
        let transcript = waitFor("transcript")
        waitUntilStill(transcript, "the transcript is at rest")
        // Read back from the end: the first notice that opens is the long one.
        // At this size the conversation's header covers the transcript's
        // upper third, so the notice is taken only where its line starts
        // below the header, high enough for a tap to reach it, and the drags
        // start under the header.
        let heading = element("conversation.heading")
        let opening = { () -> XCUIElement? in
            let top = heading.exists ? heading.frame.maxY : 0
            let bottom = self.readableArea().maxY - 200
            return self.onScreen(NSPredicate(format: "identifier == 'transcript.row.notice'"))
                .last { $0.buttons.count > 0 && $0.frame.minY >= top && $0.frame.minY <= bottom }
        }
        let low = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.7))
        for _ in 0..<24 where opening() == nil {
            low.press(forDuration: 0.05, thenDragTo: low.withOffset(CGVector(dx: 0, dy: 150)),
                      withVelocity: .slow, thenHoldForDuration: 0.15)
        }
        let line = try XCTUnwrap(opening(), "the long notice never came into view").buttons.firstMatch
        waitUntilStill(transcript, "the transcript is at rest")
        // A row's line is a third taller than its letters, with the slot's
        // inset above and below: 20 points of line in a 44-point slot.
        let letters = UIFont.preferredFont(
            forTextStyle: .subheadline,
            compatibleWith: UITraitCollection(preferredContentSizeCategory: Self.largestDrawnSize)).pointSize
        let threeLines = 3 * letters * 4 / 3 + (Self.rowSlot - 20)
        let folded = line.frame.height
        shot("notice-long-folded-largest-size")
        XCTAssertLessThanOrEqual(folded, threeLines + 0.5, "the folded notice is taller than three lines")

        let value = line.value as? String
        line.tap()
        waitUntil("the long notice opens") { line.value as? String != value }
        waitUntilStill(transcript, "the transcript is at rest")
        shot("notice-long-open-largest-size")
        XCTAssertGreaterThan(line.frame.height, threeLines, "the open notice does not show all it says")
    }

    /// The transcript-rows conversation's last turn reports an error, then
    /// warns about the host. Each is a row like the notices above it, on
    /// their edge and at least a slot tall. The error, which says something
    /// failed, carries the failed mark in the column ahead of its words; the
    /// warning, where nothing has failed yet, carries the needs-you mark.
    func testAnErrorCarriesTheFailedMarkAndAWarningTheNeedsYouMark() throws {
        launch("-demo", "transcript-rows", "-session", "transcript-rows")
        let warning = waitFor("transcript.row.warning")
        let error = waitFor("transcript.row.error")
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        shot("error-and-warning")
        let notice = try XCTUnwrap(
            onScreen(NSPredicate(format: "identifier == 'transcript.row.notice'")).last { $0.frame.maxY <= error.frame.minY + 0.5 },
            "no notice is on screen above the error")
        for (row, markID, name) in [(error, "transcript.mark.failed", "error"),
                                    (warning, "transcript.mark.needsYou", "warning")] {
            XCTAssertEqual(row.frame.minX, notice.frame.minX, accuracy: 0.5, "the \(name) is not on the notices' edge")
            XCTAssertGreaterThanOrEqual(row.frame.height, Self.rowSlot - 0.5, "the \(name) is not a row")
            let mark = row.descendants(matching: .any)[markID]
            XCTAssertTrue(mark.exists, "the \(name) has not its mark")
            XCTAssertTrue(
                self.mark(mark.frame, isOn: CGRect(x: row.frame.minX, y: row.frame.minY,
                                                   width: row.frame.width, height: Self.rowSlot)),
                "the \(name)'s mark is not in the column ahead of its first line")
        }
        XCTAssertFalse(error.descendants(matching: .any)["transcript.mark.needsYou"].exists, "the error is drawn as a concern")
        XCTAssertFalse(warning.descendants(matching: .any)["transcript.mark.failed"].exists, "the warning is drawn as a failure")
    }

    /// An error too long for one line is a row that opens in its own line,
    /// as a long notice does. Folded and open it offers the menu a long
    /// notice offers on touch and hold, and holding it neither opens nor
    /// folds it.
    func testALongErrorOpensInItsOwnLineAndOffersCopyFoldedAndOpen() throws {
        // The conversation about rotating logs, which ends in the error.
        launch("-demo", "transcript-rows", "-session", "local:82a762fb7b7de003701f51")
        let error = waitFor("transcript.row.error")
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        XCTAssertEqual(error.frame.height, Self.rowSlot, accuracy: 0.5, "the long error is not folded to one row")
        XCTAssertEqual(error.buttons.count, 1, "the long error is not one button for VoiceOver")
        let line = error.buttons.firstMatch
        let folded = try XCTUnwrap(line.value as? String)
        let copyFromTheMenu = { (state: String) in
            let value = line.value as? String
            line.press(forDuration: 1.2)
            self.waitFor("transcript.menu.copy")
            self.waitFor("transcript.menu.share")
            self.shot("error-long-\(state)-menu")
            self.tap("transcript.menu.copy")
            self.waitUntilGone(self.element("transcript.menu.copy"))
            XCTAssertEqual(line.value as? String, value, "holding the \(state) error opened or folded it")
        }
        copyFromTheMenu("folded")

        line.tap()
        waitUntil("the long error opens") { line.value as? String != folded }
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        XCTAssertGreaterThan(line.frame.height, Self.rowSlot, "the opened line does not show the rest of the error")
        XCTAssertFalse(error.descendants(matching: .any)["transcript.opened"].exists, "the error opens to text under its line")
        XCTAssertTrue(error.descendants(matching: .any)["transcript.mark.failed"].exists, "the open error lost its mark")
        copyFromTheMenu("open")

        line.tap()
        waitUntil("the long error folds") { line.value as? String == folded }
        XCTAssertEqual(error.frame.height, Self.rowSlot, accuracy: 0.5, "the error does not fold back to one row")
    }

    /// The agent ends a turn of the transcript-rows conversation quietly,
    /// with a note and commentary. At every level the note is said as a
    /// reply is: on the replies' edge, with no mark column ahead of it and
    /// nothing to tap, its commentary under it on the same edge.
    func testAQuietNoteSitsOnTheRepliesEdgeAtEveryLevel() throws {
        for preset in ["chat", "intent"] {
            launch("-demo", "transcript-rows", "-session", "transcript-rows", "-sheet", "settings")
            setTranscriptVerbosity(preset)
            let note = scrollBack(to: "transcript.row.quietNote")
            waitUntilStill(waitFor("transcript"), "the transcript is at rest")
            shot("quiet-note-\(preset)")
            XCTAssertEqual(note.buttons.count, 0, "the quiet note folds at \(preset)")
            let texts = note.staticTexts.allElementsBoundByIndex.filter { $0.exists && !$0.frame.isEmpty }
            XCTAssertGreaterThanOrEqual(texts.count, 2, "the note or its commentary is missing at \(preset)")
            let said = try XCTUnwrap(texts.first)
            let commentary = try XCTUnwrap(texts.last)
            XCTAssertGreaterThanOrEqual(commentary.frame.minY, said.frame.maxY - 0.5, "the commentary is not under the note at \(preset)")
            XCTAssertEqual(commentary.frame.minX, said.frame.minX, accuracy: 0.5, "the commentary is on another edge at \(preset)")
            // On the replies' edge, which is where a row's mark column
            // starts, with no column for a mark ahead of the words. A reply's
            // own frame reaches past its words, so the error row under the
            // note, which every level keeps, gives the edge.
            let error = waitFor("transcript.row.error")
            let errorWords = try XCTUnwrap(
                error.staticTexts.allElementsBoundByIndex.first { $0.exists && !$0.frame.isEmpty },
                "the error row has no words at \(preset)")
            XCTAssertEqual(said.frame.minX, error.frame.minX, accuracy: 0.5, "the note is not on the replies' edge at \(preset)")
            XCTAssertLessThan(said.frame.minX, errorWords.frame.minX - Self.markColumn + 0.5,
                              "the note stands behind a mark column at \(preset)")
        }
    }

    /// The warning about the host, in the transcript-rows conversation's
    /// last turn, has a title, what it says and what to do about it. Folded
    /// it is one row; its line opens what else it says under it,
    /// and folds it again.
    func testAWarningOpensUnderItsLine() {
        launch("-demo", "transcript-rows", "-session", "transcript-rows")
        let warning = waitFor("transcript.row.warning")
        waitUntilStill(waitFor("transcript"), "the transcript is at rest")
        XCTAssertEqual(warning.frame.height, Self.rowSlot, accuracy: 0.5, "the folded warning is not one row")
        let line = warning.buttons.firstMatch
        XCTAssertTrue(line.exists, "the warning does not open")

        line.tap()
        let opened = waitFor(warning.descendants(matching: .any)["transcript.opened"].firstMatch)
        shot("warning-open")
        // Text that can be selected reports a frame that starts above its
        // first line, inside the line's own slot. So what opens is held to
        // starting under the line's top and ending under its end.
        XCTAssertGreaterThan(opened.frame.minY, line.frame.minY, "what the warning opens is not under its line")
        XCTAssertGreaterThan(opened.frame.maxY, line.frame.maxY, "what the warning opens is not under its line")
        let mark = warning.descendants(matching: .any)["transcript.mark.needsYou"]
        XCTAssertLessThan(mark.frame.midY, line.frame.maxY, "the needs-you mark left the warning's line")

        line.tap()
        waitUntilGone(opened)
        XCTAssertEqual(warning.frame.height, Self.rowSlot, accuracy: 0.5, "the warning does not fold back to one row")
    }

    /// Calls and notices keep their marks ahead of their words.
    private func mark(_ mark: CGRect, isOn line: CGRect) -> Bool {
        mark.midY > line.minY && mark.midY < line.maxY
            && mark.minX >= line.minX - 0.5 && mark.maxX <= line.minX + Self.markColumn + 0.5
    }

    private func countMark(_ mark: CGRect, isOn line: CGRect) -> Bool {
        mark.midY > line.minY && mark.midY < line.maxY
            && mark.minX >= line.maxX - Self.markColumn - 0.5 && mark.maxX <= line.maxX + 0.5
    }

    /// At the largest size a count line that wraps is still one button, over
    /// both its lines, and its label holds both of its numbers.
    func testAWrappedCountLineIsOneElementAtTheLargestTextSize() throws {
        // The conversation about receivers' retry notes, whose one stretch
        // has a count and a failed count of two digits each.
        launch("-demo", "transcript-rows", "-session", "local:c3cb333efb11588bdc2fd9",
               "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        waitFor("transcript")
        // A tap on the status bar takes the transcript to its start; the
        // count line follows a short message and a short reply.
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0)).withOffset(CGVector(dx: 0, dy: 10)).tap()
        waitUntilStill(waitFor("transcript"), "the transcript is at its start")
        for _ in 0..<12 where onScreen("transcript.actionGroup") == nil {
            let point = waitFor("transcript").coordinate(withNormalizedOffset: CGVector(dx: 0.1, dy: 0.6))
            point.press(forDuration: 0.05, thenDragTo: point.withOffset(CGVector(dx: 0, dy: -200)),
                        withVelocity: .slow, thenHoldForDuration: 0.2)
        }
        // Its count and failed count do not fit one line at this size.
        let header = try XCTUnwrap(onScreen("transcript.actionGroup"))
        shot("count-line-largest")
        // XCTest lists what a button draws, even a part hidden from
        // VoiceOver, so these are the drawn lines, not VoiceOver's stops.
        let parts = header.staticTexts.allElementsBoundByIndex
        XCTAssertEqual(parts.count, 2, "the count line does not draw its count and its failed count apart")
        let count = try XCTUnwrap(parts.first)
        let failed = try XCTUnwrap(parts.last)
        XCTAssertGreaterThanOrEqual(failed.frame.minY, count.frame.maxY - 0.5, "the count line does not wrap")

        XCTAssertEqual(header.elementType, .button)
        let line = header.frame
        XCTAssertEqual(
            onScreen(NSPredicate(format: "identifier == 'transcript.actionGroup'")).filter { $0.frame.intersects(line) }.count, 1,
            "the wrapped count line is more than one button")
        for part in [count, failed] {
            XCTAssertTrue(line.contains(part.frame), "the button \(line) does not cover its part \(part.frame)")
            let number = part.label.filter(\.isNumber)
            XCTAssertFalse(number.isEmpty, "a part of the count line has no number")
            XCTAssertTrue(header.label.contains(number), "the count line is read without its \(number)")
        }
    }

    func testAClosedStretchShowsItsFailureOnItsCountLine() throws {
        let header = try openFailingActionGroup("chat")
        shot("failure-on-closed-count-line")
        XCTAssertFalse(first("transcript.call.").exists, "the group arrived open at Chat")
        // The stretch with a failed call and a failed hook shows the failure
        // on its count line; a count line over no failure shows none.
        let failed = try XCTUnwrap(onScreen("transcript.actionGroup.failed"), "the closed count line hides its failure")
        XCTAssertEqual(header.staticTexts.firstMatch.frame.minX, header.frame.minX, accuracy: 3)
        XCTAssertTrue(countMark(failed.frame, isOn: header.frame), "the mark \(failed.frame) is off the line \(header.frame)")
        let marks = onScreen(NSPredicate(format: "identifier == 'transcript.actionGroup.failed'"))
        let others = onScreen(NSPredicate(format: "identifier == 'transcript.actionGroup'"))
            .filter { $0.frame != header.frame }
        XCTAssertFalse(others.isEmpty, "the stretch with no failure is not on screen")
        for other in others {
            XCTAssertFalse(marks.contains { countMark($0.frame, isOn: other.frame) }, "a count line over no failure shows one")
        }
        // Opened, the count line keeps its mark where it was.
        header.tap()
        waitFor(first("transcript.call.memory_write."))
        XCTAssertTrue(countMark(failed.frame, isOn: header.frame))
    }

    func testARunningCallIsListedUnderItsCountLineWhileItRuns() {
        // The working session's turn plays on the demo's clock, each call
        // running for a moment, and its next turn starts soon after.
        launch("-demo", "-session", "working")
        let transcript = waitFor("transcript")
        // Each look reads the whole transcript and then the screen at one
        // moment, since a call stops running between two questions about it.
        // By frame and not on screen: the live end sits close over the dock.
        // The running call's mark is drawn inside its row's button, so it is
        // not an element of its own; its pixels say which mark it is.
        waitUntil("a count line shows the working mark over a member that shows it in place of its glyph") {
            guard let tree = try? transcript.snapshot() else { return false }
            var frames: [(identifier: String, frame: CGRect)] = []
            var unread = [tree]
            while let node = unread.popLast() {
                frames.append((node.identifier, node.frame))
                unread += node.children
            }
            let marks = frames.filter { $0.identifier == "transcript.actionGroup.working" }.map(\.frame)
            let headers = frames.filter { $0.identifier == "transcript.actionGroup" }.map(\.frame)
            let calls = frames.filter { $0.identifier.hasPrefix("transcript.call.") }.map(\.frame)
            guard let header = headers.first(where: { header in marks.contains { self.countMark($0, isOn: header) } }),
                  let ring = marks.first(where: { self.countMark($0, isOn: header) })
            else { return false }
            let nextHeader = headers.filter { $0.minY > header.minY }.map(\.minY).min() ?? .infinity
            let members = calls.filter {
                abs($0.minX - header.minX) <= 0.5 && $0.minY >= header.maxY - 0.5 && $0.minY < nextHeader
            }
            guard !members.isEmpty, let screen = XCUIScreen.main.screenshot().image.cgImage,
                  let sample = self.markInk(in: ring, screen: screen), sample.accent.count >= 20 else { return false }
            return members.contains { member in
                let box = CGRect(x: member.minX, y: member.minY + Self.rowLineInset,
                                 width: Self.markSide, height: Self.rowSlot - 2 * Self.rowLineInset)
                guard let ink = self.markInk(in: box, screen: screen), ink.neutral == 0 else { return false }
                return ink.accent.filter { sample.accent.contains($0) }.count >= 20
            }
        }
        shot("running-call-in-its-stretch")
    }

    /// Sample the live ring's saturated ink in the same frame as its call.
    /// A finished call shows a neutral tool glyph instead.
    private func markInk(in box: CGRect, screen: CGImage) -> (accent: [Int], neutral: Int)? {
        let scale = CGFloat(screen.width) / app.frame.width
        guard let crop = screen.cropping(to: CGRect(
            x: box.minX * scale, y: box.minY * scale, width: box.width * scale, height: box.height * scale).integral),
            crop.width > 0, crop.height > 0
        else { return nil }
        let pixels = rgba(crop)
        let lumas = stride(from: 0, to: pixels.count, by: 4).map {
            (Int(pixels[$0]) + Int(pixels[$0 + 1]) + Int(pixels[$0 + 2])) / 3
        }
        let page = lumas.sorted()[lumas.count / 2]
        var accent: [Int] = []
        var neutral = 0
        for (index, start) in stride(from: 0, to: pixels.count, by: 4).enumerated() {
            let (r, g, b) = (Int(pixels[start]), Int(pixels[start + 1]), Int(pixels[start + 2]))
            if max(r, g, b) - min(r, g, b) > 40 { accent.append(r << 16 | g << 8 | b) }
            if max(r, g, b) - min(r, g, b) <= 20 && abs(lumas[index] - page) > 60 { neutral += 1 }
        }
        return (accent, neutral)
    }

    /// The pixels of `image` as red, green, blue and alpha bytes.
    private func rgba(_ image: CGImage) -> [UInt8] {
        var pixels = [UInt8](repeating: 0, count: image.width * image.height * 4)
        pixels.withUnsafeMutableBytes { buffer in
            let context = CGContext(data: buffer.baseAddress, width: image.width, height: image.height,
                                    bitsPerComponent: 8, bytesPerRow: image.width * 4,
                                    space: CGColorSpaceCreateDeviceRGB(),
                                    bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
            context?.draw(image, in: CGRect(x: 0, y: 0, width: image.width, height: image.height))
        }
        return pixels
    }

    func testAtTheLargestSizeADetailsRowsFactsTakeLinesOfTheirOwn() {
        launch("-demo", "-session", "long", "-sheet", "settings",
               "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.accessibilityExtraExtraExtraLarge.rawValue)
        setTranscriptVerbosity("activity")
        // The conversation opens at its end; the page fetched just before the
        // edit is far back in it.
        let fetch = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.web_fetch."))
            .containing(NSPredicate(format: "identifier == 'transcript.step' AND label CONTAINS %@",
                                    "Read the signature verification docs")).firstMatch
        let transcript = waitFor("transcript")
        for _ in 0..<90 where !fetch.exists { transcript.swipeDown() }
        // The page is prose, so its row has no facts; the edit's preview
        // leaves a line out, which its row counts.
        let bare = detailsRowHeight(of: fetch)
        let edit = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.edit_file."))
            .containing(.any, identifier: "transcript.step.file.replay.go").firstMatch
        let withFacts = detailsRowHeight(of: edit)
        // The words fill the row's first line at this size, so facts that
        // stood beside them would be cut; under them, they add a line.
        XCTAssertGreaterThan(withFacts, bare + 10, "the facts share the words' line at the largest size")
    }

    /// At the largest size a patch's file line shows the file's name alone,
    /// and touch and hold on it copies the file's whole path. The test
    /// runner may not read the app's pasteboard, so the path is pasted into
    /// the message field, over a clipboard that starts with something else.
    func testAtTheLargestSizeAPatchsFileLineCopiesItsWholePath() {
        launch("-demo", "-session", "long", "-sheet", "settings",
               "-clipboardURL", "https://evener.example/before",
               "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.accessibilityExtraExtraExtraLarge.rawValue)
        setTranscriptVerbosity("activity")
        let transcript = waitFor("transcript")
        let patch = first("transcript.call.apply_patch.")
        for _ in 0..<90 where !patch.exists { transcript.swipeDown() }
        let call = revealRecordedCall("apply_patch")
        let path = "internal/deadletter/replay_test.go"
        let line = call.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier == 'transcript.preview.line' AND label == %@", path)).firstMatch
        visibleTranscriptAction(waitFor(line), named: "the patch's file line")
        waitUntilStill(line, "the opened patch is in place")
        shot("patch-file-line-largest-size")
        line.press(forDuration: 1.2)
        let copy = waitFor("overview.copy")
        shot("patch-file-line-menu-largest-size")
        copy.tap()
        waitUntilGone(copy)
        tap("dock.add")
        tap("dock.add.paste")
        let field = waitFor("dock.field")
        waitUntil("the message field holds the file's path") { field.value as? String == path }
    }

    func testADetailsRowsFactsGoUnderItsWordsWhenOneLineCannotHoldThem() {
        // The largest size short of the accessibility sizes, where the
        // command's three facts do not fit beside the words.
        launch("-demo", "-session", "long", "-sheet", "settings",
               "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.extraExtraExtraLarge.rawValue)
        setTranscriptVerbosity("activity")
        let fetch = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.web_fetch."))
            .containing(NSPredicate(format: "identifier == 'transcript.step' AND label CONTAINS %@",
                                    "Read the signature verification docs")).firstMatch
        let transcript = waitFor("transcript")
        for _ in 0..<90 where !fetch.exists { transcript.swipeDown() }
        _ = detailsRowHeight(of: fetch)
        // The edit's one fact fits beside the words, so its row is one line.
        let edit = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.edit_file."))
            .containing(.any, identifier: "transcript.step.file.replay.go").firstMatch
        let bare = detailsRowHeight(of: edit)
        let command = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.shell."))
            .containing(NSPredicate(format: "identifier == 'transcript.step' AND label CONTAINS %@",
                                    "Run the replay tests")).firstMatch
        let withFacts = detailsRowHeight(of: command)
        shot("details-row-facts-largest-standard-size")
        // Under the words, the facts add a caption's line to the row.
        XCTAssertGreaterThan(withFacts, bare + 5, "facts too long for the words' line stay on it, cut")
    }

    /// The height of the details row of an opened call at or below the
    /// transcript's reading position, reading on to it.
    private func detailsRowHeight(of call: XCUIElement, file: StaticString = #filePath, line: UInt = #line) -> CGFloat {
        let transcript = waitFor("transcript", file: file, line: line)
        for _ in 0..<12 where !call.exists { drag(transcript, by: -300) }
        let opened = element(waitFor(call, file: file, line: line).identifier)
        let details = first("transcript.step.evidence", in: opened)
        for _ in 0..<12 where !details.exists { drag(transcript, by: -300) }
        return waitFor(details, file: file, line: line).frame.height
    }

    func testPausesLeaveNoTimestampAboveNoticesOrMessages() {
        for size in [UIContentSizeCategory.large, .accessibilityExtraExtraExtraLarge] {
            launch("-demo", "-session", "working", "-sheet", "settings",
                   "-UIPreferredContentSizeCategoryName", size.rawValue)
            setTranscriptVerbosity("intent")
            let transcript = waitFor("transcript")
            for identifier in ["transcript.row.notice", "transcript.row.user"] {
                for _ in 0..<70 {
                    if onScreen(identifier) != nil { break }
                    dragBack(transcript)
                }
                XCTAssertNotNil(onScreen(identifier), "never scrolled into view: \(identifier)")
                XCTAssertNil(onScreen("transcript.row.time"))
            }
            shot("transcript-pauses-\(size.rawValue)")
        }
    }

    /// The space between the top of `row` and the bottom of the frame of the
    /// reply paragraph on screen nearest above it. A paragraph's frame runs
    /// past its words by the same amount under every paragraph, so only the
    /// difference between two such gaps is a distance between words.
    private func gapFromTheReplyAbove(_ row: XCUIElement, file: StaticString = #filePath, line: UInt = #line) throws
        -> CGFloat
    {
        waitUntilStill(waitFor("transcript", file: file, line: line), "the transcript is at rest")
        let reply = try XCTUnwrap(
            onScreen(NSPredicate(format: "identifier == 'transcript.row.assistant'"))
                .filter { $0.frame.minY < row.frame.minY }.last,
            "no reply stands on screen above \(row.identifier)", file: file, line: line)
        return row.frame.minY - reply.frame.maxY
    }

    /// A turn's gap, the space a row's slot keeps above its words, and the
    /// space between a reply and a row of its own turn, at the default text
    /// size.
    private static let turnGap: CGFloat = 24
    private static let rowLineInset: CGFloat = 12
    private static let proseToRow: CGFloat = 4

    func testATurnThatOpensWithARowStandsATurnsGapFromTheReplyAbove() throws {
        // A turn opens with the race run's ending, straight under the
        // turn before's reply; in that turn the watch's match sits under its
        // own turn's reply.
        launch("-fresh", "-demo", "transcript-rows", "-session", "transcript-rows")
        let ending = visibleTranscriptAction("transcript.go.job", searchEarlier: true)
        let betweenTurns = try gapFromTheReplyAbove(ending)
        shot("turn-gap")
        let match = visibleTranscriptAction("transcript.watch.match", searchEarlier: true)
        let withinTurn = try gapFromTheReplyAbove(match)
        XCTAssertGreaterThan(betweenTurns, withinTurn + 0.5, "a new turn's row stands as close as its own turn's row")
        // Above its slot the new turn's row keeps a turn's gap less what the
        // slot brings; its own turn's row keeps 4.
        XCTAssertGreaterThanOrEqual(betweenTurns - withinTurn, Self.turnGap - Self.rowLineInset - Self.proseToRow - 0.5,
                                    "a new turn's row stands less than a turn's gap from the reply above")
    }

    func testToolsShowsTheInputAndActivityAlsoShowsTheResult() {
        openRoundingConversation("tools")
        waitFor("transcript.step.input")
        XCTAssertFalse(element("transcript.toolOutput").exists)
        XCTAssertFalse(element("transcript.step.evidence").exists)
        // The stretch keeps its count line, and arrives open under it.
        XCTAssertLessThanOrEqual(waitFor("transcript.actionGroup").frame.maxY, element("transcript.step").frame.minY + 0.5)
        shot("tools-action")

        openRoundingConversation("activity")
        waitFor("transcript.step.input")
        waitFor("transcript.toolOutput")
        waitFor("transcript.step.evidence")
        XCTAssertLessThanOrEqual(waitFor("transcript.actionGroup").frame.maxY, element("transcript.step").frame.minY + 0.5)
        shot("activity-action")
        tap("transcript.step")
        waitUntilGone(element("transcript.step.evidence"))
        XCTAssertFalse(element("transcript.toolOutput").exists)
        XCTAssertTrue(element("transcript.step.input").exists)
    }

    func testOpeningAReadAtTheLiveEndKeepsItsTitleAndEvidenceInReach() {
        // The rollup schema session ends with a numbered file read and its answer.
        launch("-demo", "-session", "local:d0560ec5b1779c9fed2e71", "-sheet", "settings",
               "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.medium.rawValue)
        setTranscriptVerbosity("tools")
        rotate(to: .landscapeLeft)
        let title = waitFor("transcript.step")
        XCTAssertFalse(element("transcript.jumpToLatest").exists)
        XCTAssertTrue(title.isHittable)
        let initialCenter = title.frame.midY
        XCTAssertGreaterThanOrEqual(initialCenter, element("conversation.heading").frame.maxY)
        title.tap()
        let evidence = waitFor("transcript.step.evidence")
        waitUntilStill(evidence, "the expanded read is in place")
        let area = readableArea()
        let top = max(area.minY, element("conversation.heading").frame.maxY)
        XCTAssertGreaterThanOrEqual(title.frame.midY, top)
        XCTAssertEqual(title.frame.midY, initialCenter, accuracy: 1)
        // What the read opened starts in view, under its title. The row to
        // its full details ends the block, below what the read shows, and
        // takes one tap once it is scrolled to.
        let shown = waitFor(first("transcript.preview.line"))
        XCTAssertGreaterThan(shown.frame.minY, title.frame.maxY)
        XCTAssertLessThan(shown.frame.minY, area.maxY)
        XCTAssertGreaterThan(evidence.frame.minY, shown.frame.maxY)
        visibleTranscriptAction("transcript.step.evidence").tap()
        waitFor("evidence")
    }

    func testInlineShellOutputRendersTerminalEscapes() throws {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("full")

        // The failed test run's output ends in lines its runner printed in
        // red, and an opened command shows the last lines of its output.
        // Only that run's own lines are read: a later run that passed prints
        // the same package path, and no red.
        let failedRun = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.shell."))
            .containing(NSPredicate(format: "identifier == %@ AND label BEGINSWITH %@",
                                    "transcript.step", "Run the dead-letter tests"))
            .firstMatch
        let lines = failedRun.descendants(matching: .any).matching(identifier: "transcript.preview.line")
        let area = readableArea()
        let transcript = waitFor("transcript")
        for _ in 0..<30 {
            let shown = lines.allElementsBoundByIndex.filter { $0.exists && area.contains($0.frame) }
            if shown.count == lines.count, !shown.isEmpty { break }
            dragBack(transcript)
        }
        let output = lines.allElementsBoundByIndex
        XCTAssertFalse(output.isEmpty, "the failed run's output never came into view")
        // The run's last line is its package's result, with the time the
        // demo recorded for the failed run.
        XCTAssertTrue(output.contains { $0.label.contains("0.311s") })
        for line in output {
            XCTAssertFalse(line.label.contains("[31m"))
            XCTAssertFalse(line.label.contains("[0m"))
        }
        shot("transcript-inline-terminal")
    }

    /// Moves the transcript back one short, settled step. A full swipe can
    /// fling past a row between checks, and a row farther back than the
    /// screen it skipped never returns.
    private func dragBack(_ transcript: XCUIElement) {
        let frame = transcript.frame
        let area = readableArea()
        let bars = [element("conversation.heading"), element("conversation.status")]
        let top = max(area.minY, bars.filter(\.exists).map(\.frame.maxY).max() ?? area.minY)
        let distance = max(0, min(183, area.maxY - top - 16))
        let start = transcript.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: frame.width * 0.5, dy: top + 8 - frame.minY))
        let end = start.withOffset(CGVector(dx: 0, dy: distance))
        start.press(forDuration: 0.05, thenDragTo: end, withVelocity: .slow, thenHoldForDuration: 0.15)
    }

    func testAConversationWithNothingUnseenOpensAtTheLiveEnd() {
        // A fresh install has seen nothing of the session, so there is no
        // unseen reply to open at: it opens at the live end and stays there
        // while the rows below the screen are measured.
        // Untouched, and unasked: a query of the screen lays the list out,
        // which a person's opening does not.
        launch("-demo", "-session", "long")
        Thread.sleep(forTimeInterval: 4)
        XCTAssertFalse(element("transcript.jumpToLatest").exists, "opened away from the live end")
        XCTAssertFalse(element("transcript.newBelow").exists, "opened away from the live end")

        // The dock's accessibility frame includes the floating Needs you
        // button above it. The composer is the full-width reading boundary.
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.row.")).allElementsBoundByIndex
            .filter(\.exists)
        let last = rows.max { $0.frame.maxY < $1.frame.maxY }
        let dock = waitFor("conversation.dock.bar")
        let composer = waitFor(first("dock.composer", in: dock))
        XCTAssertNotNil(last)
        if let last {
            XCTAssertTrue(last.isHittable)
            XCTAssertLessThanOrEqual(last.frame.maxY, composer.frame.minY)
        }
        shot("transcript-opened-at-end")
    }

    /// At the largest text size the list measures rows far from the height it
    /// guessed, and moves by itself while it does. Which change comes first
    /// varies from launch to launch, so the conversation is opened six times.
    func testAWorkingConversationOpensAtTheLiveEndAtTheLargestTextSize() {
        for opening in 0..<6 {
            launch("-demo", "-session", "working", "-UIPreferredContentSizeCategoryName",
                   UIContentSizeCategory.accessibilityExtraExtraExtraLarge.rawValue)
            waitFor("transcript")
            // Rows go on arriving after the list has measured the ones it
            // opened with. At the end the watch's match shows; away from
            // it, the way back says that something arrived.
            let match = element("transcript.watch.match")
            let newBelow = element("transcript.newBelow")
            waitUntil("opening \(opening): later rows arrived") { match.exists || newBelow.exists }
            shot("largest-text-opened-\(opening)", wholeScreen: true)
            XCTAssertFalse(newBelow.exists, "opening \(opening): away from the live end")
            XCTAssertFalse(element("transcript.jumpToLatest").exists, "opening \(opening): away from the live end")
            let message = element("transcript.row.user")
            XCTAssertFalse(message.exists && message.frame.intersects(readableArea()),
                           "opening \(opening): the first message is on screen")
        }
    }

    func testAThoughtOpensInPlaceAndFoldsAgain() throws {
        // The working session's first thought is Markdown: a lead paragraph
        // and a list of three items. Full opens thoughts.
        launch("-demo", "idle", "-session", "working", "-sheet", "settings")
        setTranscriptVerbosity("full")
        readOnFromTheFirstMessage(until: "transcript.row.thought")
        let thought = try XCTUnwrap(onScreen("transcript.row.thought"))
        let opened = waitFor(first("transcript.opened", in: thought))
        shot("transcript-thought-open")

        // It is set as Markdown: each paragraph and list item is a row of
        // its own, under the line's words.
        waitUntil("the opened thought holds the Markdown view's rows") { opened.staticTexts.count >= 4 }
        let line = thought.buttons.firstMatch.frame
        XCTAssertEqual(opened.staticTexts.firstMatch.frame.minX - line.minX, Self.markColumn, accuracy: 2)

        // Every thought line shares one identifier and Full opens them all,
        // so this one is found again by where it stands: its line stays put
        // and its text opens just under it.
        let openedTop = opened.frame.minY
        let openUnderLine = { self.onScreen("transcript.opened").map { abs($0.frame.minY - openedTop) < 2 } ?? false }
        let fold = app.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: line.midX, dy: line.midY))
        // The line's words are the thought's own, so VoiceOver hears from
        // its value whether it is folded.
        let openValue = try XCTUnwrap(thought.buttons.firstMatch.value as? String)
        fold.tap()
        waitUntil("the thought folds") { !openUnderLine() }
        let foldedLine = try XCTUnwrap(onScreen(NSPredicate(format: "identifier == %@", "transcript.row.thought"))
            .map { $0.buttons.firstMatch }.first { abs($0.frame.midY - line.midY) < 2 })
        XCTAssertNotEqual(foldedLine.value as? String, openValue, "the line does not say it is folded")
        fold.tap()
        waitUntil("the thought opens again") { openUnderLine() }
    }

    func testAMessageOffersCopyAndShare() throws {
        openLongConversation()
        // Use the reply after the person's message. The earlier code block has
        // its own Copy control and contributes elements to the assistant row query.
        let message = scrollBack(to: "transcript.row.user")
        let assistantRows = onScreen(NSPredicate(format: "identifier == %@", "transcript.row.assistant"))
        let reply = try XCTUnwrap(assistantRows.first { $0.elementType == .staticText && $0.frame.minY >= message.frame.maxY })
        reply.press(forDuration: 1.2)
        waitFor("transcript.menu.copy")
        waitFor("transcript.menu.share")
        shot("transcript-reply-menu")
        tap("transcript.menu.copy")
        waitUntilGone(element("transcript.menu.copy"))

        // The person's own message, held.
        message.press(forDuration: 1.2)
        waitFor("transcript.menu.copy")
        shot("transcript-message-menu")
        tap("transcript.menu.copy")
        waitUntilGone(element("transcript.menu.copy"))
    }

    /// Touch and hold on a sent message opens the app's menu alone, with no
    /// word selected under the system's edit menu. The sheet its Select text…
    /// opens is where a range is picked, with that edit menu.
    func testHoldingASentMessageOpensOneMenu() {
        openLongConversation()
        scrollBack(to: "transcript.row.user").press(forDuration: 1.2)
        let select = checkOnlyTheAppsMenuOpened("transcript-message-one-menu")

        // The same query finds the edit menu where a range is picked.
        select.tap()
        waitFor("quote.text").coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 27, dy: 27)).doubleTap()
        waitFor(app.menuItems.firstMatch)
    }

    func testAToolCallOpensItsEvidence() {
        openLongConversation()
        waitFor("transcript").swipeDown()
        scrollBack(to: "transcript.step")
        waitFor("transcript.jumpToLatest")
        let records = NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.")
        // A call drawn as a link to an agent has no step to open.
        guard let visible = onScreen(records).first(where: {
            element($0.identifier).buttons["transcript.step"].firstMatch.exists
        }) else { return XCTFail("No tool call on screen is a step") }
        let record = element(visible.identifier)
        let evidence = first("transcript.step.evidence", in: record)
        if !evidence.exists { waitFor(record.buttons["transcript.step"].firstMatch).tap() }
        let passage = readingRow().label
        let details = waitFor(evidence)
        XCTAssertTrue(readableArea().contains(CGPoint(x: details.frame.midX, y: details.frame.midY)))
        details.tap()
        waitFor("evidence")
        tap("BackButton")
        waitFor("transcript.jumpToLatest")
        waitUntil("the parent passage is visible again") { self.row(reading: passage) != nil }
    }

    func testAPendingQuestionAllowsTextSelectionWithoutQuotingIntoAHiddenDraft() {
        launch("-demo", "-session", "question")
        waitFor("dock.question")
        scrollBack(to: "transcript.row.user").press(forDuration: 1.2)
        let canQuote = waitFor("transcript.menu.quote").isEnabled
        tap("transcript.menu.select")
        let words = waitFor("quote.text")
        words.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 27, dy: 27)).doubleTap()
        waitFor(app.menuItems.firstMatch)
        XCTAssertFalse(waitFor("quote.insert").isEnabled)
        XCTAssertFalse(canQuote)
    }

    /// A finished agent's transcript has no composer. Its messages offer
    /// their words for selection, and neither the menu nor the sheet offers
    /// a quote.
    func testAReadOnlyTranscriptOffersTextSelectionAndNoQuote() {
        launch("-demo", "idle", "-session", "long", "-push", "delegate")
        waitFor("conversation.agentIdentity")
        waitUntilGone(element("dock.field"))
        let message = scrollBack(to: "transcript.row.user")
        let drawn = message.label
        message.press(forDuration: 1.2)
        let select = waitFor("transcript.menu.select")
        XCTAssertFalse(element("transcript.menu.quote").exists)
        shot("read-only-message-menu")
        select.tap()
        let words = waitFor("quote.text")
        let source = (words.value as? String) ?? words.label
        XCTAssertFalse(source.isEmpty)
        XCTAssertTrue(drawn.contains(source), "the sheet does not show the message's words")
        waitFor("quote.cancel")
        XCTAssertFalse(element("quote.insert").exists)
        shot("read-only-select-text")
    }

    func testQuotingAPassageKeepsTheDraftAndPlacesTheNextWordsAfterTheQuote() {
        openLongConversation()
        let field = element("dock.field")
        let draft = "Initial observations"
        type(draft, into: "dock.field")
        // Scrolling the transcript dismisses the keyboard and leaves the draft intact.
        let transcript = element("transcript")
        transcript.swipeDown()
        let passage = scrollBack(to: "transcript.row.assistant")
        passage.press(forDuration: 1.2)
        tap("transcript.menu.quote")
        waitUntil("the passage is appended and ready for a response") {
            guard let text = field.value as? String else { return false }
            return text.hasPrefix(draft + "\n\n> ") && text.hasSuffix("\n\n")
                && self.app.keyboards.firstMatch.exists
        }
        let quoted = field.value as? String
        let response = "Check this assumption"
        field.typeText(response)
        // `typeText` can return before the field has the last letters.
        waitUntil("the typed words are in the draft") { (field.value as? String)?.contains(response) == true }
        XCTAssertEqual(field.value as? String, (quoted ?? "") + response)
    }

    func testQuotedTextUsesTheSelectedPassageOfAnAssistantAndUserMessage() throws {
        launch("-demo", "idle", "-session", "working")
        let field = waitFor("dock.field")
        var draft = "Reading notes"
        type(draft, into: "dock.field")
        for author in ["assistant", "user"] {
            dismissTranscriptKeyboard()
            scrollBack(to: "transcript.row." + author).press(forDuration: 1.2)
            tap("transcript.menu.select")
            let words = waitFor("quote.text")
            let insert = waitFor("quote.insert")
            XCTAssertFalse(insert.isEnabled)
            let whole = (words.value as? String) ?? words.label
            let selected = try XCTUnwrap(whole.split(whereSeparator: \.isWhitespace).first.map(String.init))
            XCTAssertNotEqual(whole, selected)
            // Double-tap inside the first word of this immutable message.
            words.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 27, dy: 27)).doubleTap()
            waitUntil("a text range is selected") { insert.isEnabled }
            insert.tap()
            if !draft.hasSuffix("\n\n") { draft += "\n\n" }
            draft += "> " + selected + "\n\n"
            waitUntilGone(words)
            XCTAssertEqual(field.value as? String, draft)
        }
    }

    func testAMessagesMenuStaysTappableWhileTheSessionStreams() throws {
        launch("-demo", "busy", "-session", "working")
        waitFor(first("transcript.row."))
        try XCTUnwrap(onScreen("transcript.row.assistant")).press(forDuration: 1.2)
        let item = waitFor("transcript.menu.select")
        try checkStaysTappableWhileStreaming(item)
        item.tap()
        waitFor("quote.text")
    }

    /// Touch and hold on a reply's words opens the app's menu alone, with no
    /// word selected under the system's edit menu. The sheet its Select text…
    /// opens is where a range is picked, with that edit menu.
    func testHoldingAReplyOpensOneMenu() throws {
        openLongConversation()
        // Prose is a row of plain text; a code block's controls are not.
        let prose = NSPredicate(format: "identifier == 'transcript.row.assistant' AND elementType == %lu",
                                XCUIElement.ElementType.staticText.rawValue)
        waitUntil("a reply is on screen") { !self.onScreen(prose).isEmpty }
        // The lowest reply shows all its lines at the live end.
        let reply = try XCTUnwrap(onScreen(prose).last)
        waitUntilStill(reply, "the reply is at rest")
        // The middle line, near its start: every line of a paragraph has words there.
        reply.coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 0.5))
            .withOffset(CGVector(dx: 40, dy: 0)).press(forDuration: 1.2)
        let select = checkOnlyTheAppsMenuOpened("transcript-reply-one-menu")

        // The same query finds the edit menu where a range is picked.
        select.tap()
        waitFor("quote.text").coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 27, dy: 27)).doubleTap()
        waitFor(app.menuItems.firstMatch)
    }

    /// Code inside a reply is under the reply's menu, as its prose is.
    func testHoldingACodeBlockInAReplyOpensOneMenu() {
        openLongConversation()
        let code = element("markdown.codeLines", holding: scrollBack(to: "markdown.codeLines").label)
        waitUntilStill(code, "the code is at rest")
        // On the second line, past its indent: every block in this
        // conversation has code there.
        code.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 60, dy: 30)).press(forDuration: 1.2)
        checkOnlyTheAppsMenuOpened("transcript-reply-code-one-menu").tap()
        waitFor("quote.text")
    }

    /// A link in a reply takes a tap. Touch and hold on it still opens the
    /// app's menu alone, as on the words around it.
    func testHoldingALinkInAReplyOpensOneMenu() {
        launch("-demo", "idle", "-session", "working")
        let link = waitFor(app.links["task:4"])
        waitUntilStill(link, "the reply is at rest")
        link.press(forDuration: 1.2)
        _ = checkOnlyTheAppsMenuOpened("transcript-reply-link-one-menu")
    }

    /// Waits for the menu a touch and hold opened to come to rest, checks
    /// that the system's edit menu is not open too, and returns the menu's
    /// Select text… item.
    private func checkOnlyTheAppsMenuOpened(
        _ name: String, file: StaticString = #filePath, line: UInt = #line
    ) -> XCUIElement {
        let select = waitFor("transcript.menu.select", file: file, line: line)
        waitUntilStill(select, "the app's menu is at rest", file: file, line: line)
        shot(name)
        // The system's edit menu holds menu items; the app's holds buttons.
        XCTAssertFalse(app.menuItems.firstMatch.exists, "the system's edit menu opened too", file: file, line: line)
        return select
    }

    func testAnImageOpensToTheFullScreen() throws {
        openLongConversation()
        let transcript = waitFor("transcript")
        // A fling can take the strip from behind the header to behind the dock.
        // Switch to short drags as soon as the list prepares it.
        for _ in 0..<16 {
            if element("transcript.image").exists { break }
            transcript.swipeDown()
        }
        let image = visibleTranscriptAction("transcript.image", searchEarlier: true)
        drag(transcript, by: readableArea().midY - image.frame.minY, velocity: .fast)
        shot("transcript-image")
        let message = try XCTUnwrap(onScreen("transcript.row.user"))
        let margin = message.frame.minX
        let before = image.frame
        pullLeft(from: CGPoint(x: before.minX + 240, y: before.minY + 50)) {
            XCTAssertLessThan(image.frame.minX, before.minX)
            XCTAssertEqual(message.frame.minX, margin, accuracy: 1)
        }
        XCTAssertLessThan(image.frame.minX, before.minX)
        image.tap()
        waitFor("imageViewer.done")
        shot("transcript-image-full-screen")
        tap("imageViewer.done")
        waitUntilGone(element("imageViewer.done"))
    }

    // MARK: Scrolling

    func testAppearanceSizesFoldedThoughtsAndIntentsTogether() throws {
        // The tap targets stay the same height. Sample the opening capital
        // on each line, skipping the tool glyph and later descenders.
        func inkHeight(_ line: XCUIElement, inset: CGFloat) throws -> CGFloat {
            guard line.frame.width >= inset + 40 else { XCTFail(); return 0 }
            // In landscape the screenshot's backing pixels are still in portrait.
            let capture = line.screenshot().image
            let upright = UIGraphicsImageRenderer(size: capture.size).image { _ in capture.draw(at: .zero) }
            let image = try XCTUnwrap(upright.cgImage)
            let scale = CGFloat(image.width) / line.frame.width
            let pixels = grayscale(image)
            let columns = Int(inset * scale)..<Int((inset + 40) * scale)
            let ink = (0..<image.height).filter { y in
                columns.contains { x in abs(Int(pixels[y * image.width + x]) - Int(pixels[0])) > 40 }
            }
            XCTAssertFalse(ink.isEmpty)
            return CGFloat(ink.count) / scale
        }

        func heights(smallest: Bool) throws -> (thought: CGFloat, intent: CGFloat) {
            launch("-demo", "transcript-rows", "-session", "transcript-rows", "-sheet", "settings")
            if smallest {
                tap("settings.appearance")
                let decrease = waitFor("appearance.textSize").buttons.element(boundBy: 0)
                for _ in 0..<3 { decrease.tap() }
                tapBack(inSheet: "sheet.settings")
            }
            setTranscriptVerbosity("intent")
            let thought = visibleTranscriptAction("transcript.row.thought", searchEarlier: true)
            let opening = try inkHeight(thought.buttons.firstMatch, inset: 0)
            let edit = waitFor(first("transcript.call.edit_file.")).identifier
            let call = visibleTranscriptAction(edit, searchEarlier: true)
            shot(smallest ? "thought-and-intent-smallest" : "thought-and-intent-system")
            return (opening, try inkHeight(call.buttons["transcript.step"].firstMatch, inset: 22))
        }

        let normal = try heights(smallest: false)
        let small = try heights(smallest: true)
        XCTAssertLessThan(small.intent, normal.intent)
        XCTAssertLessThan(small.thought, normal.thought)
        XCTAssertEqual(small.thought / normal.thought, small.intent / normal.intent, accuracy: 0.09)
    }

    func testAppearanceSizesTheConversationFromSettings() {
        let session = openARestingSession()
        let before = waitFor(first("transcript.row.assistant")).frame.height
        backToTheBoard()
        tap("board.settings")
        tap("settings.appearance")
        let type = waitFor("appearance.textSize")
        let initialValue = type.value as? String
        let sample = waitFor("appearance.preview.prose")
        let initialHeight = sample.frame.height
        type.buttons.element(boundBy: 1).tap()
        waitUntil("the preview reflows at the larger reading size") {
            sample.frame.height > initialHeight
        }
        let chosenValue = type.value as? String
        XCTAssertNotEqual(initialValue, chosenValue)
        shot("appearance-settings")
        tap("BackButton")
        tap("sheet.settings.done")
        tap(session)
        XCTAssertGreaterThan(waitFor(first("transcript.row.assistant")).frame.height, before)
        backToTheBoard()
        tap("board.settings")
        tap("settings.appearance")
        XCTAssertEqual(waitFor("appearance.textSize").value as? String, chosenValue)
    }

    func testScrollingAwayOffersTheWayBack() {
        openLongConversation()
        let transcript = element("transcript")
        transcript.swipeDown()
        transcript.swipeDown()

        let pill = waitFor("transcript.jumpToLatest")
        shot("transcript-scrolled-away")
        pill.tap()
        waitUntilGone(pill)
        shot("transcript-back-at-the-end")
    }

    func testTheBeginningIsReachedWithNoButton() {
        openLongConversation()
        // Older turns load as the person nears them. At the very beginning
        // another swipe moves nothing and the first message leads the page.
        let transcript = element("transcript")
        var top = topRow()
        var last = (top.label, top.frame)
        for _ in 0..<40 {
            transcript.swipeDown(velocity: .fast)
            top = topRow()
            if (top.label, top.frame) == last { break }
            last = (top.label, top.frame)
        }
        XCTAssertEqual(topRow().identifier, "transcript.row.user")
        shot("transcript-beginning")
    }

    func testAReplyStreamsWhileThePersonReadsElsewhere() {
        // The demo's working session writes by itself.
        launch("-demo", "-session", "working")
        waitFor("transcript")
        waitFor(first("transcript.row."))
        let status = waitFor("conversation.status")
        waitUntilStill(status, "the activity pill came to rest")
        let target = status.frame
        let title = waitFor("conversation.title").frame
        shot("transcript-following")
        XCTAssertFalse(element("conversation.project").exists)
        XCTAssertGreaterThanOrEqual(target.minY, title.maxY)
        XCTAssertLessThanOrEqual(target.minY - title.maxY, 14)
        let transcript = element("transcript")
        transcript.swipeDown()
        transcript.swipeDown()
        let reading = topRow()
        let label = reading.label
        let before = reading.frame
        shot("transcript-reading-elsewhere")

        // The agent writes on at the end, and the control says so.
        waitFor("transcript.newBelow")
        XCTAssertFalse(status.exists)
        windowCoordinate(x: target.midX, y: target.midY).tap()
        XCTAssertFalse(element("sheet.overview").exists)
        XCTAssertEqual(element("conversation.title").frame, title)

        // What the person was reading has not moved.
        XCTAssertEqual(row(reading: label)?.frame, before)
        shot("transcript-new-below")

        tap("transcript.newBelow")
        waitUntilGone(element("transcript.newBelow"))
        waitFor(status)
        XCTAssertEqual(element("conversation.title").frame, title)
        shot("transcript-following-again")
    }

    func testARotationKeepsThePlace() {
        openLongConversation()
        let transcript = element("transcript")
        dragBack(transcript)
        waitFor("transcript.jumpToLatest")
        // Choose text near the reading edge: a row far down the portrait
        // screen can fall below the landscape dock without the reader moving.
        let area = readableArea()
        let readingEdge = area.minY + area.height / 8
        var passage = readingRow()
        // Reversing brings the title back. Keep moving toward earlier text
        // in steps no larger than the band in which the row must land.
        for _ in 0..<8 where passage.frame.minY > readingEdge {
            let start = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.35))
            let end = start.withOffset(CGVector(dx: 0, dy: area.height / 8))
            start.press(forDuration: 0.05, thenDragTo: end, withVelocity: .slow, thenHoldForDuration: 0.15)
            passage = readingRow()
        }
        XCTAssertLessThanOrEqual(passage.frame.minY, readingEdge)
        let reading = passage.label
        shot("transcript-portrait")

        rotate(to: .landscapeLeft)
        // The row the person was on is still on screen, and they are still
        // away from the end.
        waitFor("transcript.jumpToLatest")
        XCTAssertNotNil(row(reading: reading))
        shot("transcript-landscape")

        // Turned back, the place still holds.
        rotate(to: .portrait)
        waitFor("transcript.jumpToLatest")
        XCTAssertNotNil(row(reading: reading))
    }

    func testARotationAtTheLiveEndStaysAtTheLiveEnd() {
        launch("-demo", "-session", "long")
        Thread.sleep(forTimeInterval: 3)
        XCTAssertFalse(element("transcript.jumpToLatest").exists, "opened away from the live end")

        // A rotation changes the height of every row and of the screen; the
        // person did not scroll, so they are still at the end after it.
        rotate(to: .landscapeLeft)
        XCTAssertFalse(element("transcript.jumpToLatest").exists, "the rotation left the live end")
        shot("transcript-landscape-at-end")

        rotate(to: .portrait)
        XCTAssertFalse(element("transcript.jumpToLatest").exists, "turning back left the live end")
    }

    /// Not a pass or fail on speed: a simulator on a shared Mac says little
    /// about a phone. It runs the measurement and keeps what it said, in
    /// the screenshots and in the test's log.
    func testScrollingWhileAReplyStreamsIsMeasured() {
        openLongConversation(measuring: true)
        let transcript = element("transcript")
        // Load every older page first, so the list is as long as it gets.
        // Each page that arrives above the reader is noted with how far it
        // moved their place.
        for _ in 0..<12 { transcript.swipeDown(velocity: .fast) }
        let prepends = element("transcript.measure.prepends")
        if prepends.exists {
            print("TRANSCRIPT PREPENDS MEASURED: \(prepends.label)")
            shot("transcript-measured-prepends")
        }
        for _ in 0..<12 { transcript.swipeUp(velocity: .fast) }

        type("Walk me through the replay path once more", into: "dock.field")
        waitForKeyboard()
        let area = readableArea()
        let start = app.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: area.midX, dy: area.minY + area.height * 0.2))
        let end = start.withOffset(CGVector(dx: 0, dy: area.height * 0.6))
        tap("dock.send")

        // Querying the accessibility tree between flicks blocks the app's main
        // thread. Read the meter once, after its twelve-second sample.
        let deadline = ContinuousClock.now + .seconds(12)
        var flicks = 0
        while ContinuousClock.now < deadline, flicks < 30 {
            start.press(forDuration: 0.04, thenDragTo: end, withVelocity: .fast, thenHoldForDuration: 0)
            end.press(forDuration: 0.04, thenDragTo: start, withVelocity: .fast, thenHoldForDuration: 0)
            flicks += 1
        }
        let report = waitFor("transcript.measure")
        let attachment = XCTAttachment(string: report.label)
        attachment.name = "transcript-scroll-measurement"
        attachment.lifetime = .keepAlways
        add(attachment)
        print("TRANSCRIPT SCROLL MEASURED: \(report.label) · \(flicks * 2) flicks")
        shot("transcript-measured")
    }

    // MARK: Sending

    func testDoubleTappingQueuedSendLeavesTheTurnRunningAndStopInReach() throws {
        // This working session stays live until the person interrupts it.
        launch("-demo", "approval-testing", "-session", "working")
        waitFor("dock.stop")
        let message = "Check the next export"
        type(message, into: "dock.field")
        waitForKeyboard()
        let steer = waitFor("dock.steer")
        let send = waitFor("dock.send")
        let primary = send.frame
        func checkAction(_ button: XCUIElement) {
            XCTAssertFalse(button.label.isEmpty)
            XCTAssertTrue(button.isEnabled)
            XCTAssertGreaterThanOrEqual(button.frame.width, 44)
            XCTAssertEqual(button.frame.width, button.frame.height, accuracy: 1)
        }
        shot("queue-or-steer")
        checkAction(steer)
        checkAction(send)
        XCTAssertTrue(steer.isHittable)
        XCTAssertTrue(send.isHittable)
        XCTAssertLessThanOrEqual(steer.frame.maxX, primary.minX + 1)
        XCTAssertEqual(steer.frame.midY, primary.midY, accuracy: 1)
        send.doubleTap()
        waitFor(element("dock.waiting.row", holding: message))
        let stop = waitFor("dock.stop")
        shot("queue-with-stop")
        checkAction(stop)
        XCTAssertEqual(count(of: "dock.waiting.row", holding: message), 1)
        XCTAssertEqual(stop.frame.midX, primary.midX, accuracy: 1)
        let image = try XCTUnwrap(stop.screenshot().image.cgImage)
        let pixels = rgba(image)
        let red = stride(from: 0, to: pixels.count, by: 4).filter { i in
            Int(pixels[i]) - Int(max(pixels[i + 1], pixels[i + 2])) > 40
        }
        XCTAssertGreaterThan(red.count, image.width * image.height / 30)
        // The queue changes the dock's accessibility bounds. Test the
        // visible target by pressing it where the person just sent.
        windowCoordinate(x: primary.midX, y: primary.midY).tap()
        waitUntilGone(stop)
    }

    func testSendingFollowsTheReplyToTheEnd() {
        openLongConversation()
        let transcript = element("transcript")
        transcript.swipeDown()
        waitFor("transcript.jumpToLatest")

        let message = "Please check the replay tests again"
        type(message, into: "dock.field")
        sendOnceTheKeyboardIsUp()

        // Sending brings the person back to the live end, where the message
        // waits and then stands recorded, once.
        waitFor(element("transcript.row.user", holding: message))
        waitUntilGone(element("transcript.pending", holding: message))
        XCTAssertEqual(count(of: "transcript.row.user", holding: message), 1)
        waitUntilGone(element("transcript.jumpToLatest"))
        shot("transcript-sent")
    }

    func testSendingFromAReopenedPlaceGoesToTheEnd() {
        let reading = leaveAndReopenHistory()
        XCTAssertNotNil(row(reading: reading))

        let message = "Carry on from here"
        type(message, into: "dock.field")
        tap("dock.send")

        // Sending takes the person to the end, where their message is, and
        // keeps them there while the answer comes.
        waitUntil("the message is on screen") {
            self.onScreen(NSPredicate(format: "identifier BEGINSWITH %@ AND label CONTAINS %@", "transcript.", message))
                .isEmpty == false
        }
        waitUntilGone(element("transcript.jumpToLatest"))
        XCTAssertFalse(element("transcript.newBelow").exists)
        shot("transcript-sent-from-a-place")
    }

    func testTheWayBackIsCentredOnTheTriageButtonsRow() {
        openLongConversation()
        let transcript = element("transcript")
        transcript.swipeDown()
        transcript.swipeDown()
        let pill = waitFor("transcript.jumpToLatest")
        // The long conversation's dock holds the floating triage button
        // over its transcript, at the trailing edge of the way back's row.
        // Beside a rail the button is in the rail, outside the reading
        // column, and shares nothing with the way back.
        let triage = waitFor("conversation.needsYou")
        XCTAssertEqual(
            app.descendants(matching: .any).matching(identifier: "conversation.needsYou").count, 1,
            "exactly one triage control exists")
        let composer = waitFor("dock.composer")
        let overview = waitFor("conversation.overview")
        let find = waitFor("conversation.find")
        let besideRail = abs(overview.frame.midX - find.frame.midX) <= 8
            && abs(overview.frame.minY - find.frame.minY) > 20
        if besideRail {
            // The rail carries the triage button in its column, on whichever
            // edge it sits. The way back is centred in the reading column,
            // which the composer spans, clear of the rail.
            XCTAssertLessThanOrEqual(abs(triage.frame.midX - find.frame.midX), 8, "the triage button is in the rail")
            XCTAssertEqual(pill.frame.midX, composer.frame.midX, accuracy: 1, "the way back is centred")
            XCTAssertFalse(pill.frame.intersects(triage.frame))
            if triage.frame.midX > transcript.frame.midX {
                XCTAssertGreaterThanOrEqual(
                    triage.frame.minX, transcript.frame.maxX - 84, "the triage button is in the trailing rail")
                XCTAssertLessThanOrEqual(
                    triage.frame.maxX, transcript.frame.maxX, "the triage button is in the trailing rail")
                XCTAssertGreaterThanOrEqual(
                    triage.frame.minX, composer.frame.maxX, "the triage button is outside the reading edge")
            } else {
                XCTAssertLessThanOrEqual(
                    triage.frame.maxX, transcript.frame.minX + 84, "the triage button is in the leading rail")
                XCTAssertGreaterThanOrEqual(
                    triage.frame.minX, transcript.frame.minX, "the triage button is in the leading rail")
                XCTAssertLessThanOrEqual(
                    triage.frame.maxX, composer.frame.minX, "the triage button is outside the reading edge")
            }
        } else {
            XCTAssertEqual(pill.frame.midX, transcript.frame.midX, accuracy: 1, "the way back is centred")
            XCTAssertEqual(pill.frame.midY, triage.frame.midY, accuracy: 1, "the two share one row")
            XCTAssertLessThan(pill.frame.maxX, triage.frame.minX, "the triage button is past the way back")
            XCTAssertLessThanOrEqual(
                abs(triage.frame.maxX - composer.frame.maxX), 8, "the triage button is at the trailing edge")
        }
        shot("transcript-way-back")
    }

    func testTheEndStaysInSightThroughAWholeReply() {
        // Measuring, the transcript reports twelve seconds after a send,
        // which is longer than the demo's agent takes to answer. The report
        // is this test's sign that the reply has ended.
        openLongConversation(measuring: true)
        type("Please check the replay tests again", into: "dock.field")
        sendOnceTheKeyboardIsUp()
        waitFor("transcript.measure")

        // The reply was followed to its end: its last words are on screen,
        // and nothing offers a way back to where the person already is.
        shot("transcript-reply-finished")
        XCTAssertNotNil(onScreen("transcript.row.assistant"))
        XCTAssertFalse(element("transcript.jumpToLatest").exists)
        XCTAssertFalse(element("transcript.newBelow").exists)
    }

    // MARK: Coming back

    /// Sends a message to a session at rest and leaves for the Board while
    /// the agent answers, waits there for the answer to end, and opens the
    /// session again. The answer is new to the person: they left before it
    /// was written.
    private func comeBackToAnAnswer(verbosity: String? = nil, textSize: UIContentSizeCategory? = nil) {
        let session = openARestingSession(verbosity: verbosity, textSize: textSize)
        type("Summarize where this stands", into: "dock.field")
        sendOnceTheKeyboardIsUp()
        // The demo's agent takes seconds to answer, and Back is one tap.
        backToTheBoard()

        // The turn ends while the person is on the Board.
        let recent = waitFor("board.section.recent")
        waitFor(recent.descendants(matching: .any).matching(identifier: session).firstMatch)

        tap(session)
    }

    func testComingBackShowsWhatArrivedSinceThePersonLeft() {
        comeBackToAnAnswer()
        // The conversation opens at what is new, under the divider.
        waitFor("transcript.seen")
        shot("transcript-came-back")
        scrollBack(to: "transcript.seen")
        shot("transcript-seen-divider")
    }

    func testComingBackToAShortAnswerIsComingBackToTheEnd() {
        // The short answer fits the Duo cover's reading area at a compact text
        // size, so the place the person comes back to is the live end.
        comeBackToAnAnswer(verbosity: "chat", textSize: .small)
        // All that is new fits on the screen, so the place the person comes
        // back to is the live end: the answer is on screen, and nothing
        // offers a way back to where they already are.
        waitFor("transcript.seen")
        waitUntil("the answer is on screen") { self.onScreen("transcript.row.assistant") != nil }
        waitUntilGone(element("transcript.jumpToLatest"))
        XCTAssertFalse(element("transcript.newBelow").exists)
        shot("transcript-came-back-to-the-end")
    }

    func testReopeningReturnsToThePlaceThePersonLeft() {
        let reading = leaveAndReopenHistory()
        shot("transcript-place-returned")
        XCTAssertNotNil(row(reading: reading))
    }

    // MARK: Session info

    func testArchivingAStoppedForkLeavesTheConversationForTheBoard() {
        launch("-demo", "-session", "ended")
        waitFor(first("transcript.row."))
        XCTAssertFalse(element("conversation.agentIdentity").exists)
        // The fork carries a parent ref, but its organization location is top-level.
        tap("conversation.overview")
        tap("conversation.section.info")
        shot("transcript-session-info")
        scrolledTo("overview.info.actions").tap()
        tap("overview.info.action.delete")
        let confirm = waitFor("overview.info.confirm.delete")
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.15)).tap()
        waitUntilGone(confirm)
        scrolledTo("overview.info.actions").tap()
        tap("overview.info.action.archive")

        waitFor("board.title")
        waitUntilGone(element("transcript"))
        shot("transcript-archived")
    }

    func testLiveConversationDoesNotOfferArchive() {
        openLongConversation()
        tap("conversation.overview")
        let info = waitFor("conversation.section.info")
        shot("transcript-session-menu")
        let project = waitFor("conversation.project")
        // iOS exposes a menu's plain Text as a disabled item.
        XCTAssertFalse(project.isEnabled)
        XCTAssertLessThanOrEqual(project.frame.maxY, info.frame.minY)
        info.tap()
        scrolledTo("overview.info.actions").tap()
        XCTAssertFalse(element("overview.info.action.archive").exists)
    }

    func testALinkedStoppedConversationDoesNotOfferArchive() {
        launch("-demo", "idle", "-session", "working")
        let guide = waitFor(app.links["receiver signing guide"])
        guide.tap()
        waitUntil("the linked conversation replaces the parent") {
            self.element("transcript").exists && !guide.exists
        }
        // The linked conversation is stopped, but it is a push inside the
        // selected session, so its Info must not offer Archive.
        tap("conversation.overview")
        tap("conversation.section.info")
        scrolledTo("overview.info.actions").tap()
        XCTAssertFalse(element("overview.info.action.archive").exists)
    }

    // MARK: Find

    func testTappingAFindMatchedCallFoldsItsOutputAndKeepsTheMatch() throws {
        openRoundingConversation("tools")
        let evidence = element("transcript.step.evidence")
        XCTAssertFalse(evidence.exists)
        tap("conversation.find")
        type("rounding.test.ts", into: "find.field")
        waitFor(evidence)
        let passage = waitFor("find.passage")
        let selected = passage.label
        shot("find-matched-call-open")
        visibleTranscriptAction("transcript.step").tap()
        waitUntilGone(evidence)
        XCTAssertEqual(waitFor(passage).label, selected)
        shot("find-matched-call-folded")
        tap("find.done")
        waitUntilGone(element("find.field"))
        XCTAssertTrue(element("transcript.step").exists)
        XCTAssertFalse(evidence.exists)

        // A matched call with another member below it: its passage stands on
        // the members' words' edge, and their rail runs on beside it.
        launch("-demo", "idle", "-session", "working", "-sheet", "settings")
        setTranscriptVerbosity("tools")
        waitFor("transcript.row.assistant")
        tap("conversation.find")
        // Find focuses its field; typing before the keyboard is up can drop
        // a key.
        waitForKeyboard()
        type("maxAttempts", into: "find.field")
        XCTAssertEqual(element("find.field").value as? String, "maxAttempts", "a key was dropped")
        let memberPassage = waitFor("find.passage")
        waitUntilStill(memberPassage, "the passage came to rest")
        // The matched call's row may stand above the Find bar: its edge counts
        // wherever it is.
        let calls = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call."))
            .allElementsBoundByIndex.filter(\.exists)
        let matched = try XCTUnwrap(
            calls.filter { $0.frame.maxY <= memberPassage.frame.minY + 1 }.max { $0.frame.minY < $1.frame.minY },
            "no call above the passage")
        let next = try XCTUnwrap(
            calls.filter { $0.frame.minY >= memberPassage.frame.maxY - 1 }.min { $0.frame.minY < $1.frame.minY },
            "no member below the passage")
        shot("find-passage-between-members")
        XCTAssertEqual(next.frame.minX, matched.frame.minX, accuracy: 0.5, "the call below is not a member")
        XCTAssertEqual(memberPassage.frame.minX, matched.frame.minX + Self.markColumn, accuracy: 0.5,
                       "the passage is off the members' words' edge")
        assertRailRunsDown(columnFrom: matched.frame.minX, beside: memberPassage.frame)
    }

    /// The calls on screen below `top`, top first, by identifier.
    private func calls(below top: CGFloat) -> [String] {
        onScreen(NSPredicate(format: "identifier BEGINSWITH 'transcript.call.'"))
            .filter { $0.frame.minY >= top }.map(\.identifier)
    }

    /// Taps the call with `identifier` and waits for it to open; when
    /// `folding`, taps it again and waits for it to fold.
    private func openCall(_ identifier: String, folding: Bool = false,
                          file: StaticString = #filePath, line: UInt = #line) throws {
        let step = element(identifier).buttons["transcript.step"].firstMatch
        visibleTranscriptAction(step, named: identifier, file: file, line: line)
        let folded = try XCTUnwrap(step.value as? String, file: file, line: line)
        step.tap()
        waitUntil("\(identifier) opened", file: file, line: line) { step.value as? String != folded }
        guard folding else { return }
        step.tap()
        waitUntil("\(identifier) folded", file: file, line: line) { step.value as? String == folded }
    }

    /// Find closes on the reply above a group of two calls. Both calls open,
    /// one of them after the person has read on and the match has gone.
    func testCallsBelowAFindMatchStillOpenOnceTheMatchGoes() throws {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("intent")
        tap("conversation.find")
        type("Receivers reject", into: "find.field")
        var found: XCUIElement?
        waitUntil("Find brought the group under the match on screen") {
            found = self.onScreen("transcript.actionGroup")
            return found != nil
        }
        let header = try XCTUnwrap(found)
        waitUntilStill(header, "Find came to rest")
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntilStill(header, "the group came to rest")
        let members = calls(below: header.frame.maxY)
        XCTAssertGreaterThanOrEqual(members.count, 2, "the group under the match is not on screen")
        try openCall(members[0], folding: true)

        drag(waitFor("transcript"), by: -120)
        waitUntilGone(element("find.passage"))
        shot("call-below-a-match-that-went")
        try openCall(members[1])
    }

    /// Find closes at the live end, which keeps no match, with a call above
    /// the last reply on screen. The call opens with nothing moved between.
    func testACallAboveAFindMatchStillOpensOnceFindCloses() throws {
        launch("-demo", "-session", "long", "-sheet", "settings")
        setTranscriptVerbosity("intent")
        tap("conversation.find")
        type("signature", into: "find.field")
        waitFor("find.passage")
        tap("find.done")
        waitUntilGone(element("find.field"))
        var found: String?
        waitUntil("a call is on screen") {
            found = self.calls(below: self.readableArea().minY).first
            return found != nil
        }
        let call = try XCTUnwrap(found)
        waitUntilStill(element(call), "the call came to rest")
        shot("call-above-a-match")
        try openCall(call)
    }

    /// The match moves past a call on screen as the word grows: from the last
    /// reply, under the call, to the only words above it that go on matching.
    /// The call opens once Find closes.
    func testACallOnScreenOpensAfterTheMatchMovesPastItWhileTyping() throws {
        openLongConversation()
        waitUntilGone(element("transcript.jumpToLatest"))
        let call = try XCTUnwrap(calls(below: readableArea().minY).last, "no call is on screen")
        let row = element(call)
        tap("conversation.find")
        waitForKeyboard()
        let field = waitFor("find.field")
        let passage = element("find.passage")
        for letter in "Committ" { field.typeText(String(letter)) }
        waitUntil("the match is under the call") { passage.exists && passage.frame.minY >= row.frame.maxY - 1 }
        shot("match-under-a-call")
        for letter in "ing" { field.typeText(String(letter)) }
        waitUntil("the match is above the call") { passage.exists && passage.frame.maxY <= row.frame.minY + 1 }
        shot("match-above-a-call")
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntilStill(row, "the call came to rest")
        shot("call-the-match-moved-past")
        try openCall(call)
    }

    /// Find matches a call and closes. Opened again, it keeps no match, and
    /// the words it then finds are in the reply under the call, which puts
    /// the call above the match. The call opens once Find closes.
    func testACallFindMatchedOpensAfterALaterMatchLandsUnderIt() throws {
        openLongConversation()
        waitUntilGone(element("transcript.jumpToLatest"))
        let call = try XCTUnwrap(calls(below: readableArea().minY).last, "no call is on screen")
        let row = element(call)
        let passage = element("find.passage")
        tap("conversation.find")
        // Only the last call's words have these.
        type("new branch", into: "find.field")
        waitUntil("the match is the call's") { passage.exists && row.exists && passage.frame.minY >= row.frame.maxY - 1 }
        shot("match-in-a-call")
        tap("find.done")
        waitUntilGone(element("find.field"))

        tap("conversation.find")
        waitUntilGone(passage)
        // Every beginning of these words is in the last reply, so no match
        // on the way is the call's.
        type("still open", into: "find.field")
        waitUntil("the match is under the call") { passage.exists && row.exists && passage.frame.minY >= row.frame.maxY - 1 }
        shot("later-match-under-the-call")
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntilStill(row, "the call came to rest")
        shot("call-a-later-match-landed-under")
        try openCall(call)
    }

    /// Next and Previous reach a match many screens from the reader, whose
    /// row the list has let go.
    func testFindReachesAMatchFarFromTheReaderEitherWay() {
        openLongConversation()
        let transcript = waitFor("transcript")
        tap("conversation.find")
        type("first deliveries", into: "find.field")
        let passage = element("find.passage")
        let controls = waitFor("find.field").frame.union(waitFor("find.done").frame)
        let inSight: @MainActor () -> Bool = {
            guard passage.exists else { return false }
            let keyboard = self.app.keyboards.firstMatch
            let bottom = keyboard.exists ? keyboard.frame.minY : transcript.frame.maxY
            return passage.frame.minY >= controls.maxY && passage.frame.maxY <= bottom
        }
        waitUntil("the match before the live end is in sight", inSight)
        // Which match Find is on; the passage itself does not say.
        let count = waitFor("find.count")
        let later = count.label
        tap("find.previous")
        waitUntil("the match before it is in sight") { count.label != later && inSight() }
        let earlier = count.label

        for _ in 0..<8 { transcript.swipeDown(velocity: .fast) }
        waitUntilGone(passage)
        shot("find-far-above-the-next-match")
        tap("find.next")
        waitUntil("the next match is in sight") { count.label == later && inSight() }
        waitUntilStill(passage, "the next match came to rest")
        XCTAssertTrue(inSight(), "the next match did not stay in sight")
        shot("find-next-from-far-above")

        for _ in 0..<8 { transcript.swipeUp(velocity: .fast) }
        waitUntilGone(passage)
        shot("find-far-below-the-previous-match")
        tap("find.previous")
        waitUntil("the previous match is in sight") { count.label == earlier && inSight() }
        waitUntilStill(passage, "the previous match came to rest")
        XCTAssertTrue(inSight(), "the previous match did not stay in sight")
        shot("find-previous-from-far-below")
    }

    /// The side of a mark's box at the default text size; the rail runs down
    /// its middle.
    private static let markSide: CGFloat = 14

    /// Pins that the rail joining a group's members is drawn down the middle
    /// of the mark column at every height of `frame`: on each sampled line
    /// across the column, the pixel that stands furthest from the page behind
    /// it (the line's median, since the hairline covers only a few pixels)
    /// differs from the page by about the hairline's contrast, lighter or
    /// darker, so the check holds in either appearance, and it stands at the
    /// mark box's middle.
    private func assertRailRunsDown(columnFrom minX: CGFloat, beside frame: CGRect,
                                    file: StaticString = #filePath, line: UInt = #line) {
        guard let image = XCUIScreen.main.screenshot().image.cgImage else { return XCTFail("no screenshot", file: file, line: line) }
        let scale = CGFloat(image.width) / app.frame.width
        let middle = minX + Self.markSide / 2
        for y in stride(from: frame.minY + 6, to: frame.maxY - 6, by: 8) {
            let across = CGRect(x: minX * scale, y: y * scale, width: Self.markColumn * scale, height: 1).integral
            guard let strip = image.cropping(to: across) else { return XCTFail("off screen", file: file, line: line) }
            let gray = grayscale(strip)
            let page = gray.isEmpty ? 0 : Int(gray.sorted()[gray.count / 2])
            let contrast = gray.map { abs(Int($0) - page) }
            guard let rail = contrast.indices.max(by: { contrast[$0] < contrast[$1] }) else {
                return XCTFail("empty strip", file: file, line: line)
            }
            XCTAssertGreaterThan(contrast[rail], 12, "no rail at y \(y)", file: file, line: line)
            let x = minX + CGFloat(rail) / scale
            XCTAssertEqual(x, middle, accuracy: 1.5, "the line that stands out at y \(y) is off the column's middle", file: file, line: line)
        }
    }

    /// A launch or a message Find stops on opens as its call, so the words
    /// it matched show: a launch's prompt, a message's reply, and words
    /// past what the message's row shows.
    func testFindShowsTheWordsALaunchOrAMessageMatched() {
        for level in ["intent", "chat"] {
            launch("-demo", "idle", "-session", "working", "-sheet", "settings")
            setTranscriptVerbosity(level)
            for (words, tool) in [("outbound request", "delegate"), ("background", "delegate_send"),
                                  ("window takes", "delegate_send")] {
                tap("conversation.find")
                // The capsule's transparent corner can expose the launch link below it.
                let field = waitFor("find.field")
                field.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
                field.typeText(words)
                // What matched shows.
                let shown = app.descendants(matching: .any)
                    .matching(NSPredicate(format: "label CONTAINS[c] %@", words)).firstMatch
                XCTAssertTrue(shown.waitForExistence(timeout: Self.patience), "\(words) at \(level)")
                // The call Find stops on is its step, open.
                let call = first("transcript.call.\(tool).")
                XCTAssertTrue(call.buttons["transcript.step"].waitForExistence(timeout: Self.patience),
                              "\(words) at \(level)")
                shot("find-\(tool)-\(level)-\(words.split(separator: " ").first ?? "")")
                // A tap folds or opens it like any step; it stays a step while
                // it matches.
                let step = call.buttons["transcript.step"]
                let before = step.value as? String
                visibleTranscriptAction(step, named: "transcript.step").tap()
                let toggled = NSPredicate { _, _ in step.exists && step.value as? String != before }
                XCTAssertEqual(XCTWaiter.wait(for: [expectation(for: toggled, evaluatedWith: nil)], timeout: Self.patience),
                               .completed, "\(words) at \(level) after a tap")
                tap("find.done")
                waitUntilGone(element("find.field"))
            }
            // Once Find lets go, the launch goes to its agent again.
            if level == "intent" {
                waitFor(first("transcript.go.agent.", in: recordedLinkRow("delegate")))
            }
        }
    }

    func testSearchResultsLandOnEachOccurrenceInOlderToolOutput() {
        openLongConversation()
        tap("conversation.find")
        type("replay-check", into: "find.field")
        tap("find.count")
        let search = app.searchFields.firstMatch
        XCTAssertTrue(search.waitForExistence(timeout: Self.patience))
        search.tap()
        let clear = search.buttons.firstMatch
        XCTAssertTrue(clear.exists)
        clear.tap()
        search.typeText("replay-checkpoint")
        let results = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "find.result."))
        let first = results.element(boundBy: 0)
        let second = results.element(boundBy: 1)
        XCTAssertTrue(second.waitForExistence(timeout: Self.patience))
        let expectedFirst = first.label
        let expectedSecond = second.label
        XCTAssertNotEqual(expectedFirst, expectedSecond)
        first.tap()
        let passage = waitFor("find.passage")
        XCTAssertEqual(passage.label, expectedFirst)
        tap("find.next")
        wait(for: [expectation(for: NSPredicate(format: "label == %@", expectedSecond), evaluatedWith: passage)],
             timeout: Self.patience)
        XCTAssertTrue(passage.isHittable)
        shot("whole-transcript-match")
    }

    /// Typed in one burst right after launch and a level change, while the
    /// first search is still settling, every key stays in Find's field.
    func testFindKeepsEveryKeyTypedRightAfterLaunchAndALevelChange() {
        launch("-demo", "idle", "-session", "working", "-sheet", "settings")
        setTranscriptVerbosity("tools")
        waitFor("transcript.row.assistant")
        tap("conversation.find")
        waitForKeyboard()
        let typed = "maxAttempts"
        type(typed, into: "find.field")
        XCTAssertEqual(element("find.field").value as? String, typed)
    }

    func testFindStepsThroughTheMatches() {
        openLongConversation()
        let draft = "Keep this draft"
        type(draft, into: "dock.field")
        waitForKeyboard()
        dismissTranscriptKeyboard()
        tap("conversation.find")
        type("budget", into: "find.field")
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertFalse(element("transcript.jumpToLatest").exists)
        let focusedMatch = waitFor("find.passage")
        let keyboard = waitFor(app.keyboards.firstMatch)
        waitUntil("the highlighted result is visible above the keyboard") {
            self.keyboardIsVisible(keyboard) && focusedMatch.isHittable
                && focusedMatch.frame.maxY <= keyboard.frame.minY
        }
        let count = waitFor("find.count")
        let first = count.label
        shot("transcript-find")

        tap("find.next")
        let moved = NSPredicate(format: "label != %@", first)
        wait(for: [expectation(for: moved, evaluatedWith: count)], timeout: Self.patience)
        shot("transcript-find-next")

        tap("find.done")
        waitUntilGone(element("find.field"))
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)
        // The match stays marked where it sits, under the same identifier.
        let kept = waitFor("find.passage")
        waitUntil("the passage stays in the viewport after closing Find") {
            kept.exists && kept.frame.intersects(self.readableArea())
        }
        shot("transcript-find-closed")
    }

    func testClosingFindRestoresTheCodeBlockAtTheMatchedPassage() throws {
        openLongConversation()
        tap("conversation.find")
        type("last_replay", into: "find.field")
        let passage = waitFor("find.passage")
        waitUntil("the code match is in view") { passage.isHittable }
        checkTimeAtPassage(passage)
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntil("the same passage stays in view") { passage.isHittable }
        let expand = visibleTranscriptAction("markdown.block.expand", searchEarlier: true)
        shot("find-restored-code-controls", wholeScreen: true)
        XCTAssertTrue(expand.isHittable)
        let viewportWidth = expand.frame.width
        // Only the first paragraph of the reply carries its clock. Keep
        // that paragraph on screen above the wide code while panning it.
        let code = restCodeAtTheMiddle()
        shot("code-pan")
        let paragraph = try XCTUnwrap(onScreen("transcript.row.assistant"))
        let clock = try XCTUnwrap(onScreen("transcript.timestamp"))
        let resting = clock.screenshot().pngRepresentation
        let margin = paragraph.frame.minX
        let before = code.frame
        // screenPoint uses the unrotated screen, while frames follow the app.
        let offset = CGVector(dx: min(before.width, viewportWidth) * 0.75, dy: 36)
        let point = CGPoint(x: before.minX + offset.dx, y: before.minY + offset.dy)
        XCTAssertTrue(readableArea().intersection(before).contains(point))
        pullLeft(from: point) {
            XCTAssertLessThan(code.frame.minX, before.minX)
            if before.width > viewportWidth {
                XCTAssertEqual(paragraph.frame.minX, margin, accuracy: 1)
                XCTAssertEqual(clock.screenshot().pngRepresentation, resting)
            } else {
                // Code that fits moves with the page instead of panning.
                XCTAssertLessThan(paragraph.frame.minX, margin)
                XCTAssertGreaterThan(self.clockContrast(clock), 40)
            }
        }
        XCTAssertEqual(paragraph.frame.minX, margin, accuracy: 1)
        if before.width > viewportWidth { XCTAssertLessThan(code.frame.minX, before.minX) }
        else { XCTAssertEqual(code.frame.minX, before.minX, accuracy: 1) }
    }

    /// Code wider than the page takes a sideways pull, and only that: a
    /// finger that lands on it and moves up scrolls the page.
    func testDraggingUpFromWideCodeScrollsThePage() {
        openLongConversation()
        tap("conversation.find")
        type("last_replay", into: "find.field")
        let passage = waitFor("find.passage")
        waitUntil("the code match is in view") { passage.isHittable }
        tap("find.done")
        waitUntilGone(element("find.field"))
        let viewportWidth = visibleTranscriptAction("markdown.block.expand", searchEarlier: true).frame.width
        let code = restCodeAtTheMiddle()
        let before = code.frame
        XCTAssertGreaterThan(before.width, viewportWidth)
        let point = CGPoint(x: before.minX + viewportWidth * 0.75, y: before.minY + 36)
        XCTAssertTrue(readableArea().intersection(before).contains(point))
        let start = windowCoordinate(x: point.x, y: point.y)
        start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: 0, dy: -80)),
                    withVelocity: .default, thenHoldForDuration: 0.15)
        waitUntilStill(code, "the page came to rest")
        XCTAssertLessThan(code.frame.minY, before.minY - 30)
    }

    /// Brings the first code block's top down to the middle of the page and
    /// returns its lines at rest: a finger that lands while the page still
    /// glides stops the page and never reaches the code's own sideways scroll.
    private func restCodeAtTheMiddle() -> XCUIElement {
        let transcript = waitFor("transcript")
        let code = element("markdown.codeLines", holding: waitFor(first("markdown.codeLines")).label)
        let middle = readableArea().midY
        for _ in 0..<4 {
            let dy = middle - code.frame.minY
            if dy <= 15 { break }
            drag(transcript, by: min(dy, transcript.frame.height * 0.35), velocity: .fast)
        }
        waitUntilStill(code, "the code came to rest")
        return code
    }

    func testFindRevealsALateParagraphMatchAtTheLargestTextSize() {
        launch("-demo", "-session", "long",
               "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        tap("conversation.find")
        let field = waitFor("find.field")
        typeOnTheKeys("exists", in: field)
        tap("find.count")
        waitFor(first("find.result.")).tap()
        let passage = waitFor("find.passage")
        let transcript = waitFor("transcript")
        let closeFind = waitFor("find.done")
        waitUntil("the match fits in the readable transcript") {
            let frame = passage.frame
            let findControls = field.frame.union(closeFind.frame)
            return passage.isHittable && frame.minY >= findControls.maxY && frame.maxY <= transcript.frame.maxY
        }
        shot("find-paragraph-largest-text", wholeScreen: true)
        closeFind.tap()
        waitUntilGone(field)
        let editor = waitFor("dock.field")
        // The match is marked in its paragraph's last lines, so the end of
        // the paragraph is what has to show.
        waitUntil("the exact match remains in view after closing Find") {
            let end = passage.frame.maxY
            let header = self.element("conversation.heading")
            return header.exists && end > max(header.frame.maxY, transcript.frame.minY) && end <= editor.frame.minY
        }
        shot("find-paragraph-largest-text-closed", wholeScreen: true)
    }

    /// A paragraph Find cuts up to show its match is whole again once Find
    /// closes: the match is marked in it, and nothing is repeated under it.
    func testClosingFindMarksTheMatchInsideALongParagraph() {
        let word = "reconciliation"
        let passage = findReplyPassage(word)
        let excerpt = passage.frame.height
        tap("find.done")
        waitUntilGone(element("find.field"))
        let holding = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", word))
        waitUntil("the whole paragraph holds the match, and nothing else does") {
            holding.count == 1 && passage.exists && passage.frame.height > excerpt * 2
        }
        waitUntilStill(passage, "the paragraph came to rest")
        shot("find-long-paragraph-closed", wholeScreen: true)
    }

    /// A message that shows whole while Find is open, and no longer does once
    /// the composer is back, still shows its last line's match,
    /// and shows it again after the phone is turned and turned back.
    func testClosingFindKeepsAMatchInViewWhenItsMessageNoLongerFits() {
        openLongConversation()
        let heading = waitFor("conversation.heading")
        let editor = waitFor("dock.field")
        let transcript = waitFor("transcript")
        let room = editor.frame.minY - heading.frame.maxY
        tap("conversation.find")
        let field = waitFor("find.field")
        let closeFind = waitFor("find.done")
        waitUntilStill(closeFind, "Find's bar is at rest")
        let roomInFind = transcript.frame.maxY - field.frame.union(closeFind.frame).maxY
        XCTAssertGreaterThan(roomInFind, room)
        closeFind.tap()
        waitUntilGone(field)

        // The message's height falls between the two, nearer the smaller:
        // the transcript's frame runs on under the home indicator. A message's
        // line is 1.38 times its letters, and its bubble adds 20 points.
        let line = UIFont.preferredFont(forTextStyle: .body).pointSize * 1.38
        let height = room + (roomInFind - room) / 3
        let count = Int(((height - 20) / line).rounded())
        let needle = "Record the verification marker"
        let lines = (1..<count).map { "Stage \($0)" } + [needle]
        type(lines.joined(separator: "\n"), into: "dock.field")
        sendOnceTheKeyboardIsUp()
        waitFor(element("transcript.row.user", holding: needle))
        // The answer ends first, so the dock is as tall as it was measured.
        waitFor("dock.stop")
        waitUntilGone(element("dock.stop"))

        tap("conversation.find")
        type("marker", into: "find.field")
        // Choosing from the results puts the keyboard away with Find open.
        tap("find.count")
        waitFor(first("find.result.")).tap()
        let passage = waitFor("find.passage")
        waitUntil("the whole message shows with Find open, taller than the room without it") {
            let frame = passage.frame
            return frame.height > room && frame.minY >= field.frame.union(closeFind.frame).maxY
                && frame.maxY <= transcript.frame.maxY
        }
        shot("find-message-fits", wholeScreen: true)
        closeFind.tap()
        waitUntilGone(field)
        let matchIsInView: @MainActor () -> Bool = {
            // The match is marked on the message's last line, so the end of
            // the message is what has to show.
            guard heading.exists, editor.exists, passage.exists else { return false }
            let end = passage.frame.maxY
            return end > heading.frame.maxY + line && end <= editor.frame.minY
        }
        waitUntil("the match is between the heading and the composer after closing Find", matchIsInView)
        shot("find-message-closed", wholeScreen: true)

        // A new width discards the message's measured height, so the message
        // is measured again with Find closed.
        addTeardownBlock { @MainActor in XCUIDevice.shared.orientation = .portrait }
        rotate(to: .landscapeLeft)
        rotate(to: .portrait)
        waitUntil("the match is between the heading and the composer after turning and turning back", matchIsInView)
        shot("find-message-turned-back", wholeScreen: true)
    }

    /// Find closes on a match in the last reply. A step the reader then opens
    /// stays where they tapped it. Once they have folded it again, the
    /// conversation ends where it ended before Find opened.
    func testAStepOpenedAndFoldedAfterFindClosesLeavesNoSpaceAtTheEnd() throws {
        openLongConversation()
        let editor = waitFor("dock.field")
        let last = waitFor(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "still open")).firstMatch)
        waitUntilGone(element("transcript.jumpToLatest"))
        waitUntilStill(last, "the conversation opened at its live end")
        let spaceAtTheEnd = editor.frame.minY - last.frame.maxY
        shot("after-find-1-live-end", wholeScreen: true)

        tap("conversation.find")
        type("still open", into: "find.field")
        waitFor("find.passage")
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntilStill(last, "the match came to rest after Find closed")
        shot("after-find-2-closed", wholeScreen: true)

        let call = try XCTUnwrap(calls(below: readableArea().minY).last, "no step is on screen")
        let step = element(call).buttons["transcript.step"].firstMatch
        let folded = try XCTUnwrap(step.value as? String)
        let top = step.frame.minY
        step.tap()
        waitUntil("the step opened") { step.value as? String != folded }
        waitUntilStill(step, "the opened step came to rest")
        shot("after-find-3-opened", wholeScreen: true)
        XCTAssertEqual(step.frame.minY, top, accuracy: 1, "the opened step is not where it was tapped")

        step.tap()
        waitUntil("the step folded") { step.value as? String == folded }
        waitUntilStill(step, "the folded step came to rest")
        shot("after-find-4-folded", wholeScreen: true)
        XCTAssertEqual(step.frame.minY, top, accuracy: 1, "the folded step is not back where it was")
        XCTAssertLessThanOrEqual(editor.frame.minY - last.frame.maxY, spaceAtTheEnd + 1, "space follows the last reply")
    }

    func testFindRevealsALateMatchInAMultilineSentMessage() {
        openLongConversation()
        let needle = "Record the verification marker"
        let lines = (1...16).map { "Check replay stage \($0)" } + [needle]
        type(lines.joined(separator: "\n"), into: "dock.field")
        sendOnceTheKeyboardIsUp()
        waitFor(element("transcript.row.user", holding: needle))
        dismissTranscriptKeyboard()
        tap("conversation.find")
        let field = waitFor("find.field")
        let keyboard = waitFor(app.keyboards.firstMatch)
        typeOnTheKeys("marker", in: field)
        shot("multiline-find-arrival", wholeScreen: true)
        let passage = waitFor("find.passage")
        let controls = field.frame.union(waitFor("find.done").frame)
        waitUntil("the late match is visible above the keyboard") {
            let frame = passage.frame
            return passage.isHittable && frame.minY >= controls.maxY
                && frame.maxY <= keyboard.frame.minY && !frame.intersects(controls)
        }
        tap("find.done")
        waitFor("dock.field")
        waitUntil("the sent message match stays in view") { passage.isHittable }
    }

    func testPullingAtALaterReplyParagraphDuringFind() {
        checkTimeAtPassage(findReplyPassage("reconciliation"))
    }

    /// A match in sight in a code block is marked there: the block is the
    /// passage and carries the time, and nothing is repeated under it.
    func testPullingAtACodeBlockWithItsMatchInSightDuringFind() {
        let query = "bulk_replay_cap"
        let passage = findReplyPassage(query)
        let code = waitFor(element("markdown.codeLines", holding: query))
        let clocks = app.descendants(matching: .any).matching(identifier: "transcript.timestamp")
        let holding = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", query))
        waitUntil("the block is the passage, and nothing else has the match") {
            holding.count == 1 && passage.exists && passage.frame.insetBy(dx: -1, dy: -1).contains(code.frame)
        }
        waitUntilStill(passage, "Find came to rest")
        shot("find-code-match-in-sight", wholeScreen: true)
        checkTimeAtPassage(passage)
        tap("find.done")
        waitUntilGone(element("find.field"))
        XCTAssertTrue(code.exists)
        XCTAssertFalse(clocks.allElementsBoundByIndex.contains { abs($0.frame.minY - passage.frame.minY) < 12 })
    }

    /// A code block cut to its first lines stays in one piece around a match
    /// past them, with the match's line under it. Showing the whole block
    /// moves the mark into it, and the block stays open.
    func testFindKeepsALongCodeBlockWholeWithTheLineItCutsOffUnderIt() {
        let query = "last_replay"
        let passage = findReplyPassage(query)
        waitUntilStill(passage, "Find came to rest")
        shot("find-code-line-under-its-block", wholeScreen: true)
        let expand = element("markdown.block.expand")
        XCTAssertTrue(expand.exists, "the block is not in one piece")
        XCTAssertLessThanOrEqual(expand.frame.maxY, passage.frame.minY + 1)

        let line = passage.frame.height
        visibleTranscriptAction("markdown.block.expand", searchEarlier: true).tap()
        let holding = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", query))
        waitUntil("the open block is the passage, with nothing under it") {
            holding.count == 1 && passage.exists && passage.frame.height > line * 4
        }
        waitUntilStill(passage, "the open block came to rest")
        shot("find-code-match-in-its-open-block", wholeScreen: true)
    }

    /// A code block the reader opened in full stays open as Find steps from
    /// one match in it to the next, and after Find closes.
    func testACodeBlockOpenedInFullStaysOpenAsFindStepsThroughIt() {
        let query = "busy.replays"
        openLongConversation()
        tap("conversation.find")
        type(query, into: "find.field")
        // Where typing leaves Find depends on the page, so start at the first match.
        tap("find.count")
        waitFor(first("find.result.")).tap()
        waitFor("find.passage")
        let code = waitFor(element("markdown.codeLines", holding: query))
        waitUntilStill(code, "Find came to rest")
        let cut = code.frame.height
        visibleTranscriptAction("markdown.block.expand").tap()
        waitUntil("the block opened") { code.frame.height > cut * 1.3 }
        waitUntilStill(code, "the open block came to rest")
        let open = code.frame.height

        let count = waitFor("find.count")
        let onFirst = count.label
        tap("find.next")
        waitUntil("Find is on the next match") { count.label != onFirst }
        waitUntilStill(code, "the next match came to rest")
        XCTAssertEqual(code.frame.height, open, accuracy: 1, "stepping to the next match folded the block")
        shot("find-next-match-in-an-open-code-block", wholeScreen: true)

        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntilStill(code, "the block came to rest after Find closed")
        XCTAssertEqual(code.frame.height, open, accuracy: 1, "closing Find folded the block")
    }

    private func findReplyPassage(_ query: String) -> XCUIElement {
        openLongConversation()
        tap("conversation.find")
        type(query, into: "find.field")
        let passage = waitFor("find.passage")
        waitUntil("the late reply match is visible") { passage.isHittable }
        return passage
    }

    func testFindKeepsTheContinuationOfALongSentMessage() {
        openLongConversation()
        let lines = (1...14).map { "Check replay stage \($0) against the delivery log." }
        let continuation = "Read the delivery summary before retrying."
        let message = (lines.prefix(9) + ["Record the checkpoint", continuation] + lines.suffix(5)).joined(separator: "\n")
        type(message, into: "dock.field")
        sendOnceTheKeyboardIsUp()
        waitFor(element("transcript.row.user", holding: continuation))
        dismissTranscriptKeyboard()
        tap("conversation.find")
        let field = waitFor("find.field")
        typeOnTheKeys("checkpoint", in: field)
        let passage = waitFor("find.passage")
        let transcript = waitFor("transcript")
        let following = transcript.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", continuation)).firstMatch
        waitUntil("the sent continuation follows the selected passage") {
            following.exists && following.frame.minY >= passage.frame.maxY - 1
        }
        checkTimeAtPassage(passage, following: following)
    }

    private func checkTimeAtPassage(_ passage: XCUIElement, following: XCUIElement? = nil) {
        let start = passage.frame
        let tail = following?.frame.minX
        let clocks = app.descendants(matching: .any).matching(identifier: "transcript.timestamp")
        let point = CGPoint(x: start.minX + start.width * 0.85, y: start.midY)
        pullLeft(from: point) { [self] in
            let held = passage.frame
            XCTAssertLessThan(held.minX, start.minX - 40)
            if let tail, let following {
                XCTAssertEqual(tail - following.frame.minX, start.minX - held.minX, accuracy: 1)
            }
            // Find can finish centering the passage during the pull.
            let shown = clocks.allElementsBoundByIndex.filter { abs($0.frame.minY - held.minY) < 12 }
            XCTAssertEqual(shown.count, 1)
            if let clock = shown.first { XCTAssertGreaterThan(clockContrast(clock), 40) }
        }
        XCTAssertEqual(passage.frame.minX, start.minX, accuracy: 1)
    }

    // MARK: A failed turn

    /// Chat shows the failed turn's card in the transcript, as every level
    /// does, and Retry is on the card. The dock offers no second Retry. Find
    /// hides Retry with the composer, and closing Find brings it back.
    func testChatOffersRetryOnTheCardInTheTranscript() {
        launch("-demo", "-session", "failed", "-sheet", "settings")
        setTranscriptVerbosity("chat")
        let transcript = waitFor("transcript")
        let card = waitFor(transcript.descendants(matching: .any).matching(identifier: "transcript.row.failure").firstMatch)
        let retry = waitFor(card.descendants(matching: .any).matching(identifier: "transcript.retry").firstMatch)
        XCTAssertTrue(retry.isEnabled)
        let dock = waitFor("conversation.dock.bar")
        XCTAssertFalse(dock.descendants(matching: .any).matching(identifier: "transcript.retry").firstMatch.exists,
                       "the dock offers a second Retry")
        assertOneEnabledRetry()
        shot("transcript-chat-failed", wholeScreen: true)

        // At Chat, Find hides Retry with the composer; the card stays.
        tap("conversation.find")
        waitFor("find.field")
        waitUntilGone(element("transcript.retry"))
        XCTAssertTrue(element("transcript.row.failure").exists, "Find took the failed turn's card away")
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitFor("transcript.retry")
        assertOneEnabledRetry()

        retry.tap()
        waitUntilGone(retry)
        waitFor("transcript.approval")
    }

    private func setTranscriptVerbosity(_ preset: String) {
        tap("settings.verbosity")
        let option = scrolledTo("settings.verbosity.\(preset)")
        option.tap()
        waitUntil("the transcript preference is selected") { option.isSelected }
        tapBack(inSheet: "sheet.settings")
        tap("sheet.settings.done")
    }

    /// Taps Back in the sheet with `identifier`. The conversation under a
    /// sheet keeps a Back button of its own, and it comes first in the tree,
    /// so `tap("BackButton")` aims at the covered one.
    private func tapBack(inSheet identifier: String) {
        waitFor(waitFor(identifier).buttons["BackButton"].firstMatch).tap()
    }

    /// A failure Retry can act on has one Retry on screen, enabled.
    private func assertOneEnabledRetry(file: StaticString = #filePath, line: UInt = #line) {
        let retries = app.descendants(matching: .any).matching(identifier: "transcript.retry")
        XCTAssertEqual(retries.count, 1, "Retry is not offered exactly once", file: file, line: line)
        XCTAssertEqual(retries.matching(NSPredicate(format: "isEnabled == true")).count, 1,
                       "the one Retry is not enabled", file: file, line: line)
    }

    /// At Intent the failed turn's card keeps its one Retry, with Find open
    /// too, and Retry takes the turn up again.
    func testAFailedTurnEndsInACardThatRetries() {
        launch("-demo", "-session", "failed")
        waitFor("transcript")
        let retry = waitFor("transcript.retry")
        XCTAssertTrue(retry.isEnabled)
        assertOneEnabledRetry()
        shot("transcript-failed")

        // Above Chat the card keeps its Retry while Find is open.
        tap("conversation.find")
        waitFor("find.field")
        assertOneEnabledRetry()
        tap("find.done")
        waitUntilGone(element("find.field"))

        retry.tap()
        // The agent takes the turn up again, and there is nothing left to
        // retry.
        waitUntilGone(retry)
    }

    /// The failed session failed twice. The latest failure, which Retry can
    /// still act on, is a card on the replies' edge with Retry on it. The
    /// older one is a row: the failed mark in the column ahead of its words,
    /// nothing to retry, and its details open in place.
    func testARetryableFailedTurnIsACardAndAnOlderOneIsARow() throws {
        launch("-demo", "-session", "failed")
        let card = waitFor("transcript.row.failure")
        let retry = waitFor(card.descendants(matching: .any).matching(identifier: "transcript.retry").firstMatch)
        XCTAssertTrue(retry.isEnabled)
        XCTAssertGreaterThan(card.frame.height, Self.rowSlot * 2, "the retryable failure is not a card")
        // A reply's own frame reaches past its words, so the replies' edge is
        // taken from the count line above the card, whose mark column starts
        // on it.
        let countLine = try XCTUnwrap(onScreen("transcript.actionGroup"), "no count line is on screen above the card")
        let edge = countLine.frame.minX
        XCTAssertEqual(card.frame.minX, edge, accuracy: 0.5, "the card is not on the replies' edge")
        XCTAssertEqual(
            app.descendants(matching: .any).matching(identifier: "transcript.row.failure").count, 1,
            "more than one failure is a card")
        shot("failed-turn-card")

        let row = scrollBack(to: "transcript.row.failedTurn")
        shot("failed-turn-row")
        XCTAssertEqual(row.frame.height, Self.rowSlot, accuracy: 0.5, "the older failure is not one row")
        XCTAssertFalse(row.descendants(matching: .any)["transcript.retry"].exists, "the older failure offers Retry")
        let failed = row.descendants(matching: .any)["transcript.mark.failed"]
        XCTAssertTrue(failed.exists, "the older failure has no failed mark")
        XCTAssertTrue(mark(failed.frame, isOn: row.frame), "the failed mark is not in the row's mark column")
        XCTAssertEqual(row.frame.minX, edge, accuracy: 0.5, "the row's mark column does not start at the replies' edge")

        row.buttons.firstMatch.tap()
        let opened = waitFor(row.descendants(matching: .any)["transcript.opened"].firstMatch)
        XCTAssertGreaterThan(opened.frame.minY, row.buttons.firstMatch.frame.minY, "the details are not under the row")
        XCTAssertFalse(row.descendants(matching: .any)["transcript.retry"].exists, "the opened older failure offers Retry")
    }

    /// At the live end the floating triage button rests under the failed
    /// turn's card, close to it, and never on it. Beside a rail the button is
    /// in the rail, and the card ends as low as any other last block. The text
    /// is large so the conversation is taller than the screen and its end
    /// meets the dock.
    func testTheTriageButtonRestsUnderTheFailedTurnsCard() {
        launch("-demo", "-session", "failed",
               "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.accessibilityLarge.rawValue)
        let card = waitFor("transcript.row.failure")
        let triage = waitFor("conversation.needsYou")
        let composer = waitFor("dock.composer")
        waitUntil("the card rests close above what is under it, clear of the triage button") {
            let end = card.frame
            let button = triage.frame
            let overTheColumn = button.minX < end.maxX && button.maxX > end.minX
            let room = (overTheColumn ? button : composer.frame).minY - end.maxY
            return room >= 0 && room < Self.rowSlot
        }
        XCTAssertFalse(element("transcript.jumpToLatest").exists, "the conversation is not at its live end")
        shot("failed-turn-card-over-triage", wholeScreen: true)
    }

    /// Only the failed turn's card lifts the end: under a reply the
    /// transcript ends close above the composer, whatever floats there.
    func testAReplyAtTheEndRestsCloseAboveTheComposer() {
        openLongConversation()
        waitFor("conversation.needsYou")
        let composer = waitFor("dock.composer")
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.row."))
        waitUntil("the last row rests close above the composer") {
            guard let end = rows.allElementsBoundByIndex.map(\.frame.maxY).max() else { return false }
            let room = composer.frame.minY - end
            return room >= 0 && room < Self.rowSlot
        }
    }

    // MARK: A delegate's transcript

    func testManagerSendersOpenTheirOwnConversations() {
        launch("-demo", "manager-messages", "-session", "local:worker")
        let dock = waitFor("dock.waiting")
        let queued = waitFor(dock.buttons["message.manager.studio:release"])
        let pending = waitFor(element("transcript.pending").buttons["message.manager.local:review"])
        let recorded = visibleTranscriptAction(element("transcript").buttons["message.manager.studio:release"],
                                               named: "message.manager.studio:release", searchEarlier: true)
        shot("manager-messages", wholeScreen: true)

        for (sender, target) in [(queued, "task:2"), (pending, "task:1"), (recorded, "task:2")] {
            XCTAssertGreaterThanOrEqual(sender.frame.height.rounded(), 44)
            sender.tap()
            waitFor(app.links[target])
            XCTAssertFalse(first("message.manager.").exists)
            tap("BackButton")
            waitFor(queued)
        }
    }

    func testAuthoredMarkdownLinksOpenTheTaskAndConversation() {
        launch("-demo", "idle", "-session", "working")
        let task = waitFor(app.links["task:4"])
        let session = waitFor(app.links.matching(NSPredicate(format: "identifier BEGINSWITH %@", "session:")).firstMatch)
        let conversation = String(session.identifier.dropFirst("session:".count))
        shot("markdown-work-links")

        task.tap()
        waitFor("overview.task.detail")
        XCTAssertFalse(element("overview.task.removed").exists)
        tapBack(inSheet: "sheet.overview")
        let linked = waitFor("overview.task.linked.4")
        XCTAssertTrue(linked.isHittable)
        tap("sheet.overview.done")

        session.tap()
        waitUntil("the linked transcript replaces the parent") {
            self.element("transcript").exists && !task.exists
        }
        let reply = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier == %@ AND label != ''", "transcript.row.assistant")).firstMatch
        let passage = waitFor(reply).label
        tap("BackButton")
        waitFor(task)

        launch("-demo", "idle", "-session", conversation)
        waitFor(app.descendants(matching: .any).matching(
            NSPredicate(format: "identifier == %@ AND label == %@", "transcript.row.assistant", passage)).firstMatch)
    }

    func testInlineAgentReturnsToTheDraftAndPassage() {
        launch("-demo", "-session", "working")
        let draft = "Return to the retry survey"
        type(draft, into: "dock.field")
        let agent = waitFor(first("transcript.go.agent.", in: recordedLinkRow("delegate")))
        let identifier = agent.identifier
        visibleTranscriptAction(identifier).tap()
        waitUntil("the child transcript has replaced the parent") {
            let field = self.element("dock.field")
            return self.element("transcript").exists && !self.element(identifier).exists
                && (!field.exists || field.value as? String != draft)
        }
        let reply = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier == %@ AND label != ''", "transcript.row.assistant")).firstMatch
        let childPassage = waitFor(reply).label
        tap("BackButton")
        waitUntil("the same delegate is visible in the parent") { self.onScreen(identifier) != nil }
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)

        let ref = String(identifier.dropFirst("transcript.go.agent.".count))
        launch("-demo", "-session", ref)
        let samePassage = app.descendants(matching: .any).matching(
            NSPredicate(format: "identifier == %@ AND label == %@", "transcript.row.assistant", childPassage)).firstMatch
        waitFor(samePassage)
    }

    func testADelegateKeepsItsDraftSeparateFromTheParent() {
        launch("-demo", "-session", "working")
        let parentDraft = "Keep checking the race detector"
        type(parentDraft, into: "dock.field")
        tap("conversation.overview")
        tap("conversation.section.agents")
        tap("overview.agent")
        let sheet = element("sheet.overview")
        waitFor(first("transcript.row.", in: sheet))
        let childField = sheet.descendants(matching: .any).matching(identifier: "dock.field").firstMatch
        let draft = "Inspect the child scope"
        waitFor(childField).tap()
        childField.typeText(draft)
        tapBack(inSheet: "sheet.overview")
        tap("overview.agent")
        waitUntil("the child's draft is restored") { childField.value as? String == draft }
        shot("transcript-delegate")
        tapBack(inSheet: "sheet.overview")
        waitFor("overview.agent")
        tap("sheet.overview.done")
        waitUntilGone(sheet)
        XCTAssertEqual(waitFor("dock.field").value as? String, parentDraft)
    }

    // MARK: The heading

    func testTheCompactTitleAndComposerStayPutWhenScrollingReverses() {
        launch("-demo", "-session", "long")
        let transcript = waitFor("transcript")
        let heading = waitFor("conversation.heading")
        let title = waitFor("conversation.title")
        let frame = heading.frame
        let composerTop = waitFor("dock.field").frame.minY
        func checkChrome() {
            XCTAssertLessThanOrEqual(heading.frame.height, 44)
            XCTAssertLessThanOrEqual(title.frame.height, 24)
            XCTAssertEqual(heading.frame, frame)
            XCTAssertEqual(waitFor("dock.field").frame.minY, composerTop, accuracy: 1)
        }
        checkChrome()
        shot("heading-top")

        // A compact stroke down at the latest message ends inside the live
        // end's margin. The coast carries the person into history.
        XCTAssertFalse(element("transcript.jumpToLatest").exists, "opened away from the live end")
        flickBack(transcript, by: 23)
        shot("heading-after-flick")
        let jumpToLatest = waitFor("transcript.jumpToLatest")
        checkChrome()
        shot("heading-flick")

        jumpToLatest.tap()
        waitUntilGone(jumpToLatest)
        checkChrome()

        drag(transcript, by: 260)
        checkChrome()
        shot("heading-reading")

        // Reverse while still away from the latest message.
        drag(transcript, by: 260)
        waitFor("transcript.jumpToLatest")
        drag(transcript, by: -120)
        XCTAssertTrue(element("transcript.jumpToLatest").exists,
                      "the short reverse reached the latest message")
        checkChrome()
        shot("heading-return")

        // Continuing toward the latest messages keeps the heading in view.
        for _ in 0..<5 where element("transcript.jumpToLatest").exists {
            drag(transcript, by: -260)
        }
        waitUntilGone(element("transcript.jumpToLatest"))
        checkChrome()
    }

    /// A short scroll back moves the page by as much as the finger moved.
    func testAShortScrollBackFromTheLiveEndMovesThePageWithTheFinger() {
        openLongConversation()
        XCTAssertGreaterThan(waitFor("conversation.heading").frame.height, 0,
                             "the heading is not shown in the opening frame")
        let label = readingRow().label
        let row = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@ AND label == %@", "transcript.row.", label)).firstMatch
        let before = row.frame.minY
        shot("short-scroll-before")

        let distance: CGFloat = 45
        drag(element("transcript"), by: distance)
        waitUntilStill(row, "the page settles after the drag")
        shot("short-scroll-after")
        // The list starts to move a few points after the finger does.
        XCTAssertEqual(row.frame.minY - before, distance, accuracy: 12, "the page did not keep the reader's place")
        let settled = row.frame.minY
        waitUntilStill(row, "the page stays still")
        XCTAssertEqual(row.frame.minY, settled, accuracy: 0.5, "the page moved after it settled")
    }

    /// A page up at the first message has nowhere to go, so the heading
    /// stays. The conversation fits on one screen: both messages are in
    /// view, and a page up changes nothing.
    func testAPageUpAtTheFirstMessageLeavesTheHeadingInPlace() {
        launch("-demo", "-session", "ended")
        let transcript = waitFor("transcript")
        let area = readableArea()
        for identifier in ["transcript.row.user", "transcript.row.assistant"] {
            let row = waitFor(identifier)
            XCTAssertFalse(row.frame.isEmpty, "\(identifier) has no frame")
            XCTAssertTrue(area.contains(CGPoint(x: row.frame.midX, y: row.frame.midY)),
                          "\(identifier) is not on screen")
        }
        let heading = waitFor("conversation.heading")
        XCTAssertGreaterThan(heading.frame.height, 0, "the heading is not shown in the opening frame")
        shot("heading-ends-top")

        app.typeKey(XCUIKeyboardKey.upArrow.rawValue, modifierFlags: [.option, .shift])
        waitUntilStill(transcript, "the transcript settles after a page up at the top")
        XCTAssertTrue(heading.exists && heading.frame.height > 0,
                      "a page up at the first message put the heading away")
        shot("heading-ends-page-up")
    }

    func testTheInlineTitleStaysInPlaceForFindAndReadingBack() {
        openLongConversation()
        let heading = waitFor("conversation.heading")
        let frame = heading.frame
        let overview = waitFor("conversation.overview").frame
        let barName = inlineTitle(reading: waitFor("conversation.title").label)
        waitFor(barName)

        tap("conversation.find")
        waitFor("find.field")
        waitFor(barName)
        XCTAssertEqual(heading.frame, frame)
        XCTAssertFalse(element("conversation.find").exists)
        XCTAssertFalse(element("conversation.overview").exists)
        shot("heading-find")
        windowCoordinate(x: overview.midX, y: overview.midY).tap()
        XCTAssertFalse(element("conversation.overview.details").exists)

        tap("find.done")
        waitFor(heading)
        waitFor("conversation.find")
        waitFor("conversation.overview")
        XCTAssertEqual(heading.frame, frame)

        drag(element("transcript"), by: 260)
        waitFor(barName)
        XCTAssertEqual(heading.frame, frame)
        shot("heading-history")
    }

    /// Drags the transcript `dy` points vertically and holds before lifting,
    /// so the list stops where the finger does rather than coasting. Slow
    /// unless told otherwise, so the list follows the finger. A slow drag
    /// that starts on a message can open its touch-and-hold menu, so the
    /// finger stays in the right margin, which has none.
    private func drag(_ transcript: XCUIElement, by dy: CGFloat, velocity: XCUIGestureVelocity = .slow) {
        let start = transcript.coordinate(withNormalizedOffset: CGVector(dx: 1, dy: 0.4))
            .withOffset(CGVector(dx: -8, dy: 0))
        start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: 0, dy: dy)),
                   withVelocity: velocity, thenHoldForDuration: 0.15)
    }

    /// Flicks the transcript `dy` points vertically at speed, lifting the
    /// finger without a hold so the list coasts on.
    private func flickBack(_ transcript: XCUIElement, by dy: CGFloat) {
        let start = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.4))
        start.press(forDuration: 0.04, thenDragTo: start.withOffset(CGVector(dx: 0, dy: dy)),
                   withVelocity: XCUIGestureVelocity(1500), thenHoldForDuration: 0)
    }

    func testFindsJumpsDoNotPutTheSessionHeadingAway() {
        openLongConversation()
        waitFor("conversation.heading")
        tap("conversation.find")
        type("budget", into: "find.field")
        let count = waitFor("find.count")
        let first = count.label
        waitFor("find.passage")

        tap("find.next")
        waitUntil("the search moves to another match") { count.label != first }
        tap("find.done")
        let heading = waitFor("conversation.heading")
        XCTAssertGreaterThan(heading.frame.height, 0, "a search jump put the heading away")
    }

    func testFindAtTheEndKeepsTheTitleInPlace() {
        openLongConversation()
        let transcript = waitFor("transcript")
        let heading = waitFor("conversation.heading")
        let frame = heading.frame
        drag(transcript, by: 260)
        let jumpToLatest = waitFor("transcript.jumpToLatest")
        XCTAssertEqual(heading.frame, frame)

        // "still open" closes the last message, and nothing earlier has it.
        tap("conversation.find")
        type("still open", into: "find.field")
        let passage = waitFor("find.passage")
        waitUntilStill(passage, "the search settles on the last message")
        shot("find-end-heading")
        // The search really moved the transcript: closing it leaves the end
        // in view, with no way back to the latest message.
        tap("find.done")
        waitUntilGone(element("find.field"))
        waitUntilGone(jumpToLatest)
        XCTAssertEqual(heading.frame, frame)
    }

    // MARK: A saved copy

    /// Opens the first conversation under Recent and returns its Board row's
    /// identifier, so the same one can be opened again.
    private func openFirstRecentConversation() -> String {
        let recent = waitFor("board.section.recent")
        let row = first("board.row.", in: recent)
        for _ in 0..<6 where !(row.waitForExistence(timeout: 2) && row.isHittable) {
            app.swipeUp()
        }
        waitFor(row)
        let identifier = row.identifier
        row.tap()
        waitFor("transcript")
        return identifier
    }

    func testAReopenedConversationWithTheHubConnectedHasNoSavedCopyNotice() {
        launch("-demo")
        let row = openFirstRecentConversation()
        backToTheBoard()
        tap(row)
        waitFor("transcript")
        shot("saved-copy-hub-connected")
        XCTAssertFalse(element("transcript.saved").exists)
    }

    func testAReopenedConversationWithTheHubGoneSaysItIsSaved() {
        launch("-reach", "lost")
        let row = openFirstRecentConversation()
        // The hub drops the connection as the conversation is left, and
        // nothing answers after that.
        backToTheBoard()
        let cue = waitFor("connection.line")
        let boardRow = waitFor(row)
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: row).count, 1)
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "connection.line").count, 1)
        XCTAssertFalse(cue.frame.intersects(boardRow.frame))
        XCTAssertTrue(boardRow.isHittable)
        tap(row)
        waitFor("transcript")
        waitFor("transcript.saved")
        waitFor("connection.line")
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "connection.line").count, 1)
        shot("saved-copy-hub-gone")
    }
}

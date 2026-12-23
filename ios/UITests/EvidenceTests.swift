import XCTest

/// The evidence of a tool call and a job's live log, on the demo hub.
/// `-push evidence:<tool>` opens the first call of that tool in the open
/// session; `evidence:failed` the first that failed.
final class EvidenceTests: EvenerUITestCase {
    func testBrowseWorkspaceFindFileAndReturnToDraft() {
        launch("-demo", "idle", "-session", "working")
        let draft = "Compare the current retry budget."
        let field = waitFor("dock.field")
        field.tap()
        waitFor(app.keyboards.firstMatch)
        field.typeText(draft)
        waitUntil("\(field) has the typed text") { field.value as? String == draft }
        tap("conversation.overview")
        tap("conversation.overview.details")
        waitFor("sheet.overview.done")
        tap("overview.directory.files")
        tap("files.folder.docs")
        let entry = waitFor("files.file.retry-budget.md")
        shot("workspace-docs")
        entry.tap()
        waitFor("file.contents")
        if element("file.closeBeside").exists { tap("file.closeBeside") } else { tap("BackButton") }
        waitFor(entry)
        tap("BackButton")
        waitFor("files.folder.docs")
        let search = waitFor(app.searchFields.firstMatch)
        search.tap()
        search.typeText("retry-budget")
        tap("files.result.docs/retry-budget.md")
        waitFor("file.contents")
        if element("file.closeBeside").exists { tap("file.closeBeside") } else { tap("BackButton") }
        waitFor("files.result.docs/retry-budget.md")
        // Cancel search before leaving Files. On Duo the system Back button
        // remains visible in the vertical bar while the search bar is active.
        let searchBar = app.navigationBars.containing(.searchField, identifier: nil)
        let cancelSearch = searchBar.children(matching: .button)
            .matching(NSPredicate(format: "identifier != %@", "BackButton"))
        if cancelSearch.count == 1 { cancelSearch.element.tap() }
        waitFor("files.folder.docs")
        tap("BackButton")
        waitFor("overview.directory.files")
        shot("workspace-return-to-information", wholeScreen: true)
        tap("sheet.overview.done")
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)
    }

    /// Opens the long session's first call of `kind` and waits for its page.
    private func openEvidence(_ kind: String, in session: String = "long") {
        launch("-demo", "-session", session, "-push", "evidence:\(kind)")
        waitFor("evidence")
    }

    func testALaunchShowsTheStateOfAnAgentOnALaterPage() {
        launch("-demo", "paged-activity", "-session", "working", "-push", "evidence:delegate")
        waitFor("evidence")
        waitFor("evidence.state")
    }

    func testAnEditShowsItsDiff() {
        openEvidence("edit_file")
        waitFor("evidence.subject")
        waitFor("evidence.diff")
        shot("evidence-edit")
        expectRecordedReceipt(containing: "internal/deadletter/replay.go")
    }

    func testARecordedEditOpensTheCurrentWorkingFile() {
        openEvidence("edit_file", in: "working")
        tap("evidence.openFile")
        waitFor("file.contents")
        waitFor("file.save")
    }

    func testCurrentFileCanBeSharedFromItsReader() {
        openEvidence("edit_file", in: "working")
        tap("evidence.openFile")
        waitFor("file.contents")
        tap("file.share")
        let activities = waitFor(element("ActivityListView"))
        waitUntil("the system's sharing activities are ready") { activities.buttons.firstMatch.isHittable }
        shot("working-file-share", wholeScreen: true)
    }

    func testCurrentFileOpensBesideOrAboveTheRecordedWriteAndReturnsToIt() {
        openEvidence("write_file", in: "working")
        let recorded = waitFor("evidence.writeSource")
        waitFor("evidence.writeReceipt")
        tap("evidence.openFile")
        let file = waitFor("file.contents")
        waitFor("file.save")
        if app.windows.firstMatch.frame.width >= 700 {
            let close = waitFor("file.closeBeside")
            shot("file-beside-recorded-source")
            XCTAssertTrue(recorded.exists, app.debugDescription)
            XCTAssertLessThanOrEqual(recorded.frame.maxX, file.frame.minX)
            close.tap()
        } else {
            XCTAssertFalse(recorded.exists)
            tap("BackButton")
        }
        waitFor("evidence.writeSource")
        XCTAssertFalse(element("file.contents").exists)
    }

    func testOpeningAFileFromTheTranscriptKeepsTheConversationDraft() {
        launch("-demo", "idle", "-session", "working")
        let draft = "Check the retry window."
        type(draft, into: "dock.field")
        let transcript = waitFor("transcript")
        let open = first("transcript.step.file.retry-budget.md", in: revealRecordedCall("write_file"))
        XCTAssertTrue(open.isHittable)
        open.tap()
        let file = waitFor("file.contents")
        if app.windows.firstMatch.frame.width >= 700 {
            let close = waitFor("file.closeBeside")
            XCTAssertLessThanOrEqual(transcript.frame.maxX, file.frame.minX)
            XCTAssertTrue(element("dock.field").exists)
            close.tap()
        } else {
            tap("BackButton")
        }
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)
    }

    func testAPatchShowsOneSectionForEachFile() {
        openEvidence("apply_patch")
        waitFor("evidence.diff.file.0")
        waitFor("evidence.diff.file.1")
        shot("evidence-patch")
        expectRecordedReceipt(containing: "internal/deadletter/replay_signature_test.go")
    }

    private func expectRecordedReceipt(containing path: String, file: StaticString = #filePath, line: UInt = #line) {
        let receipt = element("evidence.fileReceipt")
        let evidence = element("evidence")
        for _ in 0..<5 where !receipt.isHittable { evidence.swipeUp() }
        let shown = waitFor(receipt, file: file, line: line)
        XCTAssertTrue(shown.label.contains(path) ||
                      shown.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", path)).firstMatch.exists,
                      file: file, line: line)
    }

    func testFileMenuScrollsToTheSelectedDiff() {
        launch("-demo", "-session", "long", "-push", "evidence:apply_patch",
               "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        let firstFile = waitFor("evidence.diff.file.0")
        rotate(to: .landscapeLeft)
        defer { XCUIDevice.shared.orientation = .portrait }
        let lastFile = element("evidence.diff.file.1")
        let viewport = app.windows.firstMatch.frame
        let firstTop = firstFile.frame.minY
        tap("evidence.files")
        tap("evidence.jump.file.1")
        waitUntil("the selected file has scrolled into view") {
            lastFile.exists && viewport.intersects(lastFile.frame)
                && (!firstFile.exists || firstFile.frame.minY < firstTop)
        }
        let readingTop = lastFile.frame.minY
        tap("evidence.files")
        tap("evidence.jump.file.0")
        waitUntil("the previous file has scrolled back into view") {
            firstFile.exists && viewport.intersects(firstFile.frame)
                && (!lastFile.exists || lastFile.frame.minY > readingTop)
        }
    }

    func testACommandShowsItsOutput() {
        // The tax-rounding demo session has a single, short shell invocation.
        openEvidence("shell", in: "local:b22fa69c10793c91ac3f60")
        waitFor("evidence.subject")
        waitFor("evidence.output")
        XCTAssertFalse(element("evidence.commandDisclosure").exists)
        // A clean exit carries no state word.
        XCTAssertFalse(element("evidence.state").exists)
        shot("evidence-command")
    }

    func testALongCommandAndItsOutputAreImmediatelyVisible() {
        // The demo query plan has a long, quoted SQL command and a short result.
        openEvidence("shell", in: "local:936664cd8e6709abe91f8a")
        let command = waitFor("evidence.subject")
        let output = waitFor("evidence.output")
        XCTAssertFalse(element("evidence.commandDisclosure").exists)
        XCTAssertTrue(app.windows.firstMatch.frame.contains(CGPoint(x: output.frame.midX, y: output.frame.minY)))
        // The query's final predicate is present only in the complete command.
        XCTAssertTrue(command.label.hasSuffix(#"'%acme%'""#))
        shot("evidence-command-expanded")
        tap("evidence.copy")
        waitFor("evidence.copyItem")
        shot("evidence-command-copy")
    }

    func testAnAgentNotesMarkdownTableWrapsALongPathAndKeepsTheNextColumnOnscreen() throws {
        openEvidence("notes_agent_set", in: "question")
        let note = waitFor("evidence.agentNote")
        let cells = note.descendants(matching: .any)
        let path = cells["markdown.cell.0.0"].firstMatch
        let next = cells["markdown.cell.0.1"].firstMatch
        let short = cells["markdown.cell.1.0"].firstMatch
        XCTAssertTrue(path.waitForExistence(timeout: Self.patience))
        XCTAssertTrue(next.exists)
        XCTAssertTrue(short.exists)
        XCTAssertGreaterThan(path.frame.height, short.frame.height * 1.5)
        XCTAssertLessThanOrEqual(next.frame.maxX, app.windows.firstMatch.frame.maxX)
        shot("native-note-table")
    }

    func testAFailedCommandShowsItsStatusBetweenCommandAndOutput() {
        openEvidence("failed")
        let command = waitFor("evidence.subject")
        let state = waitFor("evidence.state")
        let output = waitFor("evidence.output")
        XCTAssertLessThan(command.frame.minY, state.frame.minY)
        XCTAssertLessThan(state.frame.minY, output.frame.minY)
        shot("evidence-command-failed")
    }

    func testCommandOutputFitsTheReadingColumnAtAccessibilitySize() {
        launch("-demo", "-session", "long", "-push", "evidence:failed",
               "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        let output = waitFor("evidence.output")
        app.swipeUp()
        let lines = waitFor("evidence.wrappedLines")
        let viewport = app.windows.firstMatch.frame
        XCTAssertGreaterThanOrEqual(lines.frame.minX, viewport.minX)
        XCTAssertLessThanOrEqual(lines.frame.maxX, viewport.maxX + 1)
        XCTAssertEqual(output.scrollViews.count, 0)
        shot("evidence-wrapped-command")
    }

    func testAFileReadShowsTheFile() {
        openEvidence("read_file")
        waitFor("evidence.code")
        shot("evidence-file")
        tap("evidence.copy")
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "evidence.copyItem").count, 2)
    }

    func testASearchShowsWhatItLookedForAndFound() {
        openEvidence("grep")
        waitFor("evidence.parameters")
        waitFor("evidence.output")
        shot("evidence-search")
    }

    func testAFetchShowsThePage() {
        openEvidence("web_fetch")
        waitFor("evidence.subject")
        waitFor("evidence.page")
        shot("evidence-fetch")
    }

    func testJobWatchAndMessagePagesNameWhatTheCallWasAbout() {
        // The idle working session checks its vet job, inspects the watch on
        // it, and messages an agent, each naming its subject only by id: the
        // demo's job, watch and agent ids are a prefix, an underscore and hex.
        let id = #"(job|watch|dlg)_[0-9a-f]{8,}"#
        for tool in ["job_status", "job_watch", "delegate_send"] {
            launch("-demo", "idle", "-session", "working", "-push", "evidence:\(tool)")
            waitFor("evidence")
            let subject = element("evidence.header").descendants(matching: .any)["evidence.subject"].firstMatch
            XCTAssertTrue(subject.waitForExistence(timeout: Self.patience), "\(tool)")
            XCTAssertNil(subject.label.range(of: id, options: .regularExpression), "\(tool) is named by an id")
            shot("evidence-subject-\(tool)")
        }
    }

    func testARecordedToolShowsItsRequestAndReturnedFields() {
        // The waiting session's first launch started an agent that still
        // runs, so its state is on the head's facts line, above the request.
        openEvidence("delegate", in: "waiting")
        let state = waitFor(element("evidence.header").descendants(matching: .any)["evidence.state"].firstMatch)
        let input = waitFor("evidence.assignment")
        let child = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "evidence.go.agent.")).firstMatch
        waitFor(child)
        // The ids the launch returned are a page behind one row after the agent.
        let identifiers = waitFor("evidence.identifiers")
        XCTAssertLessThan(state.frame.minY, input.frame.minY)
        XCTAssertLessThan(input.frame.minY, child.frame.minY)
        XCTAssertLessThan(child.frame.minY, identifiers.frame.minY)
        XCTAssertFalse(element("tool.field.delegate_id").exists)
        shot("evidence-recorded-fields")
        identifiers.tap()
        // The row goes to another page, which shows every id of the launch
        // with no fold inside.
        for key in ["delegate_id", "child_session_id", "transcript_ref"] { waitFor("tool.field." + key) }
        XCTAssertFalse(element("evidence.assignment").exists)
        XCTAssertFalse(element("tool.identifiers").exists)
        shot("evidence-identifiers")
        openEvidence("delegate", in: "waiting")
        tap("evidence.copy")
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "evidence.copyItem").count, 2)
    }

    func testCopyOffersEachPartOfTheEvidence() {
        openEvidence("shell")
        XCTAssertTrue(waitFor("evidence.share").isHittable)
        tap("evidence.copy")
        waitFor("evidence.copyItem")
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "evidence.copyItem").count, 2)
        shot("evidence-copy-menu")
        // Copying closes the menu.
        element("evidence.copyItem").tap()
        waitUntilGone(element("evidence.copyItem"))
        tap("BackButton")
        waitFor("conversation.find")
    }

    func testEvidenceTurnsWithTheDevice() {
        openEvidence("failed")
        XCUIDevice.shared.orientation = .landscapeLeft
        defer { XCUIDevice.shared.orientation = .portrait }
        waitFor("evidence.output")
        waitFor("evidence.state")
        shot("evidence-landscape")
        app.swipeUp()
        shot("evidence-landscape-scrolled")
    }

    // MARK: Job log

    /// The working session's running job writes a line every few seconds.
    private func openRunningJob() {
        launch("-demo", "-session", "working", "-push", "job")
        waitFor("jobLog.header")
        waitFor("jobLog.line")
    }

    func testARunningJobsLogGrowsAtItsEnd() {
        openRunningJob()
        waitFor("jobLog.command")
        shot("joblog-running")
        let lines = app.descendants(matching: .any).matching(identifier: "jobLog.line")
        let before = lines.count
        let grew = expectation(for: NSPredicate(format: "count > %d", before), evaluatedWith: lines)
        wait(for: [grew], timeout: Self.patience)
        // Following the end, the log offers no way back to it.
        XCTAssertFalse(element("jobLog.jumpToEnd").exists)
        shot("joblog-running-grown")
    }

    func testScrollingUpStopsFollowingAndJumpReturnsToTheEnd() {
        openRunningJob()
        let output = element("jobLog.output")
        let lines = app.descendants(matching: .any).matching(identifier: "jobLog.line")
        // Wait until there is more than a screen of output: following the
        // end, the log has then scrolled its first line out of sight.
        let firstLine = lines.firstMatch
        let firstLabel = firstLine.label
        let overflowed = expectation(
            for: NSPredicate { _, _ in !firstLine.exists || firstLine.label != firstLabel || !firstLine.isHittable },
            evaluatedWith: nil)
        wait(for: [overflowed], timeout: 150)
        output.swipeDown(velocity: .slow)
        let jump = waitFor("jobLog.jumpToEnd")
        shot("joblog-scrolled-up")
        // New output arriving does not move what the person is reading: the
        // same line stays at the same place.
        let reading = lines.firstMatch
        let readingLabel = reading.label
        let readingTop = reading.frame.minY
        sleepThroughOneLine()
        sleepThroughOneLine()
        XCTAssertEqual(lines.firstMatch.label, readingLabel)
        XCTAssertEqual(lines.firstMatch.frame.minY, readingTop, accuracy: 1)
        jump.tap()
        waitUntilGone(jump)
        // Back at the end, the newest line is in view and the log follows
        // the lines that arrive after it.
        sleepThroughOneLine()
        let newest = lines.element(boundBy: lines.count - 1)
        XCTAssertTrue(output.frame.contains(CGPoint(x: newest.frame.minX + 1, y: newest.frame.maxY - 1)))
        XCTAssertNotEqual(newest.label, readingLabel)
        shot("joblog-back-at-end")
    }

    func testTheLogTurnsWithTheDevice() {
        openRunningJob()
        XCUIDevice.shared.orientation = .landscapeLeft
        defer { XCUIDevice.shared.orientation = .portrait }
        waitFor("jobLog.command")
        shot("joblog-landscape")
    }

    /// The demo job writes a line every 2.5 s; this lets one arrive.
    private func sleepThroughOneLine() {
        let waited = expectation(description: "a line's time")
        waited.isInverted = true
        wait(for: [waited], timeout: 3)
    }
}

import XCTest

/// The session inspector over the demo's working conversation.
final class OverviewTests: EvenerUITestCase {
    private func openOverview(_ section: String? = nil) {
        launch("-demo", "-session", "working", "-sheet", "overview")
        waitFor("overview.directory.agents")
        if let section { scrollTo("overview.directory.\(section)").tap() }
    }

    /// The sheet's list, which scrolls.
    private var list: XCUIElement {
        element("sheet.overview").collectionViews.firstMatch
    }

    /// SwiftUI can report an offscreen row as hittable behind the sheet's
    /// navigation bar. Bring its center into the visible list before tapping.
    @discardableResult
    private func scrollTo(_ identifier: String, file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let target = element(identifier)
        let bar = element("sheet.overview").navigationBars.firstMatch
        for _ in 0..<24 {
            let frame = list.frame
            let top = bar.exists ? max(frame.minY, bar.frame.maxY) : frame.minY
            let center = target.exists ? target.frame.midY : .infinity
            if center > top + 4, center < frame.maxY - 16, target.isHittable { return target }
            let upper = list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.46))
            let lower = list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.76))
            let earlier = center < top + 4
            (earlier ? upper : lower).press(forDuration: 0.04, thenDragTo: earlier ? lower : upper,
                                            withVelocity: .slow, thenHoldForDuration: 0.12)
        }
        XCTFail("never scrolled into view: \(identifier)", file: file, line: line)
        return target
    }

    func testEverySectionShowsOnTheWorkingSession() {
        openOverview()
        shot("overview-directory")
        for (section, content) in [
            ("agents", "overview.agent"), ("jobs", "overview.job"), ("watches", "overview.watch"),
            ("tasks", "overview.task"), ("links", "overview.link"), ("notes", "overview.note"),
            ("info", "overview.info.directory")
        ] {
            scrollTo("overview.directory.\(section)").tap()
            scrollTo(content)
            tap("BackButton")
            waitFor("overview.directory.agents")
        }
    }

    func testADelegatePushesItsTranscript() {
        openOverview("agents")
        tap("overview.agent")
        waitFor(first("transcript.row.", in: element("sheet.overview")))
        tap("conversation.agentIdentity")
        waitFor("conversation.identity.name")
        waitFor("conversation.identity.parent")
        tap("conversation.identity.close")
        waitUntilGone(element("conversation.identity.close"))
        tap("BackButton")
        waitFor("overview.agent")
    }

    func testSearchingAgentsFindsAndOpensAResultOnAnotherPage() {
        launch("-demo", "paged-activity", "-session", "working", "-sheet", "overview")
        tap("overview.directory.agents")
        waitFor("overview.more.agents")
        tap("overview.agents.finished")
        let firstPageAgent = element("overview.agent", holding: "backoff-load-test")
        let result = element("overview.agent", holding: "retry-survey")
        waitFor(firstPageAgent)
        XCTAssertFalse(result.exists)

        let search = waitFor(app.searchFields.firstMatch)
        search.tap()
        search.typeText("retry-survey")
        waitFor(result)
        XCTAssertFalse(firstPageAgent.exists)
        result.tap()

        let sheet = waitFor("sheet.overview")
        waitFor(element("conversation.agentIdentity", holding: "retry-survey"))
        waitFor(first("transcript.row.", in: sheet))
    }

    func testReadOnlyAgentInfoKeepsItsTasksAndSubtreeInScope() {
        launch("-demo", "idle", "-session", "long", "-sheet", "overview")
        let sheet = waitFor("sheet.overview")
        tap("overview.directory.agents")
        let history = waitFor("overview.agents.finished")
        XCTAssertFalse(element("overview.agent").exists)
        history.tap()
        let audit = waitFor("overview.agent")
        let agentName = audit.label
        audit.tap()
        let prompt = waitFor(sheet.descendants(matching: .any)["transcript.row.user"].firstMatch).label
        XCTAssertFalse(sheet.descendants(matching: .any)["dock.field"].exists)
        waitFor(sheet.buttons["conversation.overview"].firstMatch).tap()
        tap("conversation.overview.details")

        let agents = waitFor("overview.directory.agents")
        // The sole child of the parent has no agents of its own.
        waitUntil("the child's delegate count is loaded") { agents.label.hasSuffix(0.formatted()) }
        agents.tap()
        waitFor("overview.sections")
        waitUntil("the empty child roster has finished loading") {
            self.list.cells.staticTexts.firstMatch.exists && !self.list.activityIndicators.firstMatch.exists
        }
        XCTAssertFalse(list.descendants(matching: .any)["overview.agent"].exists)
        tap("BackButton")
        scrollTo("overview.directory.tasks").tap()
        tap("overview.tasks.finished")
        scrollTo("overview.task").tap()
        let task = waitFor("overview.task.detail")
        waitFor(task.staticTexts.matching(NSPredicate(format: "%@ ENDSWITH label AND label != ''", prompt)).firstMatch)
        shot("read-only-child-task")
        XCUIDevice.shared.orientation = .landscapeLeft
        defer { XCUIDevice.shared.orientation = .portrait }
        waitFor(task)
        shot("read-only-child-task-rotated", wholeScreen: true)
        tap("BackButton")
        waitFor("overview.task")
        tap("BackButton")
        waitFor("overview.directory.tasks")
        scrollTo("overview.directory.files").tap()
        waitFor("files.folder.docs")
        tap("BackButton")
        waitFor("overview.directory.files")
        tap("BackButton")
        waitFor(sheet.descendants(matching: .any)["transcript.row.user"].firstMatch)
        tap("BackButton")
        XCTAssertEqual(waitFor("overview.agent").label, agentName)
    }

    func testSwitchingCategoryAndClosingDetailsRestoresTheDraft() {
        launch("-demo", "-session", "working")
        let draft = "Check the oldest delivery"
        type(draft, into: "dock.field")
        tap("conversation.overview")
        tap("conversation.overview.details")
        tap("overview.directory.agents")
        waitFor("overview.agent")
        tap("overview.sections")
        tap("overview.jump.info")
        waitFor("overview.info.name")
        tap("overview.sections")
        tap("overview.jump.notes")
        waitFor("overview.note")
        tap("BackButton")
        waitFor("overview.directory.notes")
        tap("sheet.overview.done")
        waitUntilGone(element("sheet.overview"))
        XCTAssertEqual(waitFor("dock.field").value as? String, draft)
    }

    /// The conversation's list.bullet menu lands on a section directly.
    /// Back returns to the directory, and Session details opens that
    /// directory with its Files row from the conversation.
    func testTheConversationMenuOpensASectionAndSessionDetails() throws {
        launch("-demo", "busy", "-session", "working")

        tap("conversation.overview")
        let agents = waitFor("conversation.section.agents")
        try checkStaysTappableWhileStreaming(agents)
        shot("conversation-sections-menu")
        agents.tap()
        scrollTo("overview.agent")
        tap("BackButton")
        waitFor("overview.directory.agents")
        tap("sheet.overview.done")
        waitUntilGone(element("sheet.overview"))

        for (section, row) in [("info", "overview.info.name"), ("jobs", "overview.job"), ("tasks", "overview.task")] {
            tap("conversation.overview")
            tap("conversation.section.\(section)")
            scrollTo(row)
            tap("BackButton")
            waitFor("overview.directory.agents")
            tap("sheet.overview.done")
            waitUntilGone(element("sheet.overview"))
        }

        tap("conversation.overview")
        tap("conversation.overview.details")
        waitFor("overview.directory.agents")
        scrollTo("overview.directory.files").tap()
        waitFor("files.folder.docs")
    }

    func testTaskAndWatchDetailsKeepTheOverviewOpen() {
        openOverview("tasks")
        scrollTo("overview.task").tap()
        waitFor("overview.task.detail")
        tap("BackButton")
        waitFor("overview.task")
        tap("BackButton")
        scrollTo("overview.directory.watches").tap()
        scrollTo("overview.watch").tap()
        waitFor("overview.watch.detail")
    }

    /// A tree delete whose cleanup failed for one child also kept its parent,
    /// so Session info stays open and names both targets the hub left in place.
    func testPartialTreeDeleteKeepsSkippedTargetsVisible() {
        launch("-demo", "partial-delete", "-session", "local:partial-parent")
        waitFor("transcript")
        tap("conversation.overview")
        tap("conversation.section.info")
        scrollTo("overview.info.actions").tap()
        tap("overview.info.action.delete")
        waitFor("overview.info.confirm.delete").tap()

        let cleanup = waitFor("overview.info.skipped.partial-cleanup-child")
        XCTAssertEqual(cleanup.value as? String, "simulated cleanup failure")
        let parent = waitFor("overview.info.skipped.partial-parent")
        XCTAssertEqual(parent.value as? String, "a child target was not removed")
        XCTAssertTrue(element("overview.info.actions").exists)
    }

    func testAJobOpensItsLog() {
        openOverview("jobs")
        scrollTo("overview.job").tap()
        waitFor("jobLog.output")
        shot("overview-job-log")
        tap("BackButton")
        waitFor("overview.job")
    }

    func testTheNoteIsKeptWhenTheSheetCloses() {
        openOverview("notes")
        let note = scrollTo("overview.note")
        let path = "docs/retry-budget.md"
        note.tap()
        note.typeText(" \(path) ")
        shot("overview-note-editing")
        tap("sheet.overview.done")
        waitUntilGone(element("sheet.overview"))
        tap("conversation.overview")
        tap("conversation.overview.details")
        scrollTo("overview.directory.notes").tap()
        let reopened = scrollTo("overview.note")
        XCTAssertTrue((reopened.value as? String ?? "").contains(path))
        XCTAssertFalse(element("overview.note.count").exists)
        let link = waitFor("overview.note.link")
        shot("overview-note-file-link")
        link.tap()
        waitFor("file.contents")
    }

    func testStoppingARunningAgentAsksFirst() {
        openOverview("agents")
        let running = element("overview.agent")
        running.swipeLeft()
        tap("overview.agent.stop")
        let confirm = waitFor("overview.agent.stop.confirm")
        shot("overview-stop-confirm")
        confirm.tap()
        waitUntilGone(confirm)
        // The stopped agent moves out of the running list and remains in history.
        waitUntilGone(running)
        tap("overview.agents.finished")
        waitFor("overview.agent").swipeLeft()
        XCTAssertFalse(element("overview.agent.stop").waitForExistence(timeout: 2))
        shot("overview-after-stop")
    }

    func testALinkIsRemovedWithASwipe() {
        openOverview("links")
        let link = scrollTo("overview.link")
        link.swipeLeft()
        tap("overview.link.remove")
        waitUntilGone(element("overview.link"))
    }

    func testTheNoteStopsAtItsLimitAndCountsNearIt() {
        openOverview("notes")
        let note = scrollTo("overview.note")
        let before = note.value as? String ?? ""
        note.tap()
        XCTAssertFalse(element("overview.note.count").exists)
        // Past the limit: the note already holds a sentence.
        note.typeText(String(repeating: "abcdefghi ", count: 100))
        waitFor("overview.note.count")
        let after = note.value as? String ?? ""
        XCTAssertEqual(after.unicodeScalars.count, 1000)
        // Wherever the caret was, what the note held before is all still
        // there, in order: typing at the limit never eats the note's end.
        var rest = Substring(after)
        for character in before {
            guard let found = rest.firstIndex(of: character) else { return XCTFail("lost \(character)") }
            rest = rest[rest.index(after: found)...]
        }
        shot("overview-note-at-limit")
    }

    func testANoteBeingTypedSurvivesARotation() {
        openOverview("notes")
        let note = scrollTo("overview.note")
        note.tap()
        note.typeText(" Turned ")
        XCUIDevice.shared.orientation = .landscapeLeft
        shot("overview-note-rotated")
        // The field keeps the keyboard and the text, and typing goes on.
        note.typeText("sideways.")
        XCTAssertTrue((note.value as? String ?? "").contains(" Turned sideways."))
        XCUIDevice.shared.orientation = .portrait
        XCTAssertTrue((element("overview.note").value as? String ?? "").contains(" Turned sideways."))
        shot("overview-note-unrotated")
    }

    func testALongPressOnAGoalOrAPathOffersCopy() {
        openOverview("info")
        let goal = waitFor("overview.info.goal")
        goal.press(forDuration: 1)
        let copy = waitFor("overview.copy")
        copy.tap()
        waitUntilGone(copy)
        XCTAssertFalse(element("overview.info.goal.editor").exists)
        goal.tap()
        waitFor("overview.info.goal.editor")
        tap("overview.info.goal.cancel")

        let directory = scrollTo("overview.info.directory")
        directory.press(forDuration: 1)
        waitFor(copy)
        shot("overview-copy-menu")
        copy.tap()
        waitUntilGone(copy)
        // The menu closed without taking the sheet with it.
        XCTAssertTrue(element("overview.info.directory").exists)
    }

    func testTheSheetSurvivesARotation() {
        openOverview("info")
        XCUIDevice.shared.orientation = .landscapeLeft
        waitFor("overview.info.goal")
        shot("overview-landscape")
        scrollTo("overview.info.directory")
        shot("overview-landscape-info")
        XCUIDevice.shared.orientation = .portrait
        waitFor("sheet.overview.done")
    }
}

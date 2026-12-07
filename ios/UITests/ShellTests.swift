import XCTest

/// The app's frame, driven through the placeholders on the demo hub.
final class ShellTests: EvenerUITestCase {
    func testGoToBoardStaysOnTheBoardInWideLayout() {
        launch("-demo", "-session", "long")
        waitFor("transcript")

        app.typeKey("k", modifierFlags: .command)
        let query = waitFor("palette.query")
        query.typeText("board")
        tap("palette.board")

        waitFor("board.title")
        shot("shell-board-after-wide-back")
        XCTAssertFalse(element("transcript").isHittable)
    }

    func testCompactGoToBoardLetsYouReopenTheSession() {
        launch("-demo", "-session", "long")
        waitFor("transcript")

        app.typeKey("k", modifierFlags: .command)
        let query = waitFor("palette.query")
        query.typeText("board")
        tap("palette.board")
        waitFor("board.title")
        XCTAssertFalse(element("transcript").isHittable)

        waitFor(first("board.row.", in: waitFor("board.section.recent"))).tap()
        waitFor("transcript")
    }

    func testReturningFromAnotherSessionsDecisionRestoresTheDraft() {
        launch("-demo", "-session", "long")
        let draft = "Check the retry budget before shipping"
        enterDraft(draft)
        tap("conversation.switchSession")
        waitFor(first("conversation.needsYou.")).tap()
        waitFor("dock.field")
        XCTAssertNotEqual(element("dock.field").value as? String, draft)
        for id in ["switchSession", "newSession", "previousWorked", "nextUnseen"] {
            let action = waitFor("conversation.\(id)")
            XCTAssertTrue(action.isHittable)
        }
        shot("conversation-session-shortcuts", wholeScreen: true)
        tap("conversation.previousWorked")
        waitUntil("the original draft returns") { self.element("dock.field").value as? String == draft }

        tap("conversation.newSession")
        waitFor("newSession.prompt")
    }

    func testNextUnseenMovesToAnotherConversation() {
        launch("-demo", "-session", "long")
        waitFor("transcript")
        let draft = "Check the retry budget before shipping"
        enterDraft(draft)
        shot("conversation-session-navigation", wholeScreen: true)
        tap("conversation.nextUnseen")
        waitUntil("the next session is open") { self.element("dock.field").value as? String != draft }
        tap("conversation.previousWorked")
        waitUntil("the original draft returns") { self.element("dock.field").value as? String == draft }
    }

    func testFindKeepsTheSessionIdentityAndSuspendsSessionNavigation() {
        launch("-demo", "-session", "long")
        waitFor("conversation.nextUnseen")
        tap("conversation.find")
        waitFor("find.field")
        waitUntilGone(element("conversation.switchSession"))
        XCTAssertFalse(element("conversation.nextUnseen").isHittable)
        XCTAssertFalse(element("conversation.overview").isHittable)
        XCTAssertFalse(element("conversation.actions").isHittable)
        waitFor("conversation.title")
        waitFor("conversation.project")
        shot("conversation-focused-find", wholeScreen: true)

        tap("find.done")
        waitFor("conversation.nextUnseen")
        tap("conversation.overview")
        waitFor("sheet.overview")
    }

    private func enterDraft(_ draft: String) {
        let field = waitFor("dock.field")
        field.tap()
        let keyboard = waitFor(app.keyboards.firstMatch)
        field.typeText(draft)
        XCTAssertEqual(field.value as? String, draft)
        // The native bottom toolbar can be covered by the keyboard.
        let start = waitFor("transcript").coordinate(withNormalizedOffset: CGVector(dx: 0.45, dy: 0.25))
        let end = keyboard.coordinate(withNormalizedOffset: CGVector(dx: 0.45, dy: 0.4))
        start.press(forDuration: 0.05, thenDragTo: end, withVelocity: .slow, thenHoldForDuration: 0.1)
        waitUntilGone(keyboard)
    }

    func testOpeningASessionAndSendingALine() {
        launch("-demo")
        waitFor("board.title")
        shot("shell-board")

        // A session at rest takes a message as a new turn.
        tap("board.jump.recent")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        row.tap()
        let transcript = waitFor("transcript")
        waitFor(first("transcript.row."))
        shot("shell-conversation")

        // Plain words, so the keyboard has nothing to correct.
        let message = "Please check the tests again"
        type(message, into: "dock.field")
        tap("dock.send")

        // The message is in the transcript as the person's own, once: the
        // row that showed it waiting is gone when the recorded one is there.
        waitFor(element("transcript.row.user", holding: message))
        waitUntilGone(element("transcript.pending", holding: message))
        // Following the agent's reply can move the sent message out of the
        // lazy list's rendered rows while the keyboard is up.
        var recordedCopies = count(of: "transcript.row.user", holding: message)
        for _ in 0..<6 where recordedCopies == 0 {
            transcript.swipeDown()
            recordedCopies = count(of: "transcript.row.user", holding: message)
        }
        XCTAssertEqual(recordedCopies, 1)
        shot("shell-conversation-sent")
    }

    func testEverySheetOpensAndCloses() {
        launch("-demo")
        tap("board.settings")
        waitFor("settings.openAtUnread")
        shot("shell-sheet-settings")
        tap("sheet.settings.done")
        waitUntilGone(element("settings.openAtUnread"))

        tap("board.newSession")
        waitFor("newSession.prompt")
        shot("shell-sheet-new-session")
        tap("sheet.newSession.cancel")
        waitUntilGone(element("newSession.prompt"))

        waitFor(first("board.row.", in: waitFor("board.section.working"))).tap()
        tap("conversation.overview")
        waitFor("overview.directory.agents")
        shot("shell-sheet-overview")
        tap("sheet.overview.done")
        waitUntilGone(element("sheet.overview"))
    }

    func testAnInspectorRowReturnsToItsAgentList() {
        launch("-demo", "-session", "working", "-sheet", "overview")
        tap("overview.directory.agents")
        tap("overview.agent")
        waitFor(first("transcript.row.", in: element("sheet.overview")))
        shot("shell-push-delegate")
        tap("BackButton")
        waitFor("overview.agent")
    }

    func testAToolCallsEvidenceIsPushed() {
        launch("-demo", "-session", "long", "-push", "evidence")
        waitFor("evidence")
        shot("shell-push-evidence")
    }

    func testAJobsLogIsPushed() {
        launch("-demo", "-session", "working", "-push", "job")
        waitFor("jobLog.output")
        shot("shell-push-job")
    }

    func testAnAlertOpensTheSessionThatNeedsThePerson() {
        launch("-demo", "-session", "long", "-alert")
        let banner = waitFor("alert.banner")
        shot("shell-alert")
        banner.tap()
        // The approval's session is the conversation now, and the banner
        // has gone with the tap.
        waitUntilGone(element("alert.banner"))
        waitFor("transcript.approval.allow")
    }
}

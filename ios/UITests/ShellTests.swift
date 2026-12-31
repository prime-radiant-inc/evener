import XCTest

/// The app's frame, driven through the placeholders on the demo hub.
final class ShellTests: EvenerUITestCase {
    func testGoToBoardStaysOnTheBoardInWideLayout() {
        launch("-demo", "-session", "long")
        waitFor("transcript")

        pressShortcut("k", modifiers: .command)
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

        pressShortcut("k", modifiers: .command)
        let query = waitFor("palette.query")
        query.typeText("board")
        tap("palette.board")
        waitFor("board.title")
        XCTAssertFalse(element("transcript").isHittable)

        waitFor(first("board.row.", in: waitFor("board.section.recent"))).tap()
        waitFor("transcript")
    }

    func testReturningFromTheNextSessionRestoresTheDraft() {
        launch("-demo", "-session", "long")
        let draft = "Check the retry budget\nbefore shipping"
        let conversation = waitFor("conversation.title").label
        enterDraft(draft)
        // The failed session still offers a composer, unlike a decision.
        waitFor("conversation.needsYou").press(forDuration: 1.2)
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        waitUntil("the queue includes the failed session") { rows.count == 3 }
        rows.element(boundBy: 2).tap()
        waitFor("transcript.retry")
        waitFor("dock.field")
        XCTAssertNotEqual(element("dock.field").value as? String, draft)
        // The queue still has more after the one that opened.
        XCTAssertTrue(waitFor("conversation.needsYou").isHittable)
        shot("conversation-needs-you", wholeScreen: true)
        // Back through the palette: its session list leads with the
        // conversation just left, named by the title it carries.
        pressShortcut("k", modifiers: .command)
        waitFor("palette.query").typeText(conversation)
        let back = app.buttons
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "palette.session."))
            .firstMatch
        waitFor(back).tap()
        waitUntil("the original draft returns") { self.element("dock.field").value as? String == draft }
    }

    private func checkNextSessionPosition() {
        let composer = waitFor("dock.composer").frame
        let next = waitFor("conversation.needsYou")
        XCTAssertTrue(next.isHittable)
        if next.frame.maxX <= composer.minX || next.frame.minX >= composer.maxX {
            XCTAssertEqual(waitFor("dock.send").frame.midY, next.frame.midY, accuracy: 1)
        } else {
            XCTAssertLessThanOrEqual(next.frame.maxY, composer.minY)
        }
    }

    func testHoldingNeedsYouListsEverySessionThatNeedsThePerson() {
        launch("-demo", "busy", "-session", "working")
        let button = waitFor("conversation.needsYou")
        // Hold, and the queue shows itself: every session that needs the
        // person, not only the one a tap would open. The busy world starts
        // with six of them beyond the working session, and two more join
        // later as its sessions fail and ask, so a queue that stops anywhere
        // short of six fails here.
        button.press(forDuration: 1.2)
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        waitUntil("the queue lists every session that needs the person") { rows.count >= 6 }
        shot("conversation-needs-you-menu")
        rows.firstMatch.tap()
        waitUntilGone(rows.firstMatch)
        waitFor(first("transcript.row."))
        shot("conversation-needs-you-opened")
    }

    func testTappingNeedsYouAdvancesFromTheConversationOnScreen() {
        launch("-demo", "busy", "-session", "working")
        let button = waitFor("conversation.needsYou")
        // The two failures follow the approvals and questions in Live order.
        // A tap from the first must advance to the second, not the head.
        button.press(forDuration: 1.2)
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        waitUntil("the queue lists every session that needs the person") { rows.count == 6 }
        rows.element(boundBy: 4).tap()
        waitUntilGone(rows.firstMatch)
        waitFor("transcript.retry")
        let firstTitle = waitFor("conversation.title").label

        tap("conversation.needsYou")
        waitUntil("the conversation changed") { self.element("conversation.title").label != firstTitle }
        XCTAssertTrue(waitFor("transcript.retry").isHittable)
        shot("conversation-needs-you-advance", wholeScreen: true)
    }

    func testNeedsYouRowsStayTappableWhileTheSessionStreams() throws {
        launch("-demo", "busy", "-session", "working")
        waitFor("conversation.needsYou").press(forDuration: 1.2)
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        waitUntil("the queue lists every session that needs the person") { rows.count == 6 }
        let row = rows.element(boundBy: 4)
        try checkStaysTappableWhileStreaming(row)
        row.tap()
        waitUntilGone(rows.firstMatch)
        waitFor("transcript.retry")
    }

    func testTheNeedsYouQueueKeepsTheConversationBeneathAPushedSession() {
        launch("-demo", "-session", "approval", "-push", "session:ended")
        // The guide's transcript is pushed over the approval, which
        // stays selected beneath and still needs the person.
        waitUntilGone(element("transcript.approval"))

        // The queue lists the conversation beneath, not only the sessions
        // beyond it: a queue that omits the session a link led out of
        // strands the person away from it.
        let button = waitFor("conversation.needsYou")
        button.press(forDuration: 1.2)
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "conversation.needsYou."))
        waitUntil("the queue lists the conversation beneath the pushed one") { rows.count == 3 }
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.05, dy: 0.15)).tap()
        waitUntilGone(rows.firstMatch)

        // The tap goes to the queue's head, the approval beneath,
        // and returns to it, where reopening it would leave the pushed
        // transcript on screen.
        tap("conversation.needsYou")
        waitFor("transcript.approval")
        shot("conversation-needs-you-pop-back", wholeScreen: true)
    }

    func testTheNeedsYouButtonStaysInReachWithTheKeyboardUp() {
        launch("-demo", "-session", "long")
        let field = waitFor("dock.field")
        let oneLine = field.frame.height
        checkNextSessionPosition()
        field.tap()
        func checkWithKeyboardUp() {
            let keyboard = waitForKeyboard()
            XCTAssertLessThanOrEqual(waitFor("dock.send").frame.maxY, keyboard.frame.minY)
            checkNextSessionPosition()
        }
        checkWithKeyboardUp()
        field.typeText("First line\nSecond line")
        XCTAssertGreaterThan(field.frame.height, oneLine)
        checkWithKeyboardUp()
        dismissTranscriptKeyboard()
        checkNextSessionPosition()
        shot("conversation-next-to-send", wholeScreen: true)
    }

    func testTheWaitingSessionsStatusStaysAtTheTopAndOpensItsAgents() {
        launch("-fresh", "-demo", "busy", "-session", "waiting")
        waitFor(first("transcript.row."))
        let status = waitFor("conversation.status")
        XCTAssertFalse(element("dock.facts").exists)
        let window = app.windows.firstMatch.frame
        XCTAssertLessThan(status.frame.midY, window.height / 3, "status belongs at the top")
        status.tap()
        waitFor("sheet.overview")
        waitFor("overview.agent")
    }

    func testFindKeepsTheSessionIdentityAndSuspendsSessionNavigation() {
        launch("-demo", "-session", "long")
        waitFor("conversation.needsYou")
        let name = waitFor("conversation.title").label
        tap("conversation.find")
        waitFor("find.field")
        waitUntilGone(element("conversation.needsYou"))
        XCTAssertFalse(element("conversation.overview").isHittable)
        waitFor(inlineTitle(reading: name))
        shot("conversation-focused-find", wholeScreen: true)

        tap("find.done")
        waitFor("conversation.needsYou")
        tap("conversation.overview")
        tap("conversation.overview.details")
        waitFor("sheet.overview")
    }

    private func enterDraft(_ draft: String) {
        let field = waitFor("dock.field")
        field.tap()
        waitFor(app.keyboards.firstMatch)
        field.typeText(draft)
        XCTAssertEqual(field.value as? String, draft)
        dismissTranscriptKeyboard()
    }

    func testGalleryConversationShowsTheDecisionAlongsideFoldedWork() {
        launch("-screen", "gallery", "-galleryPage", "conversation")
        let sent = waitFor("gallery.message")
        let steps = waitFor("gallery.steps")
        let reply = waitFor("gallery.reply")
        let question = waitFor("gallery.question")
        XCTAssertEqual(sent.frame.minX, reply.frame.minX, accuracy: 2)
        XCTAssertGreaterThanOrEqual(steps.frame.height, 44)
        XCTAssertLessThanOrEqual(sent.frame.maxY, steps.frame.minY)
        XCTAssertLessThanOrEqual(steps.frame.maxY, reply.frame.minY)
        XCTAssertLessThanOrEqual(reply.frame.maxY, question.frame.minY)
        XCTAssertFalse(element("gallery.work").exists)
        shot("gallery-conversation")
        steps.tap()
        waitFor("gallery.work")
        steps.tap()
        waitUntilGone(element("gallery.work"))
    }

    func testOpeningASessionAndSendingALine() {
        launch("-demo", "idle")
        waitFor("board.title")
        shot("shell-board")

        // A session at rest takes a message as a new turn.
        tap("board.filter.idle")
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
        launch("-demo", "steady-bands")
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
        tap("conversation.overview.details")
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

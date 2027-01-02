import XCTest

/// The dock in short rooms: with the keyboard up, rotated, and at the
/// largest text size. The transcript keeps some room above the dock, a
/// field being typed in stays above the keyboard, and a decision can still
/// be reached and made.
final class DockRoomTests: EvenerUITestCase {
    /// Opens the demo session `which` at the largest accessibility text
    /// size, for this launch only.
    private func launchAtLargestText(_ which: String, demo: String = "standard") {
        launch(
            "-demo", demo, "-session", which,
            "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
    }

    /// Whether a row of the transcript can be seen and reached: neither
    /// the top bar nor the dock covers it.
    private func someTranscriptRowShows() -> Bool {
        let rows = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.row."))
        return rows.allElementsBoundByIndex.contains { $0.isHittable }
    }

    /// Lets the keyboard and the layout it moves come to rest.
    private func settle() {
        _ = XCTWaiter().wait(for: [XCTestExpectation(description: "settle")], timeout: 1.5)
    }

    /// Even a tall option must show at least one tap's height.
    private func topShows(_ target: XCUIElement) -> Bool {
        target.isHittable && target.frame.minY >= barBottom && target.frame.minY + 44 <= app.windows.firstMatch.frame.maxY
    }

    /// The bottom of the top bar, which covers what scrolls under it.
    private var barBottom: CGFloat {
        let bar = app.navigationBars.firstMatch
        return bar.exists ? bar.frame.maxY : 0
    }

    /// Drags the transcript, where a question's card scrolls with the rows,
    /// until the top of `target` shows, a few times at most, and taps it
    /// there: at the largest sizes one option can be taller than the room
    /// above the dock. The drags run inside the transcript's own body.
    private func scrollDockAndTap(_ target: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let transcript = element("transcript")
        let reached = { self.topShows(target) }
        for _ in 0..<8 where !reached() {
            // Up when the target waits below, down when the last drag
            // carried it past the top bar, both inside the transcript.
            let lower = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.66))
            let upper = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.44))
            if target.frame.minY < barBottom {
                upper.press(forDuration: 0.04, thenDragTo: lower, withVelocity: .slow, thenHoldForDuration: 0.12)
            } else {
                lower.press(forDuration: 0.04, thenDragTo: upper, withVelocity: .slow, thenHoldForDuration: 0.12)
            }
        }
        XCTAssertTrue(reached(), "\(target) never came into sight", file: file, line: line)
        // A tap on a scroll still moving only stops it. Wait for the option
        // to hold the same frame for three looks, as a turn waits for the
        // window; a dock settling after drags can outlast a fixed pause.
        waitUntilStill(target, "\(target) came to rest after the drags", file: file, line: line)
        target.tap()
    }

    private func assertAboveKeyboard(_ element: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let keyboard = waitForKeyboard()
        settle()
        XCTAssertLessThanOrEqual(
            element.frame.maxY, keyboard.frame.minY + 1, "\(element) is under the keyboard", file: file, line: line)
    }

    func testTheOwnWordsFieldStaysAboveTheKeyboard() {
        launch("-demo", "-session", "question")
        let field = waitFor("dock.question.otherField")
        field.tap()
        field.typeText("Keep a week")
        settle()
        shot("room-own-words-keyboard")
        XCTAssertTrue(
            element("dock.question.option.2").isHittable, "the question's card is not readable above the composer")
        sendAnswer(under: field)
        waitFor(element("transcript.row.user", holding: "Keep a week"))
    }

    func testTheQuestionNoteStaysAboveTheKeyboard() {
        launch("-demo", "-session", "question")
        tap("dock.question.option.2")
        let field = waitFor("dock.question.note")
        field.tap()
        field.typeText("Only on Wi-Fi")
        sendAnswer(under: field)
    }

    /// Send sits under the field at the capsule's trailing corner, above
    /// the keyboard and in reach.
    private func sendAnswer(under field: XCUIElement) {
        assertAboveKeyboard(field)
        let send = element("dock.question.send")
        XCTAssertFalse(element("dock.field").exists)
        assertAboveKeyboard(send)
        XCTAssertGreaterThanOrEqual(send.frame.minY, field.frame.maxY - 1)
        XCTAssertTrue(inSightClearOfThePill(send) && send.isHittable)
        send.tap()
        waitUntilGone(element("dock.question"))
        waitFor("dock.field")
    }

    func testTypingInLandscapeLeavesTheTranscriptRoom() {
        launch("-demo", "approval-testing", "-session", "working")
        XCUIDevice.shared.orientation = .landscapeLeft
        addTeardownBlock { @MainActor in XCUIDevice.shared.orientation = .portrait }
        waitFor("dock.field")
        shot("room-landscape")
        type("Then update the changelog", into: "dock.field")
        settle()
        shot("room-landscape-keyboard", wholeScreen: true)
        assertAboveKeyboard(element("dock.field"))
        XCTAssertTrue(someTranscriptRowShows())
        XCUIDevice.shared.orientation = .portrait
        settle()
        XCTAssertEqual(element("dock.field").value as? String, "Then update the changelog")
        shot("room-portrait-again")
    }

    /// Whether `control` shows whole between the top bar and what covers
    /// the bottom of the screen, the keyboard when it is up. Above the
    /// composer or beside it, in a short window, both count: beside it, a
    /// 44 pt control is taller than the composer's field.
    private func inSight(_ control: XCUIElement) -> Bool {
        guard control.exists else { return false }
        let top = barBottom
        let keyboard = app.keyboards.firstMatch
        let bottom = keyboard.exists ? keyboard.frame.minY : app.windows.firstMatch.frame.maxY
        let shows = control.frame.minY >= top && control.frame.maxY <= bottom
        if !shows {
            print("not in sight: \(control.frame) between \(top) and \(bottom)")
        }
        return shows
    }

    /// Whether a control of the transcript is where a tap reaches it: in
    /// sight, and clear of the jump pill over the transcript's end, whose
    /// glass covers the points it spans. A pill that is away leaves the
    /// control to the window alone.
    private func inSightClearOfThePill(_ control: XCUIElement) -> Bool {
        guard inSight(control) else { return false }
        guard let pill = jumpPill else { return true }
        return control.frame.maxY <= pill.frame.minY
    }

    /// The pill over the transcript's end, whatever it offers back there.
    /// Absent while the end or a card waiting on the person is in sight.
    private var jumpPill: XCUIElement? {
        for identifier in ["transcript.jumpToApproval", "transcript.newBelow", "transcript.jumpToLatest"] {
            let pill = element(identifier)
            if pill.exists { return pill }
        }
        return nil
    }

    func testAQuestionsSendIsInSightWithoutScrolling() {
        launch("-demo", "-session", "question")
        waitFor("dock.question")
        settle()
        shot("room-question")
        XCTAssertTrue(inSight(element("dock.question.send")), "Send answer is out of sight")
        XCTAssertTrue(someTranscriptRowShows())
    }

    func testAQuestionsSendScrollsWithItsOptionsAtTheLargestTextSize() {
        launchAtLargestText("question")
        let option = waitFor("dock.question.option.0")
        let send = waitFor("dock.question.send")
        waitUntilStill(option, "the question opened on its prompt")
        let optionY = option.frame.minY
        let sendY = send.frame.minY
        scrollToControl(send, in: element("transcript"))
        shot("room-largest-question-send")
        XCTAssertLessThan(send.frame.minY, sendY)
        XCTAssertEqual(send.frame.minY - sendY, option.frame.minY - optionY, accuracy: 1)
        XCTAssertFalse(element("dock.field").exists)
    }

    /// The busy hub's session that asks two questions together: the first
    /// takes one answer, the second several.
    private static let twoQuestions = "local:558c4eb324b17d3ac018ca"

    func testNextRevealsTheNextQuestionsPromptAtTheLargestTextSize() {
        launchAtLargestText(Self.twoQuestions, demo: "busy")
        assertNextRevealsTheNextPrompt(shot: "room-next-question")
    }

    func testNextRevealsTheNextQuestionsPromptInLandscape() {
        launch("-demo", "busy", "-session", Self.twoQuestions)
        waitFor("dock.question")
        addTeardownBlock { @MainActor in XCUIDevice.shared.orientation = .portrait }
        rotate(to: .landscapeLeft)
        assertNextRevealsTheNextPrompt(shot: "room-landscape-next-question", wholeScreen: true)
    }

    /// Typing an answer in landscape keeps the field, Next and Send reachable
    /// above the keyboard. Next opens a question with nothing to type yet, so
    /// the keyboard goes and the rest comes back.
    func testAnsweringInLandscapeKeepsTheFieldNextAndSendInSight() {
        launch("-demo", "busy", "-session", Self.twoQuestions)
        waitFor("dock.question")
        addTeardownBlock { @MainActor in XCUIDevice.shared.orientation = .portrait }
        rotate(to: .landscapeLeft)
        let field = waitFor("dock.question.otherField")
        scrollToControl(field, in: element("transcript"))
        field.tap()
        typeOnTheKeys("Per", in: field)
        let next = waitFor("dock.question.continue")
        waitUntilStill(next, "the answer came to rest above the keyboard")
        shot("room-landscape-answering", wholeScreen: true)
        // The question and its options scroll with the transcript and can
        // leave the room; what the person needs to answer stays in reach.
        for control in [field, next, element("dock.question.send")] {
            assertAboveKeyboard(control)
            XCTAssertTrue(control.isHittable, "\(control) cannot be reached")
        }
        let window = app.windows.firstMatch.frame
        if window.width > window.height {
            XCTAssertFalse(element("conversation.heading").exists)
        } else {
            // The Duo cover stays portrait and keeps its toolbar beside the answer.
            XCTAssertLessThanOrEqual(waitFor("conversation.heading").frame.height, 44)
        }
        // The composer stays a composer while typing: Send sits under the
        // field at its trailing corner, above the keyboard.
        let send = element("dock.question.send")
        assertAboveKeyboard(send)
        XCTAssertGreaterThanOrEqual(send.frame.minY, field.frame.maxY - 1)

        next.tap()
        let keyboard = app.keyboards.firstMatch
        waitUntil("the keyboard has gone") { !self.keyboardIsVisible(keyboard) }
        waitFor("conversation.heading")
        waitFor("dock.question.option.0")
    }

    /// Answers the first of two questions in the person's own words, taps
    /// Next by the answer, and checks that the second question's prompt
    /// is in view.
    private func assertNextRevealsTheNextPrompt(
        shot name: String, wholeScreen: Bool = false, file: StaticString = #filePath, line: UInt = #line
    ) {
        let field = waitFor("dock.question.otherField", file: file, line: line)
        scrollToControl(field, in: element("transcript"))
        field.tap()
        typeOnTheKeys("Per", in: field, file: file, line: line)
        let next = waitFor("dock.question.continue", file: file, line: line)
        waitUntilStill(next, "the answer came to rest above the keyboard", file: file, line: line)
        shot("\(name)-typed", wholeScreen: wholeScreen)
        if !next.isHittable { nudgeAboveTheKeyboard(next, file: file, line: line) }
        next.tap()
        assertThePromptShows(ofSecond: true, shot: name, wholeScreen: wholeScreen, file: file, line: line)
        XCTAssertFalse(element("dock.field").exists, file: file, line: line)
    }

    /// Scrolls `control` out from under the keyboard with one short drag, in
    /// the strip a landscape keyboard leaves under the heading.
    private func nudgeAboveTheKeyboard(_ control: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let start = element("transcript").coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.42))
        start.press(
            forDuration: 0.04, thenDragTo: start.withOffset(CGVector(dx: 0, dy: -55)),
            withVelocity: .slow, thenHoldForDuration: 0.12)
        waitUntilStill(control, "\(control) came to rest after the drag", file: file, line: line)
        XCTAssertTrue(control.isHittable, "\(control) is still under the keyboard", file: file, line: line)
    }

    /// Waits for the card to show the second question, or the first, and
    /// checks that its header and prompt are in view.
    private func assertThePromptShows(
        ofSecond second: Bool, shot name: String, wholeScreen: Bool = false,
        file: StaticString = #filePath, line: UInt = #line
    ) {
        let previous = waitFor("dock.question.previous", file: file, line: line)
        waitUntil("the card shows the other question", file: file, line: line) { previous.isEnabled == second }
        waitUntilStill(previous, "the question came to rest", file: file, line: line)
        shot(name, wholeScreen: wholeScreen)
        XCTAssertTrue(
            inSight(previous) && previous.isHittable, "the question's header is out of sight", file: file, line: line)
        XCTAssertTrue(
            element("dock.question.text").isHittable, "the question's prompt is out of sight", file: file, line: line)
    }

    func testChoosingAnAnswerRevealsTheNextQuestionsPrompt() {
        launchAtLargestText(Self.twoQuestions, demo: "busy")
        // The second option leaves the card's end below the screen, so the
        // reader is away from the live end when it is tapped.
        let option = waitFor("dock.question.option.1")
        scrollToControl(option, in: element("transcript"))
        XCTAssertFalse(inSight(element("dock.question.previous")), "the card's header never left the screen")
        // The card's last button is below the screen, so the reader is not
        // at the live end.
        waitUntil("the reader is away from the live end") { self.isBelowTheScreen("dock.question.send") }
        option.tap()
        assertThePromptShows(ofSecond: true, shot: "room-chosen-next-question")
        // The second question is taller than the screen: its end is out of
        // sight unless showing the prompt took the reader back to it.
        XCTAssertTrue(isBelowTheScreen("dock.question.send"), "showing the prompt left the reader at the live end")
    }

    /// Whether the element with `identifier` reaches under the bottom of
    /// the screen.
    private func isBelowTheScreen(_ identifier: String) -> Bool {
        let control = element(identifier)
        return control.exists && control.frame.maxY > app.windows.firstMatch.frame.maxY
    }

    func testTheWayBackIsAwayWhileTheQuestionsCardIsOnScreen() {
        launchAtLargestText(Self.twoQuestions, demo: "busy")
        waitUntilStill(waitFor("dock.question.option.0"), "the question opened on its prompt")
        XCTAssertTrue(isBelowTheScreen("dock.question.send"), "the reader is at the live end")
        settle()
        shot("room-largest-question-no-way-back")
        XCTAssertNil(jumpPill, "the way back sits over the card")

        lowerTheCardToItsHeader(element("dock.question.previous"))
        XCTAssertNil(jumpPill, "the way back sits over the question's header")
    }

    func testTheWayBackAppearsWhenTheEntireQuestionHasLeftTheScreen() {
        // This conversation has enough history to scroll the whole card away.
        launchAtLargestText("question")
        let card = waitFor("dock.question")
        let transcript = waitFor("transcript")
        for _ in 0..<8 where jumpPill == nil {
            transcript.swipeDown()
            settle()
        }
        XCTAssertNotNil(jumpPill, "no way back from earlier history")
        XCTAssertFalse(card.exists && card.frame.intersects(app.windows.firstMatch.frame),
                       "the way back came with the card on screen")
    }

    func testSteppingBetweenQuestionsRevealsEachPrompt() {
        launchAtLargestText(Self.twoQuestions, demo: "busy")
        let next = waitFor("dock.question.next")
        waitUntilStill(next, "the question opened on its prompt")
        lowerTheCardToItsHeader(next)
        next.tap()
        assertThePromptShows(ofSecond: true, shot: "room-stepped-forward")
        assertThePromptIsWhole()

        let previous = element("dock.question.previous")
        lowerTheCardToItsHeader(previous)
        previous.tap()
        assertThePromptShows(ofSecond: false, shot: "room-stepped-back")
        assertThePromptIsWhole()
    }

    private func assertThePromptIsWhole(file: StaticString = #filePath, line: UInt = #line) {
        let prompt = element("dock.question.text")
        var whole = false
        // A banner can arrive while the prompt comes to rest, and a look
        // taken under one says nothing about where the prompt was put.
        repeat {
            waitOutTheBanner(still: prompt, "the prompt came to rest", file: file, line: line)
            whole = inSight(prompt)
        } while element("alert.banner").exists
        XCTAssertTrue(whole, "the prompt is cut off", file: file, line: line)
    }

    /// An alert banner takes room at the top for a few seconds and pushes
    /// the card down, which comes back up when it leaves. Waits for that and
    /// for `target` to come to rest.
    private func waitOutTheBanner(
        still target: XCUIElement, _ what: String, file: StaticString, line: UInt
    ) {
        // One that arrives while the target comes to rest moves it again.
        repeat {
            waitUntilGone(element("alert.banner"), file: file, line: line)
            waitUntilStill(target, what, file: file, line: line)
        } while element("alert.banner").exists
    }

    /// Reads back until the card's header, with `step` in it, is low on the
    /// screen and its prompt runs off the bottom.
    private func lowerTheCardToItsHeader(_ step: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let transcript = element("transcript")
        let prompt = element("dock.question.text")
        let height = app.windows.firstMatch.frame.height
        let lowered = { step.isHittable && self.inSightClearOfThePill(step) && !self.inSight(prompt) }
        for _ in 0..<8 {
            // A drag that made up for the banner would leave the card too
            // high once it left.
            waitOutTheBanner(still: step, "the card came to rest", file: file, line: line)
            if lowered() { break }
            let distance = min(max(height * 0.84 - step.frame.maxY, -height * 0.35), height * 0.35)
            let start = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: distance > 0 ? 0.44 : 0.84))
            start.press(
                forDuration: 0.04, thenDragTo: start.withOffset(CGVector(dx: 0, dy: distance)),
                withVelocity: .slow, thenHoldForDuration: 0.12)
        }
        waitUntil("the card leaves only its header in view", file: file, line: line) { lowered() }
    }

    func testAnApprovalCanBeDecidedAfterRotation() {
        launch("-demo", "-session", "approval")
        waitFor("transcript.approval")
        rotate(to: .landscapeLeft)
        let allow = element("transcript.approval.allow")
        waitUntil("the approval can be decided") { allow.isHittable }
        shot("room-approval-rotated", wholeScreen: true)
        XCTAssertTrue(inSight(allow), "Allow is out of sight")
        XCTAssertTrue(inSight(element("transcript.approval.deny")), "Deny is out of sight")
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertFalse(app.keyboards.firstMatch.exists)
        allow.tap()
        waitUntilGone(element("transcript.approval"))
        waitFor("dock.field")
    }

    func testAnApprovalCardOnScreenIsNotCoveredWhileFindIsOpen() {
        launch("-demo", "-session", "approval")
        let allow = waitFor("transcript.approval.allow")
        tap("conversation.find")
        waitForKeyboard()
        waitFor("find.field")
        settle()
        // The keyboard takes the card's room: bring the card back above it.
        scrollToControl(allow, in: element("transcript"), upperY: 0.25, lowerY: 0.45)
        waitUntilStill(allow, "the card came to rest")
        shot("room-approval-find")
        XCTAssertFalse(element("transcript.jumpToApproval").exists, "the control sits over the card")
        XCTAssertTrue(inSightClearOfThePill(allow) && allow.isHittable)
        XCTAssertTrue(element("transcript.approval.deny").isHittable)
    }

    func testAnApprovalIsDecidedAtTheLargestTextSize() {
        launchAtLargestText("approval")
        waitFor("transcript.approval")
        let transcript = waitFor("transcript")
        let review = element("transcript.jumpToApproval")
        XCTAssertFalse(review.exists, "the control sits over the card")
        // Read back past the card, then further, so the jump starts where
        // the stack has let the card go. The drags start below the heading.
        let upper = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.55))
        let lower = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.9))
        let readBack = { upper.press(forDuration: 0.04, thenDragTo: lower, withVelocity: .fast, thenHoldForDuration: 0.1) }
        for _ in 0..<8 where !review.waitForExistence(timeout: 1) {
            readBack()
        }
        waitFor(review)
        for _ in 0..<3 {
            readBack()
        }
        shot("room-largest-approval")
        review.tap()
        let operation = element("transcript.approval.operation")
        let target = element("transcript.approval.target")
        waitUntil("the operation and start of the wrapping target are in view on arrival") {
            operation.isHittable && self.inSight(operation) && target.isHittable
        }
        waitUntilGone(review)
        shot("room-largest-approval-target")
        let allow = element("transcript.approval.allow")
        scrollToControl(target, in: transcript)
        scrollToControl(allow, in: transcript)
        shot("room-largest-approval-actions")
        allow.tap()
        waitUntilGone(element("transcript.approval"))
        waitFor("dock.field")
        shot("room-largest-approval-allowed")
    }

    func testTheNextApprovalOpensAtItsOperationAtTheLargestTextSize() {
        launchAtLargestText("approval", demo: "approval-testing")
        waitFor("transcript.approval")
        let deny = element("transcript.approval.deny")
        scrollToControl(deny, in: waitFor("transcript"))
        deny.tap()
        waitFor(element("transcript.approval.details", holding: "invoice.proto"))
        let operation = element("transcript.approval.operation")
        waitUntil("the next approval opens at its operation") { operation.exists && self.inSight(operation) }
        shot("room-largest-next-approval")
    }

    func testTheNextApprovalOpensAtItsOperationWhileFindIsOpen() {
        launchAtLargestText("approval", demo: "approval-testing")
        waitFor("transcript.approval")
        tap("conversation.find")
        waitForKeyboard()
        type("billing", into: "find.field")
        settle()
        let deny = element("transcript.approval.deny")
        scrollToControl(deny, in: element("transcript"), upperY: 0.25, lowerY: 0.45)
        waitUntilStill(deny, "the card came to rest")
        deny.tap()
        waitFor(element("transcript.approval.details", holding: "invoice.proto"))
        let operation = element("transcript.approval.operation")
        waitUntil("the next approval opens at its operation") { operation.exists && self.inSight(operation) }
        XCTAssertEqual(element("find.field").value as? String, "billing", "Find kept its query")
        shot("room-largest-next-approval-find")
    }

    private func scrollToControl(
        _ control: XCUIElement, in transcript: XCUIElement, upperY: Double = 0.44, lowerY: Double = 0.84
    ) {
        for _ in 0..<8 {
            let inReach = control.isHittable
            if inReach && inSightClearOfThePill(control) { break }
            // Cross long lists of options quickly, then use short drags so
            // a wrapping approval target doesn't slide under the top bar.
            let lower = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: inReach ? min(0.66, lowerY) : lowerY))
            let upper = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: upperY))
            lower.press(forDuration: 0.04, thenDragTo: upper, withVelocity: .slow, thenHoldForDuration: 0.12)
        }
        waitUntil("\(control.identifier) is reachable by scrolling") {
            control.isHittable && self.inSightClearOfThePill(control)
        }
    }

    func testAQuestionIsAnsweredAtTheLargestTextSize() {
        launchAtLargestText("question")
        waitFor("dock.question")
        shot("room-largest-question")
        let option = element("dock.question.option.0")
        scrollDockAndTap(option)
        shot("room-largest-question-tapped")
        XCTAssertTrue(option.isSelected, "not chosen: \(option.frame)")
        shot("room-largest-question-chosen")
        let send = element("dock.question.send")
        XCTAssertTrue(send.isEnabled)
        scrollToControl(send, in: element("transcript"))
        send.tap()
        waitUntilGone(element("dock.question"))
    }

    func testTheComposerAtTheLargestTextSize() {
        launchAtLargestText("working", demo: "approval-testing")
        let field = waitFor("dock.field")
        shot("room-largest-composer")
        field.tap()
        field.typeText("Then update the changelog")
        waitFor("dock.steer")
        assertAboveKeyboard(field)
        shot("room-largest-composer-typed")
    }
}

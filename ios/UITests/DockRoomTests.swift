import XCTest

/// The dock in short rooms: with the keyboard up, rotated, and at the
/// largest text size. The transcript keeps some room above the dock, a
/// field being typed in stays above the keyboard, and a decision can still
/// be reached and made.
final class DockRoomTests: EvenerUITestCase {
    /// Opens the demo session `which` at the largest accessibility text
    /// size, for this launch only.
    private func launchAtLargestText(_ which: String) {
        launch(
            "-demo", "-session", which,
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

    /// Where the dock's part that scrolls ends: at the decisions that stay
    /// in sight, when there are any, else at the composer.
    private var scrollBottom: CGFloat {
        let decisions = element("dock.decisions")
        if decisions.exists, decisions.frame.height > 0 { return decisions.frame.minY }
        return element("dock.field").frame.minY
    }

    /// Whether the top of `target`, a tap's height of it, shows above the
    /// decisions and the composer.
    private func topShows(_ target: XCUIElement) -> Bool {
        target.frame.minY >= barBottom && target.frame.minY + 44 <= scrollBottom
    }

    /// The bottom of the top bar, which covers what scrolls under it.
    private var barBottom: CGFloat {
        let bar = app.navigationBars.firstMatch
        return bar.exists ? bar.frame.maxY : 0
    }

    /// Drags the transcript, where a question's card scrolls with the rows,
    /// until the top of `target` shows, a few times at most, and taps it
    /// there: at the largest sizes one option can be taller than the room
    /// above the dock. The drags run inside the transcript's own body and
    /// the tap lands clear of the jump pill above the dock, whose glass
    /// answers a press that starts on it.
    private func scrollDockAndTap(_ target: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let transcript = element("transcript")
        let reached = { self.topShows(target) && self.tapClearOfThePill(target) }
        for _ in 0..<8 where !reached() {
            // Up when the target waits below, down when the last drag
            // carried it past the top bar, both inside the transcript,
            // never from the pill's band above the dock.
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
        let keyboard = app.keyboards.firstMatch
        XCTAssertTrue(keyboard.waitForExistence(timeout: Self.patience), "no keyboard", file: file, line: line)
        settle()
        XCTAssertLessThanOrEqual(
            element.frame.maxY, keyboard.frame.minY + 1, "\(element) is under the keyboard", file: file, line: line)
    }

    func testTheOwnWordsFieldStaysAboveTheKeyboard() {
        launch("-demo", "-session", "question")
        tap("dock.question.other")
        let field = waitFor("dock.question.otherField")
        field.typeText("Keep a week")
        settle()
        shot("room-own-words-keyboard")
        assertAboveKeyboard(field)
        // The question is part of the transcript now, so its card is what
        // keeps the reading room above the dock while the field is typed in.
        XCTAssertTrue(
            element("dock.question.option.2").isHittable, "the question's card is not readable above Send")
        // Send is in sight under the field, above the composer, to tap when
        // the answer is done.
        let send = element("dock.question.send")
        XCTAssertLessThanOrEqual(send.frame.maxY, element("dock.field").frame.minY)
        send.tap()
        waitUntilGone(element("dock.question"))
        waitFor(element("transcript.row.user", holding: "Keep a week"))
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

    /// Whether the center `scrollDockAndTap` taps is clear of the jump pill
    /// over the transcript's end, whose glass covers the points it spans.
    /// A pill that is away leaves the center to the transcript alone.
    private func tapClearOfThePill(_ target: XCUIElement) -> Bool {
        guard let pill = jumpPill else { return true }
        return target.frame.midY + 22 <= pill.frame.minY
    }

    /// The pill over the transcript's end, whatever it offers back there.
    /// Absent while the end is in sight, because the bar keeps its room but
    /// the pill itself leaves.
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

    func testAQuestionsSendIsInSightAtTheLargestTextSize() {
        launchAtLargestText("question")
        waitFor("dock.question")
        settle()
        shot("room-largest-question-send")
        XCTAssertTrue(inSight(element("dock.question.send")), "Send answer is out of sight")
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

    func testAnApprovalIsDecidedAtTheLargestTextSize() {
        launchAtLargestText("approval")
        waitFor("transcript.approval")
        let transcript = waitFor("transcript")
        transcript.swipeDown()
        let review = waitFor("transcript.jumpToApproval")
        shot("room-largest-approval")
        review.tap()
        let operation = element("transcript.approval.operation")
        let target = element("transcript.approval.target")
        waitUntil("the operation and start of the wrapping target are in view on arrival") {
            operation.isHittable && self.inSight(operation) && target.isHittable
        }
        shot("room-largest-approval-target")
        let allow = element("transcript.approval.allow")
        scrollToApprovalControl(target, in: transcript)
        scrollToApprovalControl(allow, in: transcript)
        shot("room-largest-approval-actions")
        allow.tap()
        waitUntilGone(element("transcript.approval"))
        waitFor("dock.field")
        shot("room-largest-approval-allowed")
    }

    private func scrollToApprovalControl(_ control: XCUIElement, in transcript: XCUIElement) {
        for _ in 0..<8 {
            if control.isHittable && inSightClearOfThePill(control) { break }
            let lower = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.66))
            let upper = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.44))
            lower.press(forDuration: 0.04, thenDragTo: upper, withVelocity: .slow, thenHoldForDuration: 0.12)
        }
        waitUntil("the approval control is reachable by scrolling") {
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
        XCTAssertTrue(option.isSelected, "not chosen: \(option.frame), the scroll ends at \(scrollBottom)")
        shot("room-largest-question-chosen")
        // Send needs no scroll: it stays in sight below the options.
        let send = element("dock.question.send")
        XCTAssertTrue(send.isEnabled)
        XCTAssertTrue(inSight(send), "Send answer is out of sight")
        send.tap()
        waitUntilGone(element("dock.question"))
    }

    func testTheComposerAtTheLargestTextSize() {
        launch("-demo", "approval-testing", "-session", "working",
               "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        let field = waitFor("dock.field")
        shot("room-largest-composer")
        field.tap()
        field.typeText("Then update the changelog")
        waitFor("dock.steer")
        assertAboveKeyboard(field)
        shot("room-largest-composer-typed")
    }
}

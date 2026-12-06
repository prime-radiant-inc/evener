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

    /// Drags the dock's scroll up until the top of `target` shows, a few
    /// times at most, and taps it there: at the largest sizes one option
    /// can be taller than the room the dock has.
    private func scrollDockAndTap(_ target: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        let origin = app.windows.firstMatch.coordinate(withNormalizedOffset: .zero)
        for _ in 0..<8 where !topShows(target) {
            // From just above the decisions, where the part that scrolls
            // ends, upward.
            // Down instead when it went up past the top bar.
            let bottom = scrollBottom
            let x = element("dock.field").frame.midX
            let distance: CGFloat = target.frame.minY < barBottom ? -60 : 100
            let start = target.frame.minY < barBottom ? bottom - 80 : bottom - 20
            origin.withOffset(CGVector(dx: x, dy: start))
                .press(forDuration: 0.05, thenDragTo: origin.withOffset(CGVector(dx: x, dy: start - distance)))
        }
        XCTAssertTrue(topShows(target), "\(target) never came into sight", file: file, line: line)
        // A tap on a scroll still moving only stops it.
        settle()
        target.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 22, dy: 22)).tap()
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
        XCTAssertTrue(someTranscriptRowShows())
        // Send is in sight under the field, above the composer, to tap when
        // the answer is done.
        let send = element("dock.question.send")
        XCTAssertLessThanOrEqual(send.frame.maxY, element("dock.field").frame.minY)
        send.tap()
        waitUntilGone(element("dock.question"))
        waitFor(element("transcript.row.user", holding: "Keep a week"))
    }

    func testTypingInLandscapeLeavesTheTranscriptRoom() {
        launch("-demo", "-session", "approval")
        XCUIDevice.shared.orientation = .landscapeLeft
        addTeardownBlock { @MainActor in XCUIDevice.shared.orientation = .portrait }
        waitFor("dock.approval")
        shot("room-landscape")
        type("Then update the changelog", into: "dock.field")
        settle()
        shot("room-landscape-keyboard", wholeScreen: true)
        assertAboveKeyboard(element("dock.field"))
        // The transcript still shows above the dock, and the approval can
        // still be decided.
        XCTAssertTrue(someTranscriptRowShows())
        XCTAssertTrue(inSight(element("dock.approval.allow")), "Allow is out of sight")

        // Upright again, with the room back, the approval shows again above
        // the composer and the draft is kept.
        XCUIDevice.shared.orientation = .portrait
        settle()
        let approval = waitFor("dock.approval")
        XCTAssertLessThan(approval.frame.minY + 44, scrollBottom, "the approval did not come back")
        XCTAssertEqual(element("dock.field").value as? String, "Then update the changelog")
        shot("room-portrait-again")
    }

    /// Whether `control` shows whole between the top bar and what covers
    /// the bottom of the screen, the keyboard when it is up, where a tap
    /// reaches it with no scroll first. Above the composer or beside it, in
    /// a short window, both count: beside it, a 44 pt control is taller
    /// than the composer's field.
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

    func testAQuestionsSendIsInSightWithoutScrolling() {
        launch("-demo", "-session", "question")
        waitFor("dock.question")
        settle()
        shot("room-question")
        XCTAssertTrue(inSight(element("dock.question.send")), "Send answer is out of sight")
        XCTAssertTrue(someTranscriptRowShows())
    }

    func testWorkingDockAtLargestTextKeepsDraftAndStopReachable() {
        launchAtLargestText("working")
        let status = waitFor("dock.facts")
        let field = waitFor("dock.field")
        let stop = waitFor("dock.stop")
        XCTAssertLessThanOrEqual(status.frame.maxY, field.frame.minY)
        XCTAssertTrue(stop.isHittable)
        XCTAssertTrue(someTranscriptRowShows())
        shot("working-largest-before-typing")
        field.tap()
        assertAboveKeyboard(stop)
        XCTAssertTrue(stop.isHittable)
        field.typeText("Keep this for the next turn")
        XCTAssertTrue(waitFor("dock.send").isHittable)
        shot("working-largest-with-draft", wholeScreen: true)
    }

    func testAQuestionsSendIsInSightAtTheLargestTextSize() {
        launchAtLargestText("question")
        waitFor("dock.question")
        settle()
        shot("room-largest-question-send")
        XCTAssertTrue(inSight(element("dock.question.send")), "Send answer is out of sight")
    }

    func testAnApprovalIsDecidedWithTheKeyboardUp() {
        launch("-demo", "-session", "approval")
        waitFor("dock.approval")
        type("Then update the changelog", into: "dock.field")
        let allow = element("dock.approval.allow")
        assertAboveKeyboard(allow)
        shot("room-approval-keyboard")
        XCTAssertTrue(inSight(allow), "Allow is out of sight")
        XCTAssertTrue(inSight(element("dock.approval.deny")), "Deny is out of sight")
        allow.tap()
        waitUntilGone(element("dock.approval"))
        XCTAssertEqual(element("dock.field").value as? String, "Then update the changelog")
    }

    func testAnApprovalIsDecidedAtTheLargestTextSize() {
        launchAtLargestText("approval")
        waitFor("dock.approval")
        shot("room-largest-approval")
        // Allow needs no scroll: it stays in sight below what the card says.
        let allow = element("dock.approval.allow")
        XCTAssertTrue(inSight(allow), "Allow is out of sight")
        allow.tap()
        waitUntilGone(element("dock.approval"))
        waitFor("dock.field")
        shot("room-largest-approval-allowed")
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
        launchAtLargestText("approval")
        let field = waitFor("dock.field")
        shot("room-largest-composer")
        field.tap()
        field.typeText("Then update the changelog")
        waitFor("dock.steer")
        assertAboveKeyboard(field)
        shot("room-largest-composer-typed")
    }
}

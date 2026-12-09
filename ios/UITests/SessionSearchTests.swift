import XCTest

final class SessionSearchTests: EvenerUITestCase {
    func testBoardOpensAnIndexedMessage() {
        openIndexedMessage("sliding ten-minute window", screenshot: "board-session-search")
    }

    func testBoardOpensAnIndexedMessageBeforeTheLatestHistoryWindow() {
        openIndexedMessage("cmd/harbor", screenshot: "board-deep-session-search")
        let earlier = waitFor("transcript.locatedHistory.earlier")
        let later = waitFor("transcript.locatedHistory.later")
        waitFor("transcript.locatedHistory.label")
        let passage = waitFor("find.passage")
        waitUntil("the highlighted result is visible") { passage.isHittable }
        XCTAssertFalse(element("dock.field").exists)
        XCTAssertTrue(later.isEnabled)
        waitFor("transcript.locatedHistory.latest").tap()
        waitUntil("the live transcript is restored") { !earlier.exists }
    }

    func testBoardIndexedReadingKeepsTheNeedsYouQueueWithinReach() {
        openIndexedMessage("cmd/harbor", screenshot: "board-indexed-needs-you", world: "busy")
        // The dock is away over located history and the queue still reaches
        // the person: the phone keeps what the Duo's rail offers there.
        XCTAssertTrue(waitFor("conversation.needsYou").isHittable)
        XCTAssertFalse(element("dock.field").exists)
        shot("board-indexed-needs-you-queue")
    }

    func testBoardIndexedMatchKeepsTheParagraphContinuationInReadingOrder() {
        openIndexedMessage("dispatch ledger reconciliation", screenshot: "board-indexed-long-prose")
        let transcript = waitFor("transcript")
        let passage = waitFor("find.passage")
        let continuation = transcript.staticTexts.matching(
            NSPredicate(format: "label CONTAINS %@", "The recovery audit closes the loop")).firstMatch
        waitUntil("the continuation follows the highlighted passage") {
            passage.isHittable && continuation.exists && continuation.frame.minY >= passage.frame.maxY - 1
        }

        for _ in 0..<6 {
            let lower = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.68))
            let upper = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.40))
            lower.press(forDuration: 0.04, thenDragTo: upper, withVelocity: .slow, thenHoldForDuration: 0.12)
            if continuation.isHittable && transcript.frame.contains(
                CGPoint(x: continuation.frame.midX, y: continuation.frame.midY)
            ) { break }
        }
        XCTAssertTrue(continuation.isHittable)
        XCTAssertTrue(transcript.frame.contains(CGPoint(x: continuation.frame.midX, y: continuation.frame.midY)))
        shot("board-indexed-long-prose-continuation")
    }

    func testBoardIndexedMatchKeepsTheSentMarkdownBubble() {
        openIndexedMessage("retry envelope", screenshot: "board-indexed-markdown-message")
        let passage = waitFor("find.passage")
        let bubble = waitFor(element("transcript.row.user", holding: "use delegates for the survey"))
        waitUntil("the match and continuation are in the original bubble") {
            passage.isHittable && bubble.isHittable && passage.frame.contains(bubble.frame)
        }
    }

    func testBoardIndexedMatchKeepsTheTallSentBubbleWithABareLink() {
        openIndexedMessage("envelope metadata", screenshot: "board-indexed-bare-link", largestText: true)
        let passage = waitFor("find.passage")
        let transcript = waitFor("transcript")
        let bubble = element("transcript.row.user", holding: "https://docs.harbor.example/replay")
        waitUntilGone(app.keyboards.firstMatch)
        XCTAssertTrue(passage.exists)
        for _ in 0..<6 {
            if bubble.exists { break }
            transcript.swipeDown()
        }
        XCTAssertTrue(bubble.exists)
    }

    func testBoardIndexedMatchKeepsTheTallLinkedReply() {
        openIndexedMessage("sliding ten-minute window", screenshot: "board-indexed-linked-reply", largestText: true)
        let passage = waitFor("find.passage")
        let transcript = waitFor("transcript")
        let reply = element("transcript.row.assistant", holding: "load test the budget")
        waitUntilGone(app.keyboards.firstMatch)
        for _ in 0..<6 {
            if reply.exists { break }
            let top = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.50))
            let lower = transcript.coordinate(withNormalizedOffset: CGVector(dx: 0.4, dy: 0.65))
            top.press(forDuration: 0.04, thenDragTo: lower, withVelocity: .slow, thenHoldForDuration: 0.12)
        }
        XCTAssertTrue(reply.exists)
        XCTAssertTrue(passage.exists)
    }

    func testBoardRevealsALateIndexedParagraphMatchAtTheLargestTextSize() {
        openIndexedMessage("exists to stop", screenshot: "board-search-largest-text", largestText: true)
        let transcript = waitFor("transcript")
        let passage = waitFor("find.passage")
        waitUntilGone(app.keyboards.firstMatch)
        waitUntil("the indexed match fits in the readable transcript") {
            let frame = passage.frame
            let header = self.element("conversation.heading")
            return passage.isHittable && frame.minY >= max(header.frame.maxY, transcript.frame.minY)
                && frame.maxY <= transcript.frame.maxY
        }
        shot("board-indexed-largest-arrival", wholeScreen: true)
    }

    private func openIndexedMessage(_ needle: String, screenshot: String, largestText: Bool = false, world: String = "idle") {
        if largestText {
            launch("-demo", world, "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        } else {
            launch("-demo", world)
        }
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
        field.typeText(needle)
        let results = waitFor("board.search.results")
        let scope = waitFor("board.search.includeSubagents")
        XCTAssertEqual(scope.value as? String, "0")
        let row = first("board.search.row.", in: results)
        waitFor(row)
        XCTAssertTrue(row.label.contains(needle))
        shot(screenshot)
        row.tap()
        waitFor("transcript")
        if largestText { return }
        let passage = waitFor("find.passage")
        waitUntil("the matched message is in the viewport") {
            passage.isHittable
        }
        shot(screenshot + "-hit")
    }
}

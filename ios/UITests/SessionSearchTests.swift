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

    private func openIndexedMessage(_ needle: String, screenshot: String, largestText: Bool = false) {
        if largestText {
            launch("-demo", "idle", "-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL")
        } else {
            launch("-demo", "idle")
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
        let transcript = waitFor("transcript")
        if largestText { return }
        let matching = transcript.descendants(matching: .any).matching(
            NSPredicate(format: "label CONTAINS %@", needle)).firstMatch
        waitUntil("the matched message is in the viewport") {
            matching.exists && transcript.frame.contains(CGPoint(x: matching.frame.midX, y: matching.frame.midY))
        }
        shot(screenshot + "-hit")
    }
}

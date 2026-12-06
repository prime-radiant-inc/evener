import XCTest

final class SessionSearchTests: EvenerUITestCase {
    func testBoardOpensAnIndexedMessage() {
        launch("-demo", "idle")
        let field = app.searchFields.firstMatch
        if !field.exists {
            waitFor("board.newSession")
            let bars = [app.navigationBars, app.toolbars].map {
                $0.containing(.button, identifier: "board.newSession").firstMatch
            }
            let bar = bars.first(where: \.exists) ?? bars[0]
            bar.buttons.matching(NSPredicate(format: "identifier == ''")).firstMatch.tap()
        }
        let needle = "sliding ten-minute window"
        waitFor(field).tap()
        field.typeText(needle)
        let results = waitFor("board.search.results")
        let scope = waitFor("board.search.includeSubagents")
        XCTAssertEqual(scope.value as? String, "0")
        let row = first("board.search.row.", in: results)
        waitFor(row)
        XCTAssertTrue(row.label.contains(needle))
        shot("board-session-search")
        row.tap()
        let transcript = waitFor("transcript")
        let matching = transcript.descendants(matching: .any).matching(
            NSPredicate(format: "label CONTAINS %@", needle)).firstMatch
        waitUntil("the matched message is in the viewport") {
            matching.exists && transcript.frame.contains(CGPoint(x: matching.frame.midX, y: matching.frame.midY))
        }
        shot("board-session-search-hit")
    }
}

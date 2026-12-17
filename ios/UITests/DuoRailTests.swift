import XCTest

/// The Needs you control in the system's vertical rail on a Duo display.
/// The layout has no rail on a phone, so the test skips there.
final class DuoRailTests: EvenerUITestCase {
    func testTheRailControlOpensTheDeckHead() throws {
        launch("-demo", "busy", "-session", "working")
        let triage = waitFor("conversation.needsYou")
        let transcript = waitFor("transcript")
        let overview = waitFor("conversation.overview")
        let find = waitFor("conversation.find")
        let besideRail = abs(overview.frame.midX - find.frame.midX) <= 8
            && abs(overview.frame.minY - find.frame.minY) > 20
        guard besideRail else {
            throw XCTSkip("this layout has no vertical rail")
        }
        XCTAssertEqual(
            app.descendants(matching: .any).matching(identifier: "conversation.needsYou").count, 1,
            "exactly one triage control exists")
        if triage.frame.midX > transcript.frame.midX {
            XCTAssertGreaterThanOrEqual(
                triage.frame.minX, transcript.frame.maxX - 84, "the control is in the trailing rail")
            XCTAssertLessThanOrEqual(
                triage.frame.maxX, transcript.frame.maxX, "the control is in the trailing rail")
        } else {
            XCTAssertLessThanOrEqual(
                triage.frame.maxX, transcript.frame.minX + 84, "the control is in the leading rail")
            XCTAssertGreaterThanOrEqual(
                triage.frame.minX, transcript.frame.minX, "the control is in the leading rail")
        }
        tap("conversation.needsYou")
        waitFor("transcript.retry")
        shot("duo-rail-control-opened-deck-head")
    }
}

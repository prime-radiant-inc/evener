import XCTest

/// Rows that go somewhere else: starting an agent, messaging one, and a
/// watch the hub no longer lists.
final class TranscriptLinkTests: EvenerUITestCase {
    /// The rate limiter review: its launch names no agent, and the hub no
    /// longer lists the watch that notified it.
    private let rateLimiterReview = "local:931f4301f4181b77d0fb0f"
    /// A row's slot at the default text size: one line and the space around it.
    private let slot: CGFloat = 44

    func testStartingAnAgentIsOneRowThatGoesToIt() {
        launch("-demo", "idle", "-session", "working")
        let call = recordedLinkRow("delegate")
        let link = waitFor(first("transcript.go.agent.", in: call))
        XCTAssertFalse(call.buttons["transcript.step"].exists)
        // One line in one slot, and the whole row is the link.
        XCTAssertEqual(link.frame.height, slot, accuracy: 1)
        XCTAssertEqual(link.frame.height, call.frame.height, accuracy: 1)
        shot("agent-started")
        link.tap()
        waitFor("conversation.agentIdentity")
    }

    func testMessagingAnAgentIsOneRowWithWhatWasSaidThatGoesToIt() {
        launch("-demo", "idle", "-session", "working")
        let call = recordedLinkRow("delegate_send")
        let link = waitFor(first("transcript.go.agent.", in: call))
        XCTAssertFalse(call.buttons["transcript.step"].exists)
        // What was said hangs under the row's line inside the one target:
        // more than the line, and no more than three lines of it.
        XCTAssertGreaterThan(link.frame.height, slot + 10)
        XCTAssertLessThan(link.frame.height, slot + 3 * 22 + 10)
        XCTAssertEqual(link.frame.height, call.frame.height, accuracy: 1)
        shot("agent-message")
        // A touch on the last line of what was said goes to the agent too.
        link.coordinate(withNormalizedOffset: CGVector(dx: 0.3, dy: 0.9)).tap()
        waitFor("conversation.agentIdentity")
        tap("BackButton")
        waitFor(first("transcript.go.agent.", in: element(call.identifier)))
    }

    func testALaunchStillWaitingForItsAgentGoesNowhereAndAFinishedOneIsAStep() {
        launch("-demo", "idle", "-session", rateLimiterReview)
        // The launch that finished without naming its agent opens as a call.
        let finished = recordedLinkRow("delegate")
        XCTAssertTrue(finished.buttons["transcript.step"].exists)
        XCTAssertFalse(first("transcript.go.agent", in: finished).exists)
        // The launch still in flight goes nowhere yet.
        let row = waitFor(element("transcript.go.agent"))
        let call = app.descendants(matching: .any).containing(.any, identifier: "transcript.go.agent")
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.delegate.")).firstMatch
        XCTAssertNotEqual(call.identifier, finished.identifier)
        XCTAssertEqual(call.buttons.count, 0)
        shot("agent-started-nowhere")
        row.tap()
        // Nothing opens in place and nothing goes anywhere.
        XCTAssertFalse(element("conversation.agentIdentity").waitForExistence(timeout: 2))
        XCTAssertEqual(element(call.identifier).buttons.count, 0)
        XCTAssertEqual(element(call.identifier).frame.height, slot, accuracy: 1)
    }

    func testAWatchNoLongerListedShowsTheNoteItsNotificationCarried() {
        launch("-demo", "idle", "-session", rateLimiterReview)
        visibleTranscriptAction("transcript.watch.match", searchEarlier: true).tap()
        let detail = waitFor("overview.watch.detail")
        waitFor(detail.descendants(matching: .any)["overview.watch.removed"])
        shot("watch-no-longer-listed")
        let note = waitFor(detail.descendants(matching: .any)["overview.watch.note"])
        XCTAssertFalse(note.label.isEmpty)
    }
}

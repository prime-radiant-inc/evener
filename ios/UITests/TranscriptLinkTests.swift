import XCTest

/// Rows that go somewhere else: starting an agent, messaging one, and a
/// watch the hub no longer lists.
final class TranscriptLinkTests: EvenerUITestCase {
    /// The rate limiter review: its launch names no agent, and the hub no
    /// longer lists the watch that notified it.
    private let rateLimiterReview = "local:931f4301f4181b77d0fb0f"
    /// The date library upgrade: it starts an agent without naming it, then
    /// messages it.
    private let dateLibraryUpgrade = "local:5f9c70283b5e34b98e44ea"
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

    /// Touch and hold reaches what the row leaves out, the call's own page;
    /// a tap still goes to the agent.
    func testALinkRowsMenuOpensTheCallsPageAndATapStillOpensTheAgent() {
        for (tool, record) in [("delegate_send", "evidence.outgoingMessage"), ("delegate", "evidence.assignment")] {
            launch("-demo", "idle", "-session", "working")
            let call = recordedLinkRow(tool)
            waitFor(first("transcript.go.agent.", in: call)).press(forDuration: 1.2)
            let details = waitFor("transcript.menu.details")
            shot("agent-link-menu-\(tool)")
            details.tap()
            waitFor(record)
            XCTAssertFalse(element("conversation.agentIdentity").exists)
            tap("BackButton")
            waitFor(first("transcript.go.agent.", in: element(call.identifier))).tap()
            waitFor("conversation.agentIdentity")
        }
    }

    /// A launch need not name its agent, which is then known only by an id.
    /// The row goes to the agent and never shows the id.
    func testAnAgentKnownOnlyByItsIDIsReachedWithoutShowingTheID() {
        for tool in ["delegate_send", "delegate"] {
            launch("-demo", "idle", "-session", dateLibraryUpgrade)
            let link = waitFor(first("transcript.go.agent.", in: recordedLinkRow(tool)))
            let id = link.identifier.replacingOccurrences(of: "transcript.go.agent.", with: "")
            XCTAssertFalse(id.isEmpty)
            XCTAssertFalse(link.label.isEmpty)
            XCTAssertFalse(link.label.contains(id), "\(tool) shows its agent's id")
            shot("agent-unnamed-\(tool)")
            link.tap()
            waitFor("conversation.agentIdentity")
        }
    }

    func testALaunchWithNoAgentFinishedOrInFlightIsAStepThatOpens() {
        launch("-demo", "idle", "-session", rateLimiterReview)
        _ = recordedLinkRow("delegate")
        let launches = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "transcript.call.delegate."))
        // The launch that finished without naming its agent and the one
        // still in flight are both steps, and neither is a link.
        XCTAssertEqual(launches.count, 2)
        XCTAssertFalse(first("transcript.go.agent").exists)
        let identifiers = launches.allElementsBoundByIndex.map(\.identifier)
        shot("agent-inflight-step")
        for identifier in identifiers {
            let call = element(identifier)
            _ = visibleTranscriptAction(identifier, searchEarlier: true)
            let step = waitFor(call.buttons["transcript.step"])
            XCTAssertEqual(step.frame.height, slot, accuracy: 1)
            step.tap()
            // It opens in place, as any step.
            waitFor(call.descendants(matching: .any)["transcript.step.evidence"])
        }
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

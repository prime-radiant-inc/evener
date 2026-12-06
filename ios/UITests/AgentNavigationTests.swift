import XCTest

final class AgentNavigationTests: EvenerUITestCase {
    func testTappingAReportBodyOpensTheSameChildAsItsLaunch() {
        launch("-demo", "idle", "-session", "working")
        let transcript = waitFor("transcript")
        let report = element("transcript.agentReport")
        let header = element("transcript.card")
        func canTapReportBody() -> Bool {
            guard report.exists, header.exists else { return false }
            let y = header.frame.maxY + 9
            return y > app.navigationBars.firstMatch.frame.maxY && y < min(report.frame.maxY, element("dock.field").frame.minY)
        }
        for _ in 0..<12 where !canTapReportBody() { transcript.swipeDown() }
        XCTAssertTrue(canTapReportBody())
        let body = report.coordinate(withNormalizedOffset: .zero).withOffset(
            CGVector(dx: 18, dy: header.frame.maxY - report.frame.minY + 9))
        body.tap()
        waitUntilGone(report)
        let back = waitFor("BackButton")
        let fromReport = readIdentity()
        let replies = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier == %@ AND label != ''", "transcript.row.assistant"))
        let passage = waitFor(replies.firstMatch).label
        back.tap()
        let prefix = "transcript.agent."
        let launch = first(prefix)
        for _ in 0..<12 where !launch.isHittable { transcript.swipeDown() }
        let ref = String(waitFor(launch).identifier.dropFirst(prefix.count))
        self.launch("-demo", "idle", "-session", ref)
        waitFor(replies.matching(NSPredicate(format: "label == %@", passage)).firstMatch)
        XCTAssertEqual(readIdentity(), fromReport)
    }

    private func readIdentity() -> [String] {
        let title = waitFor("conversation.agentIdentity")
        title.tap()
        let name = waitFor("conversation.identity.name").label
        let parent = waitFor("conversation.identity.parent").label
        XCTAssertFalse(name.isEmpty)
        XCTAssertFalse(parent.isEmpty)
        tap("conversation.identity.close")
        waitUntilGone(element("conversation.identity.close"))
        waitUntil("the compact title shows the agent alias") { title.exists && !title.label.isEmpty && title.label != name }
        return [title.label, name, parent]
    }

    func testEachAgentInARecordedListOpensItsOwnTranscript() {
        launch("-demo", "idle", "-session", "working", "-push", "evidence:job_list")
        let choices = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "evidence.agent."))
        waitUntil("both recorded agents are available") { choices.count == 2 }
        let refs = choices.allElementsBoundByIndex.map { String($0.identifier.dropFirst("evidence.agent.".count)) }
        XCTAssertEqual(Set(refs).count, 2)
        var passages: [String] = []
        let replies = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier == %@ AND label != ''", "transcript.row.assistant"))
        for ref in refs {
            tap("evidence.agent." + ref)
            passages.append(waitFor(replies.firstMatch).label)
            tap("BackButton")
            waitFor("evidence.agent." + ref)
        }
        XCTAssertNotEqual(passages.first, passages.last)
        for (ref, passage) in zip(refs, passages) {
            launch("-demo", "idle", "-session", ref)
            waitFor(replies.matching(NSPredicate(format: "label == %@", passage)).firstMatch)
        }
    }

    func testTheShellJobInAMixedListOpensItsLogAndReturnsToTheParent() {
        launch("-demo", "idle", "-session", "working", "-push", "evidence:job_list")
        let evidence = waitFor("evidence")
        let shell = waitFor(first("evidence.job.", in: evidence))
        let agents = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "evidence.agent."))
        waitUntil("the recorded job is between the two agents") {
            guard agents.count == 2 else { return false }
            let rows = agents.allElementsBoundByIndex
            return rows[0].frame.minY < shell.frame.minY && shell.frame.minY < rows[1].frame.minY
        }
        // The whole row is an action, including the space beyond a short title.
        shell.coordinate(withNormalizedOffset: CGVector(dx: 0.92, dy: 0.5)).tap()
        XCTAssertEqual(waitFor("jobLog.command").label, "go vet ./...")
        tap("BackButton")
        waitFor(shell)
        let recorded = element("evidence.recordedResult")
        for _ in 0..<6 where !recorded.isHittable { evidence.swipeUp() }
        waitFor(recorded).tap()
        let total = element("tool.field.total")
        for _ in 0..<6 where !total.exists { evidence.swipeUp() }
        waitFor(total)
        tap("BackButton")
        waitFor("transcript")
        waitUntilGone(evidence)
    }
}

import XCTest

/// Uses the installed app's saved pairing. The caller supplies an existing
/// session ref, an exact accessibility identifier, and a recorded fact.
@MainActor
final class LiveObjectTapsTests: XCTestCase {
    func testFile() throws {
        let (app, id, expected) = try open("FILE")
        try tap(id, in: app, scroll: element("transcript", in: app), towardHistory: true)
        try verify("file.contents", in: app, contains: expected)
        let name = String(id.split(separator: ".").dropFirst(3).joined(separator: "."))
        try verify("file.contents", in: app, contains: name)
    }

    func testJob() throws {
        let (app, id, expected) = try open("JOB", evidence: "job_list")
        try tap(id, in: app, leading: true)
        try verify("jobLog.command", in: app, contains: expected)
    }

    func testAgent() throws {
        let (app, id, expected) = try open("AGENT", evidence: "job_list")
        try tap(id, in: app, leading: true)
        try tap("conversation.agentIdentity", in: app)
        try verify("conversation.identity.name", in: app, contains: expected)
    }

    func testWatch() throws {
        let (app, id, expected) = try open("WATCH", evidence: "job_watch")
        try tap(id, in: app)
        try verify("overview.watch.detail", in: app, contains: expected)
    }

    private func open(_ kind: String, evidence: String? = nil) throws -> (XCUIApplication, String, String) {
        let environment = ProcessInfo.processInfo.environment
        func value(_ name: String) -> String? {
            environment[name] ?? environment["TEST_RUNNER_" + name]
        }
        try XCTSkipUnless(value("EVENER_LIVE_TESTS") == "1", "Live object checks are opt-in.")
        let key = "EVENER_LIVE_\(kind)_"
        guard let ref = value(key + "SESSION"), ref.contains(":"),
              let id = value(key + "ID"), !id.isEmpty,
              let expected = value(key + "EXPECT"), !expected.isEmpty
        else { throw XCTSkip("Provide \(key)SESSION, ID, and EXPECT.") }
        continueAfterFailure = false
        let app = XCUIApplication()
        app.launchArguments = ["-session", ref] + (evidence.map { ["-push", "evidence:\($0)"] } ?? [])
        app.launch()
        _ = try require(evidence == nil ? "transcript" : "evidence", in: app)
        return (app, id, expected)
    }

    private func element(_ id: String, in container: XCUIElement) -> XCUIElement {
        container.descendants(matching: .any).matching(identifier: id).firstMatch
    }

    private func require(_ id: String, in app: XCUIApplication) throws -> XCUIElement {
        let target = element(id, in: app)
        return try XCTUnwrap(target.waitForExistence(timeout: 20) ? target : nil, "Missing \(id)")
    }

    private func tap(_ id: String, in app: XCUIApplication, scroll: XCUIElement? = nil,
                     towardHistory: Bool = false, leading: Bool = false) throws {
        let target = element(id, in: app)
        let surface = scroll ?? app
        for _ in 0..<12 {
            if target.exists && target.isHittable {
                if leading {
                    target.coordinate(withNormalizedOffset: CGVector(dx: 0.15, dy: 0.5)).tap()
                } else {
                    target.tap()
                }
                return
            }
            if towardHistory { surface.swipeDown() } else { surface.swipeUp() }
        }
        XCTFail("Could not reach \(id)")
    }

    private func verify(_ id: String, in app: XCUIApplication, contains expected: String) throws {
        let destination = try require(id, in: app)
        let alternatives = expected.split(separator: "|").map(String.init)
        let predicate = NSPredicate { _, _ in
            MainActor.assumeIsolated {
                let values = [destination.label] + destination.descendants(matching: .any).allElementsBoundByIndex.map(\.label)
                return alternatives.contains { expected in values.contains { $0.localizedCaseInsensitiveContains(expected) } }
            }
        }
        let observed = XCTWaiter().wait(for: [XCTNSPredicateExpectation(predicate: predicate, object: nil)], timeout: 15)
        XCTAssertEqual(observed, .completed, "The expected data did not appear in \(id).")
    }
}

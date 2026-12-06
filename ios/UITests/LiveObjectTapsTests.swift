import XCTest

/// Uses the installed app's saved pairing. The caller supplies an existing
/// session ref, an exact accessibility identifier, and a recorded fact.
@MainActor
final class LiveObjectTapsTests: XCTestCase {
    func testFile() throws {
        let (app, id, expected) = try open("FILE")
        try tap(id, in: app, scroll: element("transcript", in: app), towardHistory: true)
        let name = String(id.split(separator: ".").dropFirst(3).joined(separator: "."))
        try wait(in: app, for: "The file navigation title did not match the selected filename.") {
            app.navigationBars.matching(identifier: name).firstMatch.exists
                || app.navigationBars.staticTexts.matching(identifier: name).firstMatch.exists
        }
        _ = try require("file.contents", in: app)
        try wait(in: app, for: "The selected file did not display the expected contents.") {
            let matches = app.descendants(matching: .any).matching(identifier: "file.contents").allElementsBoundByIndex
            let fileScroll = app.scrollViews.containing(.any, identifier: "file.contents").firstMatch
            let rendered = fileScroll.exists ? fileScroll.descendants(matching: .any).allElementsBoundByIndex : []
            return self.matches(expected, in: matches + rendered)
        }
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
        if !target.waitForExistence(timeout: 20) { try fail("Missing \(id)", in: app) }
        return target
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
        try fail("Could not reach \(id)", in: app)
    }

    private func verify(_ id: String, in app: XCUIApplication, contains expected: String) throws {
        let destination = try require(id, in: app)
        try wait(in: app, for: "The expected data did not appear in \(id).") {
            self.matches(expected, in: [destination] + destination.descendants(matching: .any).allElementsBoundByIndex)
        }
    }

    private func matches(_ expected: String, in elements: [XCUIElement]) -> Bool {
        let alternatives = expected.split(separator: "|").map(String.init)
        return elements.contains { element in
            let actual = [element.label, element.value as? String ?? ""]
            return alternatives.contains { expected in actual.contains { $0.localizedCaseInsensitiveContains(expected) } }
        }
    }

    private func wait(in app: XCUIApplication, for message: String, until condition: @escaping @MainActor () -> Bool) throws {
        let predicate = NSPredicate { _, _ in
            MainActor.assumeIsolated { condition() }
        }
        let observed = XCTWaiter().wait(for: [XCTNSPredicateExpectation(predicate: predicate, object: nil)], timeout: 15)
        if observed != .completed { try fail(message, in: app) }
    }

    private func fail(_ message: String, in app: XCUIApplication) throws -> Never {
        let tree = XCTAttachment(string: app.debugDescription)
        tree.name = "Accessibility tree"
        tree.lifetime = .keepAlways
        add(tree)
        let screenshot = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
        screenshot.name = "Live check screenshot"
        screenshot.lifetime = .keepAlways
        add(screenshot)
        throw LiveMismatch(message: message)
    }

    private struct LiveMismatch: LocalizedError {
        let message: String
        var errorDescription: String? { message }
    }
}

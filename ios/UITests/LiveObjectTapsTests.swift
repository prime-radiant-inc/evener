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

    func testDeepSessionSearch() throws {
        try XCTSkipUnless(liveValue("EVENER_LIVE_TESTS") == "1", "Live search checks are opt-in.")
        guard let ref = liveValue("EVENER_LIVE_SEARCH_SESSION"), ref.contains(":"),
            let query = liveValue("EVENER_LIVE_SEARCH_QUERY"), !query.isEmpty,
            let expected = liveValue("EVENER_LIVE_SEARCH_EXPECT"), !expected.isEmpty
        else { throw XCTSkip("Provide the live search session, query, and expected message excerpt.") }
        continueAfterFailure = false
        let app = XCUIApplication()
        // Establish that ordinary opening does not put the old message on screen.
        app.launchArguments = ["-session", ref]
        app.launch()
        let transcript = app.descendants(matching: .any).matching(identifier: "transcript").firstMatch
        XCTAssertTrue(transcript.waitForExistence(timeout: 30))
        let message = visibleText(expected, in: transcript)
        XCTAssertFalse(isVisible(message, in: transcript))
        let compareLatest = liveValue("EVENER_LIVE_SEARCH_CHECK_NEIGHBORS") == "1"
        let checkingWindow = liveValue("EVENER_LIVE_SEARCH_CAPTURE_PRIVATE") == "1"
        let latestText = compareLatest ? transcript.staticTexts.allElementsBoundByIndex
            .filter { isVisible($0, in: transcript) && $0.label.count > 35 }.suffix(5).map(\.label) : []
        app.terminate()

        app.launchArguments = checkingWindow ? ["-board-hit-diagnostics"] : []
        app.launch()
        let board = app.descendants(matching: .any).matching(identifier: "board.title").firstMatch
        XCTAssertTrue(board.waitForExistence(timeout: 30))
        let field = app.searchFields.firstMatch
        if !field.exists {
            let newSession = app.descendants(matching: .any).matching(identifier: "board.newSession").firstMatch
            XCTAssertTrue(newSession.waitForExistence(timeout: 20))
            let bars = [app.navigationBars, app.toolbars].map {
                $0.containing(.button, identifier: "board.newSession").firstMatch
            }
            let bar = bars.first(where: \.exists) ?? bars[0]
            bar.buttons.matching(NSPredicate(format: "identifier == ''")).firstMatch.tap()
        }
        XCTAssertTrue(field.waitForExistence(timeout: 20))
        field.tap()
        field.typeText(query)
        let results = app.descendants(matching: .any).matching(identifier: "board.search.results").firstMatch
        let result = results.descendants(matching: .any).matching(
            NSPredicate(format: "identifier == %@ AND label CONTAINS[c] %@", "board.search.row.\(ref)", query)).firstMatch
        XCTAssertTrue(result.waitForExistence(timeout: 30))
        let tappedAt = ProcessInfo.processInfo.systemUptime
        result.tap()
        let located = app.descendants(matching: .any).matching(identifier: "transcript.locatedHistory.latest").firstMatch
        let unavailable = app.descendants(matching: .any).matching(identifier: "transcript.find.boardHit").firstMatch
        let landed = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
            MainActor.assumeIsolated { self.isVisible(message, in: transcript) || unavailable.exists }
        }, object: nil)
        let outcome = XCTWaiter().wait(for: [landed], timeout: checkingWindow ? 25 : 150)
        let elapsed = ProcessInfo.processInfo.systemUptime - tappedAt
        let visible = outcome == .completed && isVisible(message, in: transcript)
        if checkingWindow {
            let screenshot = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
            screenshot.name = "Private indexed-window diagnostic"
            screenshot.lifetime = .keepAlways
            add(screenshot)
            print("Located window visible: \(located.exists); matching AX node exists: \(message.exists); unavailable: \(unavailable.exists); seeking: \(app.descendants(matching: .any).matching(identifier: "transcript.searchHit.seeking").firstMatch.exists)")
            if unavailable.exists, let value = unavailable.value as? String,
               value.range(of: #"^[a-z-]+$"#, options: .regularExpression) != nil {
                print("Indexed window diagnostic: \(value)")
            }
        }
        print("Indexed message visibility: \(visible ? "reached" : "unconfirmed") after \(elapsed.formatted(.number.precision(.fractionLength(1)))) seconds")
        XCTAssertTrue(visible, "The exact indexed message did not become visible.")
        if compareLatest {
            guard let earlier = liveValue("EVENER_LIVE_SEARCH_EARLIER"), !earlier.isEmpty
            else { throw XCTSkip("Provide an adjacent recorded excerpt to check paging.") }
            XCTAssertTrue(located.exists)
            let neighbor = visibleText(earlier, in: transcript)
            XCTAssertFalse(isVisible(neighbor, in: transcript))
            let older = app.descendants(matching: .any).matching(identifier: "transcript.locatedHistory.earlier").firstMatch
            XCTAssertTrue(older.exists && older.isEnabled)
            older.tap()
            for _ in 0..<8 where !isVisible(neighbor, in: transcript) { transcript.swipeDown() }
            XCTAssertTrue(isVisible(neighbor, in: transcript), "Earlier did not reveal the verified adjacent page.")
            let latest = app.descendants(matching: .any).matching(identifier: "transcript.locatedHistory.latest").firstMatch
            XCTAssertTrue(latest.exists)
            latest.tap()
            XCTAssertFalse(located.exists)
            if !latestText.isEmpty {
                let original = XCTNSPredicateExpectation(predicate: NSPredicate { _, _ in
                    MainActor.assumeIsolated {
                        latestText.contains { self.isVisible(self.visibleText($0, in: transcript), in: transcript) }
                    }
                }, object: nil)
                XCTAssertEqual(XCTWaiter().wait(for: [original], timeout: 20), .completed)
            }
        }
    }

    private func visibleText(_ phrase: String, in transcript: XCUIElement) -> XCUIElement {
        transcript.descendants(matching: .any).matching(NSPredicate(
            format: "label CONTAINS[c] %@ AND (elementType == %d OR identifier IN %@)",
            phrase, XCUIElement.ElementType.staticText.rawValue,
            ["transcript.row.user", "transcript.row.assistant"]
        )).firstMatch
    }

    private func isVisible(_ message: XCUIElement, in transcript: XCUIElement) -> Bool {
        guard transcript.exists, message.exists, !message.frame.isEmpty else { return false }
        return transcript.frame.contains(CGPoint(x: message.frame.midX, y: message.frame.midY))
    }

    private func liveValue(_ name: String) -> String? {
        let environment = ProcessInfo.processInfo.environment
        return environment[name] ?? environment["TEST_RUNNER_" + name]
    }

    private func open(_ kind: String, evidence: String? = nil) throws -> (XCUIApplication, String, String) {
        try XCTSkipUnless(liveValue("EVENER_LIVE_TESTS") == "1", "Live object checks are opt-in.")
        let key = "EVENER_LIVE_\(kind)_"
        guard let ref = liveValue(key + "SESSION"), ref.contains(":"),
              let id = liveValue(key + "ID"), !id.isEmpty,
              let expected = liveValue(key + "EXPECT"), !expected.isEmpty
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

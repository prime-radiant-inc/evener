import XCTest

/// The frame an element had at the last look, and for how many looks it has
/// held, for a wait that needs it to hold still.
@MainActor
final class LastFrame {
    var frame = CGRect.null
    var steady = 0
}

/// The base of every UI test: it launches the app with debug launch
/// arguments, finds elements by accessibility identifier, waits for them
/// without sleeping, and saves named screenshots to the Mac.
///
/// Tests find elements by identifier, never by what they say, so changing a
/// label never breaks a test. Identifiers are dotted paths, area first:
/// `board.row.<ref>`, `dock.send`, `sheet.settings.done`. ios/README.md
/// lists the ones the shell and the placeholders define.
@MainActor
class EvenerUITestCase: XCTestCase {
    /// Waits until `target` has held the same frame for three looks, so a
    /// tap lands on it rather than stopping the scroll or the animation
    /// that is still moving it.
    func waitUntilStill(_ target: XCUIElement, _ what: String, file: StaticString = #filePath, line: UInt = #line) {
        let last = LastFrame()
        waitUntil(what, file: file, line: line) {
            let frame = target.frame
            last.steady = frame == last.frame ? last.steady + 1 : 0
            last.frame = frame
            return last.steady >= 2
        }
    }

    /// The app under test. `launch(_:)` starts it, and every test launches
    /// before it does anything else.
    private(set) var app: XCUIApplication!

    /// How long a wait lasts before the test fails. Long enough for a
    /// simulator on a busy Mac, short enough that a missing element fails
    /// the test rather than the run.
    static let patience: TimeInterval = 30

    override func setUp() async throws {
        continueAfterFailure = false
        // Every test starts upright, whatever an earlier one left behind:
        // a test that fails mid-rotation never turns the device back.
        XCUIDevice.shared.orientation = .portrait
    }

    // MARK: Launching

    /// Launches the app with `arguments`, ending a copy already running.
    /// `-fresh` is always passed, so nothing an earlier run left on the
    /// simulator changes what this one sees; pass `-demo` to run on the demo
    /// hub, and `-session`, `-sheet` or `-push` to open on a screen.
    func launch(_ arguments: String...) {
        app = XCUIApplication()
        app.launchArguments = ["-fresh"] + arguments
        app.launch()
    }

    /// Scrolls back to a recorded call and opens its inline details. Keep the
    /// stable call identifier so later queries cannot pick a sibling's link.
    func revealRecordedCall(_ tool: String, file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let transcript = waitFor("transcript", file: file, line: line)
        let candidate = first("transcript.call.\(tool).")
        for _ in 0..<18 where !candidate.exists { transcript.swipeDown() }
        let call = element(waitFor(candidate, file: file, line: line).identifier)
        let details = first("transcript.step.evidence", in: call)
        if !details.exists {
            _ = visibleTranscriptAction(call.identifier, searchEarlier: true, file: file, line: line)
            waitFor(call.buttons["transcript.step"].firstMatch, file: file, line: line).tap()
        }
        waitFor(details, file: file, line: line)
        return call
    }

    /// Scrolls back to a recorded call that is drawn as a row going somewhere
    /// else, as starting an agent and messaging one are, and brings it into
    /// view. Nothing opens in place.
    func recordedLinkRow(_ tool: String, file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let transcript = waitFor("transcript", file: file, line: line)
        let candidate = first("transcript.call.\(tool).")
        // The list keeps a row it has built, so the call can be there and
        // still be above the screen.
        for _ in 0..<18 where !candidate.exists || candidate.frame.maxY <= transcript.frame.minY { transcript.swipeDown() }
        let call = element(waitFor(candidate, file: file, line: line).identifier)
        _ = visibleTranscriptAction(call.identifier, searchEarlier: true, file: file, line: line)
        return call
    }

    // MARK: Finding

    /// The element with exactly this accessibility identifier, whatever kind
    /// of element it is.
    func element(_ identifier: String) -> XCUIElement {
        app.descendants(matching: .any).matching(identifier: identifier).firstMatch
    }

    /// The first element whose identifier starts with `prefix`, inside
    /// `container` when one is given: `first("board.row.")` is the Board's
    /// first row.
    func first(_ prefix: String, in container: XCUIElement? = nil) -> XCUIElement {
        (container ?? app).descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", prefix)).firstMatch
    }

    /// The first element with this identifier whose label holds `text`. For
    /// text the test itself put in, such as a message it typed.
    func element(_ identifier: String, holding text: String) -> XCUIElement {
        elements(identifier, holding: text).firstMatch
    }

    /// How many elements with this identifier hold `text` in their label.
    func count(of identifier: String, holding text: String) -> Int {
        elements(identifier, holding: text).count
    }

    private func elements(_ identifier: String, holding text: String) -> XCUIElementQuery {
        app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier == %@ AND label CONTAINS %@", identifier, text))
    }

    // MARK: Waiting

    /// Waits for `element` to exist and returns it; fails the test if it
    /// never does.
    @discardableResult
    func waitFor(
        _ element: XCUIElement, file: StaticString = #filePath, line: UInt = #line
    ) -> XCUIElement {
        XCTAssertTrue(
            element.waitForExistence(timeout: Self.patience), "never appeared: \(element)", file: file, line: line)
        return element
    }

    /// Waits for the element with `identifier` and returns it.
    @discardableResult
    func waitFor(_ identifier: String, file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        waitFor(element(identifier), file: file, line: line)
    }

    /// Waits for `element` to be gone; fails the test if it stays.
    func waitUntilGone(_ element: XCUIElement, file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertTrue(
            element.waitForNonExistence(timeout: Self.patience), "never went away: \(element)", file: file, line: line)
    }

    /// Waits until `condition` holds; fails the test, naming `what`, if it
    /// never does. For a fact no single element's existence shows.
    func waitUntil(
        _ what: String, file: StaticString = #filePath, line: UInt = #line,
        _ condition: @escaping @MainActor () -> Bool
    ) {
        // XCTest evaluates the predicate on the main thread while it waits.
        let predicate = NSPredicate { _, _ in MainActor.assumeIsolated { condition() } }
        let expectation = XCTNSPredicateExpectation(predicate: predicate, object: nil)
        let result = XCTWaiter().wait(for: [expectation], timeout: Self.patience)
        XCTAssertEqual(result, .completed, "never came true: \(what)", file: file, line: line)
    }

    // MARK: Acting

    /// Turns the device to `orientation` and waits until the app has come to
    /// rest: its window holds the same frame for three looks in a row. Until
    /// then an element's frame is mid-animation, and asking whether it can be
    /// tapped fails. A screen that does not turn (a Duo's cover) rests at
    /// once in its own shape.
    func rotate(to orientation: UIDeviceOrientation, file: StaticString = #filePath, line: UInt = #line) {
        XCUIDevice.shared.orientation = orientation
        waitUntilStill(app.windows.firstMatch, "the app came to rest after turning", file: file, line: line)
    }

    /// A hidden keyboard can remain in the accessibility tree. On the unfolded
    /// Duo its frame follows the window, while the app frame stays portrait.
    func keyboardIsVisible(_ keyboard: XCUIElement) -> Bool {
        keyboard.exists && !app.windows.firstMatch.frame.intersection(keyboard.frame).isEmpty
    }

    /// Typing can finish while the software keyboard is still sliding in.
    @discardableResult
    func waitForKeyboard() -> XCUIElement {
        let keyboard = app.keyboards.firstMatch
        waitUntil("the software keyboard is on screen") { self.keyboardIsVisible(keyboard) }
        return keyboard
    }

    /// The transcript extends under the heading, live status and composer.
    /// Start the drag in the gap between them, even with a multiline draft.
    /// Fast: a slow drag can become a touch and hold, which opens a menu or
    /// selects a word and leaves the keyboard up.
    func dismissTranscriptKeyboard() {
        let keyboard = app.keyboards.firstMatch
        guard keyboardIsVisible(keyboard) else { return }
        let transcript = waitFor("transcript")
        let frame = transcript.frame
        let bars = [element("conversation.heading"), element("conversation.status")]
        let top = bars.filter(\.exists).map(\.frame.maxY).max() ?? frame.minY
        // The question scrolls with the transcript and can fill the entire gap.
        let waiting = element("dock.waiting")
        let bottom = element("dock.question").exists ? keyboard.frame.minY
            : (waiting.exists ? waiting : waitFor("dock.composer")).frame.minY
        let start = transcript.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: frame.width * 0.45, dy: (top + bottom) / 2 - frame.minY))
        let end = keyboard.coordinate(withNormalizedOffset: CGVector(dx: 0.45, dy: 0.85))
        start.press(forDuration: 0.05, thenDragTo: end, withVelocity: .fast, thenHoldForDuration: 0.1)
        waitUntil("the keyboard has cleared the conversation") {
            !self.keyboardIsVisible(keyboard)
        }
    }

    /// Waits for the element with `identifier`, then taps it.
    func flip(_ setting: XCUIElement) {
        let toggle = setting.elementType == .switch ? setting : setting.switches.firstMatch
        toggle.coordinate(withNormalizedOffset: CGVector(dx: 0.92, dy: 0.5)).tap()
    }

    /// The transcript extends beneath the header and composer. XCTest can report
    /// a prepared row as hittable while a bar still receives the tap.
    func visibleTranscriptAction(_ identifier: String, searchEarlier: Bool = false,
                                 file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        visibleTranscriptAction(element(identifier), named: identifier, searchEarlier: searchEarlier, file: file, line: line)
    }

    /// `visibleTranscriptAction(_:)` for one element, such as a button
    /// inside one call; `identifier` names it in a failure.
    @discardableResult
    func visibleTranscriptAction(_ target: XCUIElement, named identifier: String, searchEarlier: Bool = false,
                                 file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let transcript = waitFor("transcript", file: file, line: line)
        // Where the target was before a drag toward later rows.
        var rest: CGFloat?
        for _ in 0..<22 {
            let frame = transcript.frame
            // The session's heading scrolls away while reading earlier, and
            // the navigation bar then covers the transcript's top. On a
            // Duo's cover the system's vertical bar beside the content is a
            // navigation bar too, and covers nothing.
            let navigation = app.navigationBars.allElementsBoundByIndex
                .filter { $0.exists && $0.frame.width > frame.width / 2 }
            let bars = (["conversation.heading", "conversation.status", "find.field", "find.done"]
                .map(element).filter(\.exists) + navigation).map(\.frame.maxY)
            let keyboard = app.keyboards.firstMatch
            let dock = element("dock.field")
            let top = max(frame.minY, bars.max() ?? frame.minY) + 12
            var bottom = frame.maxY
            if keyboardIsVisible(keyboard) { bottom = min(bottom, keyboard.frame.minY - 12) }
            if dock.exists { bottom = min(bottom, dock.frame.minY - 50) }
            bottom -= 12
            let center = target.exists ? target.frame.midY : nil
            if let center, center >= top && center <= bottom && target.isHittable { return target }
            // The transcript's last rows rest where its end puts them, which
            // can be a little under the reading area. One that a drag toward
            // later rows did not move can come no higher; clear of the dock,
            // it takes a tap where it is.
            if let center, let rest, abs(center - rest) < 1, target.isHittable,
               !dock.exists || target.frame.maxY < dock.frame.minY { return target }
            let earlier = center.map { $0 < top } ?? searchEarlier
            rest = earlier ? nil : center
            let distance = min(140, (bottom - top) * 0.5)
            let midpoint = (top + bottom) / 2
            let origin = transcript.coordinate(withNormalizedOffset: .zero)
            let upper = origin.withOffset(CGVector(dx: frame.width * 0.4, dy: midpoint - distance / 2 - frame.minY))
            let lower = upper.withOffset(CGVector(dx: 0, dy: distance))
            (earlier ? upper : lower).press(forDuration: 0.04, thenDragTo: earlier ? lower : upper,
                                            withVelocity: .slow, thenHoldForDuration: 0.12)
        }
        XCTFail("Transcript action never entered the reading area: \(identifier)", file: file, line: line)
        return target
    }

    /// Scroll a lazy settings form until the destination can receive a tap.
    @discardableResult
    func scrolledTo(_ identifier: String, file: StaticString = #filePath, line: UInt = #line) -> XCUIElement {
        let target = element(identifier)
        for _ in 0..<8 {
            if target.exists && target.isHittable { return target }
            app.swipeUp()
        }
        return waitFor(target, file: file, line: line)
    }

    func tap(_ identifier: String, file: StaticString = #filePath, line: UInt = #line) {
        waitFor(identifier, file: file, line: line).tap()
    }

    /// Taps the field with `identifier` and types `text` into it.
    func type(_ text: String, into identifier: String, file: StaticString = #filePath, line: UInt = #line) {
        let field = waitFor(identifier, file: file, line: line)
        field.tap()
        field.typeText(text)
    }

    /// Types `text` into the focused `field` by tapping the software
    /// keyboard's keys. `typeText` sends hardware key events, which can put
    /// the software keyboard away for a moment and move what is above it.
    func typeOnTheKeys(
        _ text: String, in field: XCUIElement, file: StaticString = #filePath, line: UInt = #line
    ) {
        let keyboard = waitForKeyboard()
        for character in text {
            keyboard.keys[String(character)].tap()
        }
        waitUntil("\(field) has the typed text", file: file, line: line) { field.value as? String == text }
    }

    /// Sends a shortcut after attaching the simulator's hardware keyboard.
    /// XCTest attaches a temporary keyboard for each key event; on a warm
    /// simulator the first event can be routed before the app's key commands
    /// reach BackBoard. An unbound Help key attaches it without changing text
    /// or focus.
    func pressShortcut(
        _ key: String, modifiers: XCUIElement.KeyModifierFlags, in element: XCUIElement? = nil
    ) {
        app.typeKey(XCUIKeyboardKey.help.rawValue, modifierFlags: [])
        (element ?? app).typeKey(key, modifierFlags: modifiers)
    }

    /// Checks that the session name is in the navigation bar itself.
    func inlineTitle(reading name: String) -> XCUIElement {
        app.navigationBars.staticTexts.matching(NSPredicate(format: "label == %@", name)).firstMatch
    }

    /// Looks sixty times at `item`, in a menu held open over a session that
    /// is streaming, and checks that every look could have been a tap. A menu
    /// that is replaced takes no tap until the new one has faded in, so a
    /// look that finds the item out of reach is a tap that would be lost.
    ///
    /// The looks prove nothing unless the session changed under the open menu,
    /// so the check fails when the conversation says the same after them as
    /// before. Call it as soon as the menu opens: the demo's turn lasts some
    /// seconds, and the session rests between turns.
    func checkStaysTappableWhileStreaming(
        _ item: XCUIElement, file: StaticString = #filePath, line: UInt = #line
    ) throws {
        let before = try streamedContent()
        XCTAssertFalse(before.isEmpty, "the conversation cannot be read under the menu", file: file, line: line)
        let looks = (0..<60).map { _ in item.isHittable }
        let after = try streamedContent()
        XCTAssertEqual(
            looks.filter { !$0 }.count, 0, "looks that found the item out of reach", file: file, line: line)
        XCTAssertTrue(
            before != after, "the session did not change while the menu was open, so the looks proved nothing",
            file: file, line: line)
    }

    /// What the transcript's rows and calls say now, in order: what a turn
    /// adds to as it streams, and nothing that changes with the clock alone.
    private func streamedContent() throws -> [String] {
        func content(of element: any XCUIElementSnapshot) -> [String] {
            let isStreamed = ["transcript.row.", "transcript.call."].contains { element.identifier.hasPrefix($0) }
            return (isStreamed ? [element.identifier + " " + element.label] : [])
                + element.children.flatMap(content)
        }
        return try content(of: element("transcript").snapshot())
    }

    // MARK: Screenshots

    /// Saves what the app shows now as `<name>.png` in the directory
    /// `ui-test.sh --shots` named, and attaches it to the test's result.
    /// Without `--shots` only the attachment is kept.
    ///
    /// In landscape the app's own screenshot comes back cut to a square of
    /// the portrait picture; pass `wholeScreen` to take the screen's instead.
    func shot(_ name: String, wholeScreen: Bool = false) {
        let screenshot = wholeScreen ? XCUIScreen.main.screenshot() : app.screenshot()
        let attachment = XCTAttachment(screenshot: screenshot)
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
        // xcodebuild hands TEST_RUNNER_EVENER_SHOTS_DIR to this runner as
        // EVENER_SHOTS_DIR, and a simulator's processes write to the Mac's
        // own disk.
        guard let directory = ProcessInfo.processInfo.environment["EVENER_SHOTS_DIR"], !directory.isEmpty else {
            return
        }
        let url = URL(fileURLWithPath: directory, isDirectory: true).appendingPathComponent("\(name).png")
        do {
            try FileManager.default.createDirectory(
                at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
            try screenshot.pngRepresentation.write(to: url)
        } catch {
            XCTFail("could not save the screenshot \(name) to \(url.path): \(error)")
        }
    }
}

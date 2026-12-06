import XCTest

/// The Board, driven on the demo hub: answering where a card lies, and
/// archiving a row.
final class BoardTests: EvenerUITestCase {
    /// The Needs-you cards on screen; a card's identifier ends in its
    /// session's ref.
    private var cards: XCUIElementQuery {
        app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH %@", "board.card.local:"))
    }

    func testAnOptionOnAQuestionCardAnswersIt() {
        launch("-demo")
        waitFor("board.section.needsYou")
        waitFor(cards.firstMatch)
        let before = cards.count

        // A card's buttons come alive once its session's thread is read.
        let option = waitFor("board.card.option")
        wait(for: option, toBe: "isEnabled == true")
        shot("board-deck")
        // A tap only chooses; Send sends.
        option.tap()
        XCTAssertTrue(option.isSelected)
        XCTAssertEqual(cards.count, before)
        shot("board-deck-chosen")
        tap("board.card.send")

        // The card leaves, and the ones behind it stay.
        wait(for: cards, toBe: "count == \(before - 1)")
        shot("board-deck-answered")
    }

    func testDraggingAcrossAQuestionCardsOptionsChoosesAndSendsNothing() {
        launch("-demo")
        let card = waitFor(card(holding: "board.card.option"))
        let identifier = card.identifier
        let options = card.descendants(matching: .any).matching(identifier: "board.card.option")
        wait(for: options.firstMatch, toBe: "isEnabled == true")
        for index in 0..<2 {
            let option = options.element(boundBy: index)
            func point(_ x: CGFloat, _ y: CGFloat) -> XCUICoordinate {
                option.coordinate(withNormalizedOffset: CGVector(dx: x, dy: y))
            }
            // Leftward, short and down: a rightward swipe is the system's.
            point(0.85, 0.5).press(forDuration: 0.05, thenDragTo: point(0.15, 0.5))
            point(0.5, 0.2).press(forDuration: 0.05, thenDragTo: point(0.5, 0.8))
        }
        shot("board-card-dragged")
        XCTAssertTrue(element(identifier).exists, "a drag answered the card")
        XCTAssertFalse(options.element(boundBy: 0).isSelected, "a drag chose an option")
        XCTAssertFalse(options.element(boundBy: 1).isSelected, "a drag chose an option")
    }

    func testARowsMenuArchivesIt() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        let identifier = row.identifier
        shot("board-idle")

        // The long press shows the row's menu, which archives as a swipe does.
        row.press(forDuration: 1.2)
        tap("board.rowAction.archive")

        waitUntilGone(element(identifier))
        shot("board-idle-archived")
    }

    func testManagingASessionRenamesTheSameBoardRow() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        let identifier = row.identifier
        row.press(forDuration: 1.2)
        tap("board.rowAction.manage")
        tap("session.settings.model")
        waitFor("session.model.option")
        tap("BackButton")
        let field = element("manage.name")
        field.scrollIntoView(in: app)
        field.tap()
        let suffix = String(UUID().uuidString.prefix(6))
        field.typeText(suffix)
        tap("manage.rename")
        waitFor(element(identifier, holding: suffix))
    }

    func testPreviewReadsTaskProgressAndNotesWithoutEnteringTheConversation() {
        launch("-demo", "idle")
        let row = element("board.row.local:c269559a2e7c03c7d327c7")
        row.scrollIntoView(in: app)
        row.press(forDuration: 1.2)
        tap("board.rowAction.preview")
        waitFor("board.preview.tasks")
        waitFor("board.preview.note.human")
        waitFor("board.preview.note.agent")
        XCTAssertFalse(element("dock.field").exists)
    }

    func testForkingFromBoardSessionSettingsOpensTheChild() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        row.press(forDuration: 1.2)
        tap("board.rowAction.manage")
        tap("session.settings.aside")
        tap("session.aside.confirm")
        tap("conversation.overview")
        tap("overview.directory.about")
        let child = element("overview.about.sessionID", holding: "sess-fork-")
        child.scrollIntoView(in: app)
        waitFor(child)
    }

    func testAQuestionDocumentOpensFromTheBoardAndBackReturnsToTheQuestion() {
        launch("-demo", "busy")
        let question = waitFor(card(holding: "board.card.option"))
        waitFor(question.links.firstMatch).tap()
        waitFor("file.contents")
        waitFor("file.save")
        waitFor(app.buttons["BackButton"].firstMatch).tap()
        waitFor("dock.question.option.0")
        XCTAssertFalse(element("dock.question.send").isEnabled)
    }

    func testASessionsTwoQuestionsAreAnsweredOnItsCard() {
        launch("-demo", "busy")
        waitFor("board.section.needsYou")
        let card = waitFor(card(holding: "board.card.option"))
        let identifier = card.identifier
        let option = card.descendants(matching: .any).matching(identifier: "board.card.option").firstMatch
        wait(for: option, toBe: "isEnabled == true")
        shot("board-two-questions-first")

        // The first question takes one answer; the card moves on to the
        // second, whose options switch on and off and are sent together.
        option.tap()
        let send = waitFor(element(identifier).descendants(matching: .any).matching(identifier: "board.card.send").firstMatch)
        XCTAssertFalse(send.isEnabled, "Send answers is live before any option is on")
        let options = element(identifier).descendants(matching: .any).matching(identifier: "board.card.option")
        options.element(boundBy: 0).tap()
        options.element(boundBy: 1).tap()
        wait(for: send, toBe: "isEnabled == true")
        shot("board-two-questions-second")
        send.tap()

        waitUntilGone(element(identifier))
        shot("board-two-questions-answered")
    }

    func testAllowOnAnApprovalCardResolvesIt() {
        launch("-demo")
        let card = waitFor(card(holding: "board.card.allow"))
        let identifier = card.identifier
        let allow = card.descendants(matching: .any).matching(identifier: "board.card.allow").firstMatch
        allow.scrollIntoView(in: app)
        wait(for: allow, toBe: "isEnabled == true")
        allow.tap()
        waitUntilGone(element(identifier))
        shot("board-approval-allowed")
    }

    func testRetryOnAFailedCardResolvesIt() {
        launch("-demo")
        let card = waitFor(card(holding: "board.card.retry"))
        let identifier = card.identifier
        let retry = card.descendants(matching: .any).matching(identifier: "board.card.retry").firstMatch
        wait(for: retry, toBe: "isEnabled == true")
        retry.tap()
        waitUntilGone(element(identifier))
        shot("board-failed-retried")
    }

    func testACardsBodyOpensItsConversation() {
        launch("-demo")
        let card = waitFor(card(holding: "board.card.retry"))
        // The card's header, well above its buttons.
        card.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.15)).tap()
        waitFor("transcript")
        shot("board-card-opened")
    }

    func testSomethingElseOpensTheConversation() {
        launch("-demo")
        let card = waitFor(card(holding: "board.card.somethingElse"))
        let somethingElse = card.descendants(matching: .any).matching(identifier: "board.card.somethingElse").firstMatch
        somethingElse.scrollIntoView(in: app)
        somethingElse.tap()
        waitFor("transcript")
    }

    func testMarkAsReadClearsARowsUnreadReply() {
        launch("-demo", "idle")
        let recent = waitFor("board.section.recent")
        waitFor(first("board.row.", in: recent))
        // The first row whose menu offers Mark as read has an unread reply.
        let rows = recent.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "board.row."))
        var unread: String?
        for index in 0..<min(rows.count, 6) {
            let row = rows.element(boundBy: index)
            row.press(forDuration: 1.2)
            if element("board.rowAction.markRead").waitForExistence(timeout: 2) {
                unread = row.identifier
                break
            }
            // A tap at the leading edge, beside the menu, closes it. The
            // trailing edge can be the system's own bar, which does not.
            app.coordinate(withNormalizedOffset: CGVector(dx: 0.03, dy: 0.2)).tap()
            waitUntilGone(element("board.rowAction.archive"))
        }
        guard let unread else { return XCTFail("no row in Recent has an unread reply") }
        tap("board.rowAction.markRead")
        waitUntilGone(element("board.rowAction.markRead"))

        // Read now, so its menu no longer offers it.
        element(unread).press(forDuration: 1.2)
        waitFor("board.rowAction.archive")
        XCTAssertFalse(element("board.rowAction.markRead").exists, "a row marked read still offers Mark as read")
    }

    func testASwipeArchivesARow() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        let identifier = row.identifier
        row.swipeLeft()
        tap("board.rowAction.archive")
        waitUntilGone(element(identifier))
    }

    func testAProjectOpensToItsSessions() {
        launch("-demo", "idle")
        let project = first("board.project.")
        for _ in 0..<12 where !project.isHittable { app.swipeUp() }
        waitFor(project).tap()
        // Sessions read on demand land under the project.
        waitFor(first("board.row.", in: element("board.section.projects")))
        shot("board-project-open")
    }

    func testWorkingShortcutOpensASessionBeyondTheDeck() {
        launch("-demo")
        waitFor("board.section.needsYou")
        let menu = element("board.jump.menu")
        if menu.isHittable { menu.tap() }
        tap("board.jump.working")
        let working = waitFor("board.section.working")
        let row = waitFor(first("board.row.", in: working))
        wait(for: row, toBe: "isHittable == true")
        row.tap()
        waitFor("transcript")
    }

    func testAnEmptyHubInvitesANewSession() {
        launch("-demo", "empty")
        waitFor("board.invitation")
        shot("board-empty")
        tap("board.invitation.newSession")
        waitFor("newSession.prompt")
    }

    func testSearchKeepsEveryCharacterTyped() {
        launch("-demo")
        waitFor("board.section.needsYou")
        let field = openSearch()
        // Typed a word at a time, with the pauses a person makes, so each
        // answer lands while the person is still typing.
        let query = "Stream invoice exports instead of buffering them"
        for word in query.split(separator: " ", omittingEmptySubsequences: false).enumerated() {
            field.typeText((word.offset == 0 ? "" : " ") + word.element)
            RunLoop.current.run(until: Date(timeIntervalSinceNow: 0.4))
        }
        waitFor("board.search.results")
        shot("board-search-typed")
        XCTAssertEqual(field.value as? String, query, "the search field lost what was typed")
        waitFor(first("board.search.row.", in: element("board.search.results")))
    }

    func testProjectSearchAfterBrowsingArchivedProjects() {
        launch("-demo", "idle")
        let options = element("board.projects.options")
        for _ in 0..<12 where !options.isHittable { app.swipeUp() }
        waitFor(options).tap()
        // UIKit exposes the single-host picker as a collection of three
        // buttons in catalog order. Its menu rows have no app identifiers.
        let menu = waitFor(app.collectionViews.firstMatch)
        XCTAssertEqual(menu.cells.count, 3)
        menu.cells.element(boundBy: 2).buttons.firstMatch.tap()
        waitFor("board.projects.empty")

        let field = openSearch()
        field.typeText("/Users/demo/src/harbor")
        let results = waitFor("board.search.results")
        waitFor(results.descendants(matching: .any).matching(identifier: "board.project.proj-7f3a91c2e0").firstMatch).tap()
        let row = waitFor(first("board.row.", in: results))
        row.tap()
        waitFor("transcript")
    }

    func testAnArchivedSessionIsStillFoundBySearch() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        let identifier = row.identifier
        let ref = String(identifier.dropFirst("board.row.".count))
        row.swipeLeft()
        tap("board.rowAction.archive")
        waitUntilGone(element(identifier))

        // The hub's search matches a session's id, the part of its ref after
        // the source.
        let id = String(ref.split(separator: ":").last ?? "")
        openSearch().typeText(id)
        waitFor("board.search.row.\(ref)")
        shot("board-search-archived")
    }

    /// Opens the Board's search and returns its field.
    private func openSearch() -> XCUIElement {
        let field = app.searchFields.firstMatch
        if !field.exists {
            // The system's own search button takes no identifier: it is the
            // one button without one in the bar that holds the Board's
            // buttons, a navigation bar or, where the system moves them, the
            // vertical bar.
            waitFor("board.newSession")
            let bars = [app.navigationBars, app.toolbars].map {
                $0.containing(.button, identifier: "board.newSession").firstMatch
            }
            let bar = bars.first(where: \.exists) ?? bars[0]
            bar.buttons.matching(NSPredicate(format: "identifier == ''")).firstMatch.tap()
        }
        waitFor(field).tap()
        return field
    }

    /// The Needs-you card that holds an element with `identifier`.
    private func card(holding identifier: String) -> XCUIElement {
        cards.containing(.any, identifier: identifier).firstMatch
    }

    private func wait(
        for object: Any, toBe condition: String, file: StaticString = #filePath, line: UInt = #line
    ) {
        let expectation = XCTNSPredicateExpectation(predicate: NSPredicate(format: condition), object: object)
        XCTAssertEqual(
            XCTWaiter().wait(for: [expectation], timeout: Self.patience), .completed,
            "never became \(condition): \(object)", file: file, line: line)
    }
}

extension XCUIElement {
    /// Swipes `app` up until this element can be tapped.
    @MainActor
    fileprivate func scrollIntoView(in app: XCUIApplication) {
        for _ in 0..<8 where !isHittable { app.swipeUp(velocity: .slow) }
    }
}

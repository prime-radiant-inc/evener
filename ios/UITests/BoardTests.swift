import XCTest

/// Board navigation and session actions on the demo hub.
final class BoardTests: EvenerUITestCase {
    /// The Needs-you cards on screen; a card's identifier ends in its
    /// session's ref.
    private var cards: XCUIElementQuery {
        app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH %@", "board.card.local:"))
    }

    /// The Board offers notifications once, above Needs you, while iOS has
    /// not asked; the offer asks, and a dismissal is kept.
    func testTheNotificationOfferAsksOnceAndCanBeDismissed() {
        launch("-demo", "-notifications", "undetermined")
        let offer = waitFor("board.notificationOffer")
        let needsYou = waitFor("board.section.needsYou")
        XCTAssertFalse(
            needsYou.descendants(matching: .any).matching(identifier: "board.notificationOffer").firstMatch.exists,
            "the offer is part of Needs you")
        XCTAssertLessThanOrEqual(offer.frame.maxY, needsYou.frame.minY)
        shot("board-notification-offer")
        tap("board.notificationOffer.allow")
        waitUntilGone(offer)

        launch("-demo", "-notifications", "undetermined")
        tap("board.notificationOffer.dismiss")
        waitUntilGone(element("board.notificationOffer"))
        // Settings still offers to ask, once the person wants to.
        tap("board.settings")
        tap("settings.notifications")
        waitFor("settings.notifications.allow")
        tap("BackButton")
        tap("sheet.settings.done")
        XCTAssertFalse(element("board.notificationOffer").exists)

        launch("-demo", "-notifications", "allowed")
        waitFor(first("board.card.local:"))
        XCTAssertFalse(element("board.notificationOffer").exists)
    }

    func testBoardLiveOrderKeepsTheSelectedChoice() {
        launch("-demo")
        tap("board.liveOrder")
        let menu = waitFor(app.collectionViews.firstMatch)
        let choices = (0..<2).map { menu.cells.element(boundBy: $0).buttons.firstMatch }
        XCTAssertEqual(choices.map(\.isSelected), [true, false])
        choices[1].tap()
        waitUntilGone(menu)
        tap("board.liveOrder")
        waitFor(menu)
        XCTAssertEqual(choices.map(\.isSelected), [false, true])
        shot("harbor-live-order")
        choices[0].tap()
    }

    func testQuestionRowOpensItsConversation() {
        launch("-demo", "busy")
        let question = waitFor("board.needsYou.question")
        let row = waitFor(first("board.row.", in: question))
        XCTAssertFalse(question.links.firstMatch.exists)
        row.tap()
        waitFor("dock.question.option.0")
    }

    /// In Needs you a session waiting on the person is a row; only a failure,
    /// which has Retry to press, is a card.
    func testNeedsYouKeepsACardOnlyForAFailure() {
        launch("-demo", "busy")
        let needsYou = waitFor("board.section.needsYou")
        waitFor(first("board.row.", in: waitFor(first("board.needsYou.question", in: needsYou))))
        waitFor(first("board.row.", in: waitFor(first("board.needsYou.approval", in: needsYou))))
        waitFor(first("board.card.local:", in: needsYou))
        shot("board-needs-you-rows")

        let deckCards = needsYou.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "board.card.local:"))
        XCTAssertGreaterThan(deckCards.count, 0)
        for index in 0..<deckCards.count {
            let card = deckCards.element(boundBy: index)
            XCTAssertTrue(
                card.descendants(matching: .any).matching(identifier: "board.card.retry").firstMatch.exists,
                "\(card.identifier) is a card with nothing to press")
        }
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
        tap("board.rowAction.info")
        tap("overview.info.model")
        waitFor("session.model.option")
        tap("BackButton")
        tap("overview.info.name")
        let suffix = String(UUID().uuidString.prefix(6))
        type(suffix, into: "overview.info.name.editor")
        tap("overview.info.name.done")
        waitFor(element("overview.info.name", holding: suffix))
        tap("sheet.overview.done")
        waitFor(element(identifier, holding: suffix))
        XCTAssertFalse(element("transcript").exists)
    }

    func testBoardRowOpensItsConversationDirectly() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        row.tap()
        waitFor("dock.field")
    }

    /// The app saves every Recent session while the Board is up, so one never
    /// opened shows its conversation without the loading state.
    func testANeverOpenedSessionPaintsAtOnce() {
        launch("-demo", "idle")
        let recent = waitFor("board.section.recent")
        let rows = recent.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH %@", "board.row."))
        waitUntil("several recent sessions are listed") { rows.count >= 2 }
        rows.element(boundBy: rows.count - 1).tap()
        XCTAssertTrue(first("transcript.row.").waitForExistence(timeout: 1), "the saved conversation painted")
        XCTAssertFalse(element("transcript.loading").exists)
        XCTAssertFalse(element("transcript.uncached").exists)
    }

    func testCreatingAndRemovingAPinKeepsSessionInfoOpen() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        row.press(forDuration: 1.2)
        tap("board.rowAction.info")
        XCTAssertFalse(element("overview.info.section.editor").exists)
        tap("overview.info.pin")
        tap("overview.info.pin.new")
        let name = "Review " + String(UUID().uuidString.prefix(6))
        // Return clears the keyboard that covers the submit button on the Duo cover.
        type(name + "\n", into: "overview.info.section.editor")
        tap("overview.info.section.submit")
        waitFor(element("overview.info.pin", holding: name))
        tap("overview.info.pin")
        tap("overview.info.pin.unpin")
        waitUntilGone(element("overview.info.pin", holding: name))
        waitFor("sheet.overview.done")
    }

    func testForkingFromBoardSessionInfoOpensTheChild() {
        launch("-demo", "idle")
        let row = waitFor(first("board.row.", in: waitFor("board.section.recent")))
        row.press(forDuration: 1.2)
        tap("board.rowAction.info")
        let actions = element("overview.info.actions")
        actions.scrollIntoView(in: app)
        waitFor(actions).tap()
        tap("overview.info.action.aside")
        tap("session.aside.confirm")
        tap("conversation.overview")
        tap("conversation.overview.details")
        tap("overview.directory.info")
        let technical = element("overview.info.technical")
        technical.scrollIntoView(in: app)
        waitFor(technical).tap()
        let child = element("overview.info.sessionID", holding: "sess-fork-")
        child.scrollIntoView(in: app)
        waitFor(child)
    }


    func testApprovalRowOpensTheSessionWithItsDecisionStillPending() {
        // The person must be able to scroll the decision out of sight, so the
        // conversation has to be taller than the screen while its approval
        // card still fits on it. At the first accessibility text size the
        // demo's approval conversation is both.
        launch("-demo", "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.accessibilityMedium.rawValue)
        let approval = first("board.needsYou.approval", in: waitFor("board.section.needsYou"))
        approval.scrollIntoView(in: app)
        let summary = first("board.row.", in: waitFor(approval))
        let sessionID = String(waitFor(summary).identifier.split(separator: ":").last ?? "")
        XCTAssertFalse(sessionID.isEmpty)
        summary.scrollIntoView(in: app)
        XCTAssertFalse(element("board.card.allow").exists)
        XCTAssertFalse(element("board.card.deny").exists)
        let rowLabel = summary.label
        shot("board-approval")
        summary.tap()
        let allow = element("transcript.approval.allow")
        let jump = element("transcript.jumpToApproval")
        waitUntil("the approval decision is in view") { allow.isHittable && !jump.exists }
        shot("board-approval-opened")
        // The card sets break opportunities between a path's parts.
        let target = waitFor("transcript.approval.target").label.replacingOccurrences(of: "\u{200B}", with: "")
        let fileName = (target as NSString).lastPathComponent
        XCTAssertFalse(fileName.isEmpty)
        XCTAssertTrue(rowLabel.contains(fileName))
        // The conversation is only a little taller than the screen, and one
        // flick can coast short of taking the whole decision with it, so
        // scroll back as the person would until it has gone.
        let transcript = waitFor("transcript")
        for _ in 0..<3 where !jump.exists { transcript.swipeDown() }
        waitUntil("the decision has scrolled out of reach") { !allow.isHittable && jump.isHittable }

        returnToBoard()
        summary.scrollIntoView(in: app)
        waitFor(summary)
        summary.tap()
        waitUntil("the pending decision is immediately reachable") {
            allow.isHittable && !jump.exists
        }
        tap("conversation.overview")
        tap("conversation.overview.details")
        tap("overview.directory.info")
        let technical = element("overview.info.technical")
        technical.scrollIntoView(in: app)
        waitFor(technical).tap()
        let session = element("overview.info.sessionID", holding: sessionID)
        session.scrollIntoView(in: app)
        waitFor(session)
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
        // VoiceOver finds one element that opens the session, and Retry.
        XCTAssertEqual(card.buttons.count, 2, "the card's body is more than one element")
        // The card's header, well above its buttons.
        card.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.15)).tap()
        waitFor("transcript")
        shot("board-card-opened")

        // The reason, at the leading end of Retry's line, opens it too.
        launch("-demo")
        let again = waitFor(self.card(holding: "board.card.retry"))
        again.coordinate(withNormalizedOffset: CGVector(dx: 0.15, dy: 0.85)).tap()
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
        openDemoProjects()
        waitFor(first("board.project.")).tap()
        _ = firstProjectSession()
        shot("board-project-open")
    }

    /// A project can open at the bottom edge before its lazy rows are onscreen.
    private func firstProjectSession() -> XCUIElement {
        let row = first("board.row.", in: waitFor("board.section.projects"))
        row.scrollIntoView(in: app)
        waitFor(row)
        wait(for: row, toBe: "isHittable == true")
        return row
    }

    func testProjectLaunchOpensNewSessionWithItsProject() {
        launch("-demo", "idle")
        let launch = element("board.projectLaunch.proj-7f3a91c2e0")
        launch.scrollIntoView(in: app)
        waitFor(launch).tap()
        waitFor("newSession.project")
        shot("board-project-launch")
    }

    func testArchivedProjectSessionsUnfoldInlineAndOpenTheTranscript() {
        launch("-demo", "idle")
        let project = element("board.project.proj-7f3a91c2e0")
        project.scrollIntoView(in: app)
        waitFor(project).tap()
        let row = firstProjectSession()
        let ref = String(row.identifier.dropFirst("board.row.".count))
        row.press(forDuration: 1.2)
        tap("board.rowAction.archive")
        let fold = element("board.project.archive")
        fold.scrollIntoView(in: app)
        waitFor(fold).tap()
        let archived = element("board.archive.row.\(ref)")
        archived.scrollIntoView(in: app)
        waitFor(archived)
        let bucket = element("board.archive.bucket")
        XCTAssertTrue(bucket.exists)
        bucket.tap()
        waitUntilGone(archived)
        bucket.tap()
        waitFor(archived)
        XCTAssertTrue(fold.exists)
        shot("board-archive-inline")
        archived.tap()
        waitFor("transcript")
    }

    func testFilteringKeepsOnlyTheChosenSessionsUntilCleared() {
        launch("-demo", "steady-bands")
        let working = waitFor(first("board.row.", in: waitFor("board.section.working"))).identifier
        let waiting = waitFor(first("board.row.", in: waitFor("board.section.waiting"))).identifier
        let all = waitFor("board.filter.all")
        XCTAssertTrue(all.isSelected)
        checkFilterTargets()
        shot("board-filters")

        let filter = waitFor("board.filter.working")
        for _ in 0..<2 {
            filter.tap()
            XCTAssertTrue(filter.isSelected)
            XCTAssertFalse(all.isSelected)
            XCTAssertTrue(element(working).exists)
            XCTAssertFalse(element(waiting).exists)
            for section in ["needsYou", "recent", "projects"] {
                XCTAssertFalse(element("board.section.\(section)").exists)
            }
        }
        shot("board-working-filter")
        tap("board.filter.waiting")
        XCTAssertFalse(element(working).exists)
        waitFor(waiting).tap()
        waitFor("transcript")
        returnToBoard()
        XCTAssertTrue(waitFor("board.filter.waiting").isSelected)
        XCTAssertTrue(element(waiting).exists)
        XCTAssertFalse(element(working).exists)

        tap("board.filter.needsYou")
        waitFor("board.needsYou.question")
        XCTAssertFalse(element(waiting).exists)
        all.tap()
        XCTAssertTrue(all.isSelected)
        XCTAssertTrue(element(working).exists)
        XCTAssertTrue(element(waiting).exists)
        XCTAssertTrue(element("board.section.projects").exists)
    }

    func testSearchFindsASessionOutsideTheFilterAndClearingRestoresIt() {
        launch("-demo", "steady-bands")
        let waiting = waitFor(first("board.row.", in: waitFor("board.section.waiting"))).identifier
        let ref = String(waiting.dropFirst("board.row.".count))
        tap("board.filter.working")
        XCTAssertFalse(element(waiting).exists)
        let field = openSearch()
        field.typeText(String(ref.split(separator: ":").last ?? ""))
        waitFor("board.search.row.\(ref)")
        field.buttons.firstMatch.tap()
        XCTAssertTrue(waitFor("board.filter.working").isSelected)
        XCTAssertTrue(element("board.section.working").exists)
        XCTAssertFalse(element(waiting).exists)
    }

    func testAnEmptyFilterKeepsNewSessionAvailable() {
        launch("-demo", "idle")
        tap("board.filter.working")
        waitFor("board.filter.empty")
        XCTAssertFalse(first("board.row.").exists)
        XCTAssertFalse(element("board.section.projects").exists)
        tap("board.newSession")
        waitFor("newSession.prompt")
    }

    private func checkFilterTargets() {
        let masthead = waitFor("board.title").frame.union(waitFor("board.liveOrder").frame)
        XCTAssertEqual(waitFor("board.filter.all").frame.minX, masthead.minX, accuracy: 1)
        XCTAssertEqual(waitFor("board.filter.idle").frame.maxX, masthead.maxX, accuracy: 1)
        for status in ["all", "needsYou", "working", "waiting", "idle"] {
            let filter = waitFor("board.filter.\(status)")
            filter.scrollIntoView(in: app)
            XCTAssertTrue(filter.isHittable)
            XCTAssertGreaterThanOrEqual(filter.frame.width, 44)
            XCTAssertGreaterThanOrEqual(filter.frame.height, 44)
            XCTAssertFalse((filter.value as? String ?? "").isEmpty)
        }
    }

    func testLargeTextKeepsEveryFilterAndTheLastSessionReachableOnReturn() {
        launch("-demo", "idle", "-UIPreferredContentSizeCategoryName", UIContentSizeCategory.accessibilityExtraExtraExtraLarge.rawValue)
        checkFilterTargets()
        shot("board-filters-largest")
        tap("board.filter.idle")
        let recent = waitFor("board.section.recent")
        let rows = recent.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH %@", "board.row."))
        waitUntil("the idle sessions are listed") { rows.count > 1 }
        // The lazy stack only exposes the rows near the viewport. Reach
        // the end of the section before asking for its last session.
        let first = rows.firstMatch.identifier
        for _ in 0..<8 {
            app.swipeUp(velocity: .fast)
            waitUntilStill(recent, "the idle section has stopped moving")
            if recent.frame.maxY <= app.frame.maxY { break }
        }
        XCTAssertLessThanOrEqual(recent.frame.maxY, app.frame.maxY)
        let last = element(rows.element(boundBy: rows.count - 1).identifier)
        XCTAssertNotEqual(first, last.identifier)
        XCTAssertTrue(last.isHittable)
        // Back restores the top bar hidden by the swipe. Keep the same
        // sessions in view even though their screen coordinates change.
        func visibleSessions() -> [String] {
            let screen = app.frame
            return rows.allElementsBoundByIndex.filter { screen.contains($0.frame) }.map(\.identifier)
        }
        let before = visibleSessions()
        XCTAssertEqual(before.last, last.identifier)
        shot("board-idle-largest")
        last.tap()
        waitFor("transcript")
        returnToBoard()
        XCTAssertTrue(waitFor("board.filter.idle").isSelected)
        XCTAssertTrue(last.isHittable)
        XCTAssertLessThanOrEqual(last.frame.maxY, app.frame.maxY)
        shot("board-idle-returned-largest")
        XCTAssertEqual(visibleSessions(), before)
    }

    private func returnToBoard() {
        tap("BackButton")
        let title = waitFor("board.title")
        waitUntilGone(element("transcript"))
        waitUntilStill(title, "the Board came to rest")
    }

    func testAnEmptyHubInvitesANewSession() {
        launch("-demo", "empty")
        waitFor("board.invitation")
        shot("board-empty")
        tap("board.invitation.newSession")
        waitFor("newSession.prompt")
    }

    func testSearchShowsTheLostConnectionAlongsideLocalProjectMatches() {
        launch("-reach", "lost")
        let project = element("board.project.proj-7f3a91c2e0")
        project.scrollIntoView(in: app)
        waitFor(project)
        let row = first("board.row.", in: element("board.section.recent"))
        for _ in 0..<6 where !(row.exists && row.isHittable) { app.swipeDown() }
        waitFor(row).tap()
        waitFor("transcript")
        returnToBoard()
        waitFor("connection.line")

        openSearch().typeText("harbor")
        let results = waitFor("board.search.results")
        waitFor(first("board.project.", in: results))
        let cue = waitFor("connection.line")
        XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "connection.line").count, 1)
        XCTAssertTrue(app.frame.contains(cue.frame))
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

    private func openDemoProjects() {
        launch("-demo", "idle")
        waitFor("board.title")
        element("board.projects.options").scrollIntoView(in: app)
        waitUntilStill(waitFor("board.projects.options"), "the project section has stopped moving")
    }

    func testProjectSearchAfterBrowsingArchivedProjects() {
        openDemoProjects()
        tap("board.projects.options")
        // UIKit exposes the menu as one collection whose first two cells
        // are the catalog picker's rows, in catalog order, ahead of the
        // session-order picker's. Menu picker rows carry no app identifiers.
        let menu = waitFor(app.collectionViews.firstMatch)
        shot("board-project-menu")
        XCTAssertEqual(menu.cells.buttons.count, 4, "one host has two catalogs and two session orders")
        let catalog = (0..<2).map { menu.cells.element(boundBy: $0).buttons.firstMatch }
        XCTAssertEqual(catalog.map(\.isSelected), [true, false],
                       "the menu's first two rows are not the catalog picker's, with Projects chosen")
        catalog[1].tap()
        waitFor("board.projects.empty")
        rotate(to: .landscapeLeft)
        let empty = element("board.projects.empty")
        if !empty.exists || !empty.isHittable { app.scrollViews["board"].swipeUp() }
        wait(for: empty, toBe: "isHittable == true")
        shot("board-archived-turned")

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

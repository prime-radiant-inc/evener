import XCTest

/// The Settings sheet, and the screens the shell shows when the app cannot
/// talk to its hub.
final class SettingsTests: EvenerUITestCase {
    func testReviewingAnotherChannelKeepsTheInstalledBuild() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.hubUpdates")
        let update = waitFor("hubUpdates.installAndRestart")
        let details = scrolledTo("hubUpdates.details")
        XCTAssertLessThan(update.frame.minY, details.frame.minY)
        XCTAssertFalse(element("hubUpdates.location").exists)
        details.tap()
        scrolledTo("hubUpdates.location")
        app.swipeDown()
        tap("hubUpdates.details")
        tap("hubUpdates.install")
        waitFor("hubUpdates.pending")
        waitFor("hubUpdates.channel").buttons.element(boundBy: 1).tap()
        let alternate = waitFor("hubUpdates.alternate")
        XCTAssertFalse(update.exists)
        XCTAssertTrue(waitFor("hubUpdates.restart").isHittable)
        shot("hub-updates-staged")
        alternate.tap()
        XCTAssertTrue(waitFor("hubUpdates.installAndRestart").isHittable)
        tap("hubUpdates.alternate")
        tap("hubUpdates.restart")
        tap("hubUpdates.confirmRestart")
        waitFor("hubUpdates.installAndRestart")
        XCTAssertFalse(element("hubUpdates.pending").exists)
    }

    func testSwitchingHostViewsDoesNotOpenAReview() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.hosts")
        let modes = waitFor("hosts.mode").buttons
        modes.element(boundBy: 1).tap()
        XCTAssertTrue(waitFor("hosts.emptyUpdates").exists)
        XCTAssertFalse(element("hosts.deploy").exists)
        modes.element(boundBy: 0).tap()
        XCTAssertTrue(waitFor("hosts.empty").exists)
    }

    func testHubDetailsShowsTheControllersAgentDefinitions() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.hubDetails")
        waitFor("hubDetails.agent.explorer")
        waitFor("hubDetails.agent.subagent")
        tap("hubDetails.updates")
        waitFor("hubUpdates.installAndRestart")
    }

    func testClearDownloadedHistoryRequiresTheStorageConfirmation() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.storage.clear").tap()
        tap("settings.storage.confirmClear")
        waitFor("settings.storage.cleared")
    }

    func testMCPConfigFilePickerSavesTheHostPath() throws {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.mcp")
        tap("settings.launchField.mcpConfigs")
        flip(waitFor("settings.launchField.inherit"))
        tap("settings.launchField.browse")
        tap("hostPath.entry.src")
        tap("hostPath.entry.harbor")
        tap("hostPath.entry.config")
        tap("hostPath.entry.mcp.json")
        let path = try XCTUnwrap(waitFor("settings.launchField.value").value as? String)
        XCTAssertTrue(path.hasSuffix("/config/mcp.json"))
        tap("settings.launchField.save")
        tap("settings.launchField.mcpConfigs")
        XCTAssertEqual(waitFor("settings.launchField.value").value as? String, path)
    }

    func testVerbositySelectionSurvivesClosingSettings() {
        launch("-demo", "-sheet", "settings")
        tap("settings.verbosity")
        let chat = waitFor("settings.verbosity.chat")
        let full = waitFor("settings.verbosity.full")
        full.tap()
        waitUntil("the full preset is selected") { full.isSelected }
        tap("BackButton")
        tap("sheet.settings.done")
        tap("board.settings")
        tap("settings.verbosity")
        XCTAssertTrue(full.isSelected)
        chat.tap()
        waitUntil("the chat preset is selected") { chat.isSelected }
        shot("transcript-verbosity")
    }

    func testPhoneOverrideAndSyncedTranscriptDefaultsStayIndependent() {
        launch("-demo", "-sheet", "settings")
        tap("settings.verbosity")
        let scope = waitFor("verbosity.scope")
        let choices = scope.buttons
        tap("settings.verbosity.full")
        choices.element(boundBy: 1).tap()
        let chat = waitFor("settings.verbosity.chat")
        chat.tap()
        tap("verbosity.save")
        waitUntilGone(element("verbosity.save"))
        choices.element(boundBy: 2).tap()
        XCTAssertTrue(waitFor("settings.verbosity.tools").isSelected)
        choices.element(boundBy: 0).tap()
        XCTAssertTrue(waitFor("settings.verbosity.full").isSelected)
        tap("verbosity.follow")
        waitUntil("the phone follows the synced mobile setting") { chat.isSelected }
    }

    func testCodeCanGrowIndependentlyAndReturnToThePhoneSize() {
        launch("-demo", "-sheet", "settings")
        tap("settings.appearance")
        let code = waitFor("appearance.preview.code")
        let prose = waitFor("appearance.preview.prose")
        let startingHeight = code.frame.height
        let proseHeight = prose.frame.height
        waitFor("appearance.codeSize").buttons.element(boundBy: 1).tap()
        waitUntil("the code sample grows") { code.frame.height > startingHeight }
        XCTAssertEqual(prose.frame.height, proseHeight, accuracy: 1)
        if !element("appearance.systemSizes").isHittable { app.swipeUp() }
        tap("appearance.systemSizes")
        waitUntil("code follows the phone's size again") {
            abs(code.frame.height - startingHeight) < 1
        }
        app.swipeDown()
        let decrease = waitFor("appearance.textSize").buttons.element(boundBy: 0)
        for _ in 0..<3 { decrease.tap() }
        waitUntil("the smallest reading size fits more transcript text") {
            prose.frame.height < proseHeight * 0.8
        }
        shot("appearance-smallest")
    }

    func testInlineServerReopensWithItsCommandOnTheSelectedHost() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.mcp")
        tap("settings.launchField.mcps")
        flip(waitFor("settings.launchField.inherit"))
        tap("settings.mcp.add")
        type("build-notes", into: "settings.mcp.name")
        type("/usr/local/bin/notes", into: "settings.mcp.command")
        tap("settings.launchField.save")
        tap("settings.launchField.mcps")
        XCTAssertEqual(waitFor("settings.mcp.name").value as? String, "build-notes")
        XCTAssertEqual(waitFor("settings.mcp.command").value as? String, "/usr/local/bin/notes")
    }

    func testAgentInstructionsAreSavedOnTheSelectedHost() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.instructions")
        let editor = waitFor("settings.instructions.text")
        editor.tap()
        let addition = " Preserve the changelog."
        editor.typeText(addition)
        tap("settings.instructions.save")
        waitUntil("the hub accepts the edit") { !self.element("settings.instructions.save").isEnabled }
        tap("BackButton")
        tap("settings.instructions")
        waitUntil("the document reopens with the saved edit") {
            (self.element("settings.instructions.text").value as? String)?.contains(addition) == true
        }
    }

    func testAnInstalledMarketplacePluginCanBeDisabled() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.administration").tap()
        tap("settings.plugins")
        tap("plugins.marketplace.harbor")
        tap("plugins.catalog.trace-review")
        tap("plugins.install")
        let enabled = waitFor("plugins.enabled")
        let original = enabled.value as? String
        flip(enabled)
        waitUntil("the installed plugin is disabled") { enabled.value as? String != original }
        waitFor("plugins.remove")
    }

    func testTheSwitchesFlipAndStayFlipped() {
        launch("-demo", "-sheet", "settings", "-notifications", "allowed")
        let openAtUnread = waitFor("settings.openAtUnread")
        shot("settings-demo")
        let unreadBefore = openAtUnread.value as? String
        flip(openAtUnread)
        XCTAssertNotEqual(openAtUnread.value as? String, unreadBefore)
        tap("settings.notifications")
        let toggles = [
            "settings.needsYouAlerts", "settings.failureAlerts", "settings.stopAlerts", "settings.holdAlerts",
            "settings.alertHaptics",
        ]
        let before = toggles.map { waitFor($0).value as? String }
        for id in toggles { flip(waitFor(id)) }
        shot("settings-switches-flipped")

        // Closing and opening the sheet again shows the settings as set.
        tap("BackButton")
        tap("sheet.settings.done")
        waitUntilGone(element("settings.openAtUnread"))
        tap("board.settings")
        XCTAssertNotEqual(waitFor("settings.openAtUnread").value as? String, unreadBefore)
        tap("settings.notifications")
        for (id, old) in zip(toggles, before) { XCTAssertNotEqual(waitFor(id).value as? String, old) }
    }

    /// The notification settings say where iOS stands: a way to ask while
    /// the person has not been asked, nothing once they allowed, and the way
    /// to iOS Settings once they said no.
    func testNotificationSettingsFollowThePermission() {
        launch("-demo", "-sheet", "settings", "-notifications", "undetermined")
        tap("settings.notifications")
        tap("settings.notifications.allow")
        waitUntilGone(element("settings.notifications.allow"))
        XCTAssertFalse(element("settings.notifications.denied").exists)

        launch("-demo", "-sheet", "settings", "-notifications", "undetermined")
        tap("settings.notifications")
        let stops = waitFor("settings.stopAlerts")
        shot("settings-notifications-undetermined")
        // Turning a notification on is what asks.
        flip(stops)
        waitUntilGone(element("settings.notifications.allow"))

        launch("-demo", "-sheet", "settings", "-notifications", "allowed")
        tap("settings.notifications")
        waitFor("settings.stopAlerts")
        XCTAssertFalse(element("settings.notifications.allow").exists)
        XCTAssertFalse(element("settings.notifications.denied").exists)
        shot("settings-notifications-allowed")

        launch("-demo", "-sheet", "settings", "-notifications", "denied")
        tap("settings.notifications")
        waitFor("settings.notifications.denied")
        XCTAssertTrue(waitFor("settings.notifications.openSystemSettings").isHittable)
        XCTAssertFalse(element("settings.notifications.allow").exists)
        shot("settings-notifications-denied")
    }

    func testTheHubInUseIsDescribed() {
        launch("-demo", "-sheet", "settings")
        waitFor("settings.hub")
        waitFor("settings.hub.reach")
        // The demo has answered the handshake, so its version is known.
        XCTAssertTrue(scrolledTo("settings.hub.version").isHittable)
        XCTAssertFalse(element("settings.hub.address").exists)
        XCTAssertTrue(scrolledTo("settings.leaveDemo").isHittable)
    }

    func testAHubThatDoesNotAnswerIsDescribedWithItsAddress() {
        launch("-reach", "unreachable", "-sheet", "settings")
        waitFor("settings.hub")
        XCTAssertTrue(scrolledTo("settings.hub.address").isHittable)
        // It never answered, so there is no version to show.
        XCTAssertFalse(element("settings.hub.version").exists)
        XCTAssertFalse(element("settings.leaveDemo").exists)
        shot("settings-unreachable-hub")
    }

    func testTheHubsListOpensFromSettings() {
        launch("-demo", "-sheet", "settings")
        let hubs = waitFor("settings.hubs")
        let selectedHub = waitFor("settings.hub")
        XCTAssertLessThan(hubs.frame.maxY, selectedHub.frame.minY)
        shot("settings-hub-scope")
        hubs.tap()
        waitFor("hubs.add")
        shot("settings-hubs")
        tap("BackButton")
        scrolledTo("settings.administration").tap()
        waitFor("settings.hubDetails")
    }

    func testLeavingTheDemoReturnsToFirstRun() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.leaveDemo").tap()
        waitFor("pairing.scan")
        XCTAssertFalse(element("sheet.settings").exists)
    }

    func testEveryAcknowledgementOpensItsLicense() {
        launch("-demo", "-sheet", "settings")
        let acknowledgements = scrolledTo("settings.acknowledgements")
        shot("settings-about")
        acknowledgements.tap()
        let list = waitFor("settings.acknowledgements.list")
        shot("settings-acknowledgements")

        let rows = list.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH %@", "settings.acknowledgement."))
        let identifiers = Set(rows.allElementsBoundByIndex.map(\.identifier))
        XCTAssertEqual(identifiers.count, 5)
        for identifier in identifiers.sorted() {
            tap(identifier)
            waitFor("settings.license")
            shot("settings-license-\(identifier.split(separator: ".").last ?? "")")
            goBack()
            waitFor("settings.acknowledgements.list")
        }
    }

    func testALicenseScrollsToItsEnd() {
        launch("-demo", "-sheet", "settings")
        scrolledTo("settings.acknowledgements").tap()
        tap("settings.acknowledgement.swift-markdown")
        let license = waitFor("settings.license")
        let end = element("settings.license.end")
        // The page opens at its start, far from the last words of the terms.
        XCTAssertFalse(end.exists && end.isHittable)
        var swipes = 0
        while !(end.exists && end.isHittable), swipes < 20 {
            license.swipeUp()
            swipes += 1
        }
        XCTAssertTrue(end.exists && end.isHittable)
        shot("settings-license-end")
    }

    func testSettingsInLandscape() {
        launch("-demo", "-sheet", "settings")
        waitFor("settings.openAtUnread")
        rotateToLandscape()
        defer { XCUIDevice.shared.orientation = .portrait }
        waitFor("settings.openAtUnread")
        XCTAssertTrue(element("sheet.settings.done").isHittable)
        shot("settings-landscape", wholeScreen: true)
    }

    // MARK: When the app cannot talk to its hub

    func testARefusedCredentialOffersToPairAgain() {
        launch("-reach", "refused")
        waitFor("takeover.credentialRefused")
        shot("takeover-refused")
        tap("takeover.pairAgain")
        waitFor("pairing.scan")
        shot("takeover-refused-pairing")
    }

    func testAHubThatNeedsAnUpdateSaysSoAndOffersNothingToTap() {
        launch("-reach", "hub-update")
        waitFor("takeover.hubNeedsUpdate")
        // The app checks again by itself; there is no button to do it.
        XCTAssertFalse(element("takeover.pairAgain").exists)
        shot("takeover-hub-update")
    }

    func testAnAppThatNeedsAnUpdateSaysSo() {
        launch("-reach", "app-update")
        waitFor("takeover.appNeedsUpdate")
        XCTAssertFalse(element("takeover.pairAgain").exists)
        shot("takeover-app-update")
    }

    func testAHubThatDoesNotAnswerLeavesTheBoardInPlace() {
        launch("-reach", "unreachable")
        func checkMasthead() {
            let cue = waitFor("connection.line")
            let title = waitFor("board.title")
            let order = waitFor("board.liveOrder")
            XCTAssertEqual(app.descendants(matching: .any).matching(identifier: "connection.line").count, 1)
            XCTAssertFalse(title.frame.intersects(order.frame))
            XCTAssertGreaterThanOrEqual(cue.frame.minY, title.frame.maxY)
            XCTAssertLessThan(cue.frame.minY - title.frame.maxY, title.frame.height)
            XCTAssertTrue(title.isHittable)
            XCTAssertTrue(order.isHittable)
        }
        checkMasthead()
        XCTAssertFalse(first("takeover.").exists)
        shot("connection-line")
        rotateToLandscape()
        defer { XCUIDevice.shared.orientation = .portrait }
        checkMasthead()
        shot("connection-line-landscape", wholeScreen: true)
        tap("board.title")
        // UIKit drops menu action identifiers. This hub is the only saved one.
        let menu = waitFor(app.collectionViews.firstMatch)
        XCTAssertEqual(menu.cells.buttons.count, 1)
        menu.cells.buttons.firstMatch.tap()
        waitFor("pairing.sheet.cancel")
    }

    /// Turns the device to landscape. On iPhone Duo's cover the window
    /// reports no change of shape to wait on, so callers wait for an element
    /// of the rotated screen instead.
    private func rotateToLandscape() {
        XCUIDevice.shared.orientation = .landscapeLeft
    }

    /// Goes back from a license with the system's edge swipe, which works
    /// wherever the system has put the back button, including iPhone Duo's
    /// vertical bar. The swipe starts at the license page's own leading
    /// edge: on the Duo's cover the sheet stands in from the screen's edge.
    private func goBack() {
        let page = element("settings.license")
        let edge = page.coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 0.5)).withOffset(CGVector(dx: 4, dy: 0))
        edge.press(forDuration: 0.05, thenDragTo: page.coordinate(withNormalizedOffset: CGVector(dx: 0.9, dy: 0.5)))
    }

}

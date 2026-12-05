import XCTest

/// Pairing's first run and the hubs list, tapped through.
final class PairingTests: EvenerUITestCase {
    func testHubRemovalOffersBothKeepingAndRemovingThePairing() {
        var remaining: [Int] = []
        for index in 0..<2 {
            launch("-screen", "hubs", "-pairingState", "removing")
            let alert = waitFor(app.alerts.firstMatch)
            XCTAssertEqual(alert.buttons.count, 2)
            alert.buttons.element(boundBy: index).tap()
            waitUntilGone(alert)
            waitFor("hubs.add")
            let pairings = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "hubs.pairing."))
            remaining.append(pairings.count)
        }
        XCTAssertEqual(remaining.sorted(), [2, 3])
    }

    func testFirstRunExploresWithoutAHub() {
        launch()
        waitFor("pairing.scan")
        shot("pairing-first-run")

        tap("pairing.explore")

        // The demo hub's Board, with sessions on it.
        waitFor("board.title")
        waitFor(first("board.row."))
        XCTAssertFalse(element("pairing.scan").exists)
        shot("pairing-explored")
    }

    func testTheAddressSheetOpensAndIsDismissed() {
        launch()
        tap("pairing.enterAddress")
        waitFor("pairing.address.field")
        waitFor("pairing.address.token")
        shot("pairing-address")

        tap("pairing.address.cancel")

        waitUntilGone(element("pairing.address.field"))
        // First run is as it was, ready to try again.
        XCTAssertTrue(waitFor("pairing.enterAddress").isHittable)
    }

    func testTheHubsListAddsAHubThroughTheAddressSheet() {
        launch("-demo", "-sheet", "settings")
        tap("settings.hubs")
        tap("hubs.add")
        waitFor("pairing.scan")
        shot("hubs-add")

        tap("pairing.enterAddress")
        waitFor("pairing.address.field")
        tap("pairing.address.cancel")
        waitUntilGone(element("pairing.address.field"))

        tap("pairing.sheet.cancel")
        waitUntilGone(element("pairing.scan"))
        // Back on the hubs list, with the demo still running behind it.
        waitFor("hubs.add")
        shot("hubs-list")
    }
}

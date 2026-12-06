import XCTest

final class HubMaintenanceUITests: EvenerUITestCase {
    func testInstallsTheDemoBuildThenRestartsToApplyIt() {
        openMaintenance("settings.hubUpdates")
        reveal("hubUpdates.install").tap()
        reveal("hubUpdates.pending")
        reveal("hubUpdates.restart").tap()
        tap("hubUpdates.confirmRestart")
        reveal("hubUpdates.current", direction: .down)
        XCTAssertFalse(element("hubUpdates.pending").exists)
    }

    func testSafeRetirementRemovesOnlyTheSelectedIdleProcess() {
        launch("-demo", "idle", "-sheet", "settings")
        waitFor("sheet.settings")
        reveal("settings.administration").tap()
        reveal("settings.residents").tap()
        let row = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "residents.row.")).firstMatch
        waitFor(row).tap()
        reveal("residents.retire").tap()
        reveal("residents.gone", direction: .down)
    }

    private func openMaintenance(_ id: String) {
        launch("-demo", "-sheet", "settings")
        waitFor("sheet.settings")
        reveal("settings.administration").tap()
        reveal(id).tap()
    }

    private enum Swipe { case up, down }

    @discardableResult private func reveal(_ id: String, direction: Swipe = .up) -> XCUIElement {
        let target = element(id)
        for _ in 0..<8 {
            if target.exists && target.isHittable { return target }
            if direction == .up { app.swipeUp() } else { app.swipeDown() }
        }
        return waitFor(target)
    }
}

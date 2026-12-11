import XCTest

/// iOS's own notifications, end to end: the busy demo raises an event while
/// the app is not in front, iOS shows its notification, and tapping it
/// opens that session.
final class NotificationTests: EvenerUITestCase {
    private let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")

    func testANotificationRaisedWhileTheAppIsNotInFrontOpensItsSession() throws {
        launch("-demo", "busy", "-sheet", "settings")
        tap("settings.notifications")
        waitFor("settings.needsYouAlerts")
        if element("settings.notifications.denied").exists {
            throw XCTSkip("iOS does not allow Evener's notifications on this simulator.")
        }
        // Where iOS has not asked yet, Settings asks.
        if element("settings.notifications.allow").exists {
            tap("settings.notifications.allow")
            let prompt = springboard.alerts.firstMatch
            if prompt.waitForExistence(timeout: 10) {
                // The prompt's buttons are Don't Allow, then Allow.
                prompt.buttons.element(boundBy: 1).tap()
            }
            waitUntilGone(element("settings.notifications.allow"))
        }
        // The busy demo's working sessions stop again and again.
        flip(waitFor("settings.stopAlerts"))
        tap("BackButton")
        tap("sheet.settings.done")
        waitFor("board.section.needsYou")

        // Control Center over the app leaves it running, not in front.
        let corner = app.coordinate(withNormalizedOffset: CGVector(dx: 0.95, dy: 0.002))
        corner.press(forDuration: 0.1, thenDragTo: app.coordinate(withNormalizedOffset: CGVector(dx: 0.95, dy: 0.6)))
        shot("control-center-open", wholeScreen: true)

        // A busy demo session stops, fails or asks within a few minutes;
        // the notification is found by the demo session's title.
        let titles = ["retry budget", "invoice exports", "daily rollups", "API reference"]
        let notification = springboard.descendants(matching: .any).matching(NSCompoundPredicate(
            orPredicateWithSubpredicates: titles.map { NSPredicate(format: "label CONTAINS[c] %@", $0) })).firstMatch
        XCTAssertTrue(notification.waitForExistence(timeout: 240), "no notification arrived")
        shot("notification-delivered", wholeScreen: true)
        notification.tap()

        waitFor("conversation.heading")
        shot("notification-opened")
    }
}

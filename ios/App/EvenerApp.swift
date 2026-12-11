import EvenerUI
import SwiftUI
import UserNotifications

@main
struct EvenerApp: App {
    @UIApplicationDelegateAdaptor(KeyboardCommandDelegate.self) private var keyboardCommands
    // Made with the app, before it finishes launching, so a tap on a
    // notification that launches it is not lost.
    private let notifications = SystemNotifications(center: .current())

    var body: some Scene {
        WindowGroup {
            EvenerRootView(notifications: notifications)
        }
    }
}

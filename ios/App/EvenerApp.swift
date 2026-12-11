import EvenerUI
import SwiftUI
import UserNotifications

@main
struct EvenerApp: App {
    @UIApplicationDelegateAdaptor(KeyboardCommandDelegate.self) private var keyboardCommands
    // Made with the app, before it finishes launching: a tap on a
    // notification that launches it is not lost, and a background refresh
    // finds the app model's maker when iOS launches the app with no scene.
    private let launch = AppLaunch(notifications: SystemNotifications(center: .current()))

    var body: some Scene {
        WindowGroup {
            EvenerRootView(launch: launch)
        }
        // SwiftUI registers the task before launch finishes and cancels the
        // action when iOS ends the task's time.
        .backgroundTask(.appRefresh(AppLaunch.refreshIdentifier)) {
            await launch.refreshInBackground()
        }
    }
}

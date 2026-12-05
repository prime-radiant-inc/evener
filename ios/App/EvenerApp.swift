import EvenerUI
import SwiftUI

@main
struct EvenerApp: App {
    @UIApplicationDelegateAdaptor(KeyboardCommandDelegate.self) private var keyboardCommands

    var body: some Scene {
        WindowGroup {
            EvenerRootView()
        }
    }
}

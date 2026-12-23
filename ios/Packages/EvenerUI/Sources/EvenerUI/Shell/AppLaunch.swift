import BackgroundTasks
import EvenerCore
import Foundation
import os
import UIKit

/// Makes the app model once, for whichever needs it first: the scene, or
/// iOS launching the app in the background, with no scene at all, to
/// refresh. Both then share it.
@MainActor
public final class AppLaunch {
    /// The one background refresh task: the bundle identifier with
    /// `.refresh`. Info.plist permits exactly this identifier.
    public nonisolated static var refreshIdentifier: String {
        "\(Bundle.main.bundleIdentifier ?? "").refresh"
    }

    /// The soonest the next refresh is asked for. iOS decides when, and
    /// whether, it runs: from how the person uses the app, the battery and
    /// the network, and never while Background App Refresh is off.
    static let refreshInterval: TimeInterval = 15 * 60

    private nonisolated static let logger = Logger(subsystem: "com.primeradiant.evener.ios", category: "BackgroundRefresh")

    private let notifications: any SessionNotifications
    private let typing = LiteralTyping()
    private(set) var app: AppModel?

    public init(notifications: any SessionNotifications) {
        self.notifications = notifications
    }

    /// The app model, made and started the first time it is asked for, at
    /// `activity`.
    func model(at activity: SceneActivity) -> AppModel {
        if let app { return app }
        #if DEBUG
        let launch = DebugLaunch(arguments: ProcessInfo.processInfo.arguments)
        var dependencies = launch.dependencies ?? .production
        dependencies.notifications = launch.notifications ?? notifications
        let made = AppModel(dependencies: dependencies, activity: activity)
        launch.apply(to: made)
        #else
        var dependencies = AppDependencies.production
        dependencies.notifications = notifications
        let made = AppModel(dependencies: dependencies, activity: activity)
        #endif
        app = made
        // Launch is not tied to the caller's task: a scene that changes
        // phase mid-launch must not cut the launch short.
        Task { await made.start() }
        return made
    }

    /// The scene moved. Going to the background asks iOS for the next
    /// refresh.
    func sceneChanged(to activity: SceneActivity) async {
        await model(at: activity).sceneChanged(to: activity)
        guard activity == .background else { return }
        await scheduleRefresh()
        #if DEBUG
        await refreshAfterDebugDelay()
        #endif
    }

    /// iOS woke the app for a refresh: the next refresh is asked for first,
    /// so a run iOS cuts short still leaves one pending, then one background
    /// run. Cancelled when iOS ends the task.
    public func refreshInBackground() async {
        await scheduleRefresh()
        await model(at: .background).refreshInBackground()
    }

    /// Returns once the scheduler has the request: iOS may suspend the app
    /// as soon as the caller finishes.
    private func scheduleRefresh() async {
        let request = BGAppRefreshTaskRequest(identifier: Self.refreshIdentifier)
        request.earliestBeginDate = Date(timeIntervalSinceNow: Self.refreshInterval)
        // The scheduler must not be asked from the main thread. It refuses
        // in the simulator, and while Background App Refresh is off.
        await Task.detached {
            do {
                try await BGTaskScheduler.shared.submitTaskRequest(request)
            } catch {
                Self.logger.info("background refresh not scheduled: \(error.localizedDescription, privacy: .public)")
            }
        }.value
    }

    #if DEBUG
    /// With `-backgroundRefresh <seconds>`, runs the refresh iOS would run,
    /// that long after the scene goes to the background, holding the app
    /// awake for it, since the simulator never runs a background task.
    /// When iOS ends that time, the run is cancelled as an expired task is.
    private func refreshAfterDebugDelay() async {
        guard let delay = DebugLaunch(arguments: ProcessInfo.processInfo.arguments).backgroundRefreshDelay else { return }
        let run = Task {
            do { try await Task.sleep(for: .seconds(delay)) } catch { return }
            await refreshInBackground()
        }
        let application = UIApplication.shared
        let assertion = application.beginBackgroundTask(withName: "debug background refresh") { run.cancel() }
        await withTaskCancellationHandler {
            await run.value
        } onCancel: {
            run.cancel()
        }
        application.endBackgroundTask(assertion)
    }
    #endif
}

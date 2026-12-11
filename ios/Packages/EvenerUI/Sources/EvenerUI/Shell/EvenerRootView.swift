import AppWireTypes
import EvenerCore
import EvenerDesign
import HubPairing
import SwiftUI

/// The app's single root view. The app target shows this and nothing else.
///
/// It applies the theme once, owns the app model (or shows one it is given),
/// puts the model in the environment for every screen, and tells it when
/// the scene moves between the foreground and the background.
public struct EvenerRootView: View {
    @State private var app: AppModel?
    @Environment(\.scenePhase) private var scenePhase
    private let notifications: (any SessionNotifications)?

    /// A root that makes the production app model on first appearance,
    /// notifying through `notifications`.
    public init(notifications: any SessionNotifications) {
        app = nil
        self.notifications = notifications
    }

    /// A root for a model made elsewhere: a preview, or a test host.
    public init(app: AppModel) {
        self.app = app
        notifications = nil
    }

    public var body: some View {
        ZStack {
            if let app {
                AppShell(app: app)
                    .environment(app)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Theme.paper, ignoresSafeAreaEdges: .all)
        .task(id: scenePhase) {
            await model().sceneChanged(to: SceneActivity(scenePhase))
        }
        // A debug screen stands in for all of the above, so the app model
        // is never made behind one.
        .replacedByDebugScreen()
        .evenerTheme()
        .modifier(ReadingPreferences(settings: app?.settings))
    }

    /// The app model, made and started the first time it is asked for.
    private func model() -> AppModel {
        if let app { return app }
        #if DEBUG
        let launch = DebugLaunch(arguments: ProcessInfo.processInfo.arguments)
        var dependencies = launch.dependencies ?? .production
        dependencies.notifications = launch.notifications ?? notifications
        let made = AppModel(dependencies: dependencies)
        launch.apply(to: made)
        #else
        var dependencies = AppDependencies.production
        dependencies.notifications = notifications
        let made = AppModel(dependencies: dependencies)
        #endif
        app = made
        // Launch is not tied to this view's task: a scene that changes
        // phase mid-launch must not cut the launch short.
        Task { await made.start() }
        return made
    }
}

extension SceneActivity {
    fileprivate init(_ phase: ScenePhase) {
        switch phase {
        case .active: self = .active
        case .background: self = .background
        case .inactive: self = .inactive
        @unknown default: self = .inactive
        }
    }
}

extension AppDependencies {
    /// The app as it ships: hubs in the Keychain, the active hub in user
    /// defaults, and drafts, the outbox, reading positions and settings as
    /// files in Application Support.
    @MainActor static var production: AppDependencies {
        let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        var dependencies = AppDependencies(
            credentials: KeychainHubCredentialStore(),
            keyValues: UserDefaultsKeyValueStore(),
            persistence: FilePersistence(directory: support.appending(path: "Evener", directoryHint: .isDirectory)),
            http: URLSessionHubHTTPClient(),
            client: client)
        let caches = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        dependencies.conversationCacheDirectory = caches.appending(path: "EvenerHistory", directoryHint: .isDirectory)
        return dependencies
    }

    #if DEBUG
    /// The app as a fresh install that keeps nothing: no saved hubs, and
    /// nothing read from or written to the Keychain, user defaults or disk.
    /// A UI test starts from here so that what an earlier run left on the
    /// simulator cannot change what it sees.
    @MainActor static var fresh: AppDependencies {
        AppDependencies(
            credentials: InMemoryHubCredentialStore(),
            keyValues: InMemoryKeyValueStore(),
            persistence: InMemoryPersistence(),
            http: URLSessionHubHTTPClient(),
            client: client)
    }
    #endif

    /// How this app names itself to a hub.
    private static var client: ClientInfo {
        let version = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String ?? ""
        return ClientInfo(name: "evener-ios", version: version)
    }
}

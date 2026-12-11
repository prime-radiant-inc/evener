import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Observation

/// What the app model is built from. Production passes the Keychain, user
/// defaults and files; tests pass their own.
public struct AppDependencies {
    /// The saved hubs' credentials.
    public var credentials: any HubCredentialStore
    /// The few strings kept beside the Keychain, such as which hub is active.
    public var keyValues: any KeyValueStore
    /// Drafts, the outbox, reading positions and the settings.
    public var persistence: any Persistence
    /// Disposable conversation windows, separate from drafts and the outbox.
    public var conversationCacheDirectory: URL?
    /// HTTP for pairing.
    public var http: any HubHTTPClient
    /// How this app names itself to a hub.
    public var client: ClientInfo
    /// Time for the app's own timers and each hub session.
    public var clock: any SessionClock
    /// Opens the session for a saved hub.
    public var connect: @MainActor (SavedHub, ClientInfo) throws -> HubSession
    /// Makes the demo hub "explore without a hub" runs on.
    public var makeDemo: @MainActor (DemoScenario) -> DemoHub

    public init(
        credentials: any HubCredentialStore,
        keyValues: any KeyValueStore,
        persistence: any Persistence,
        http: any HubHTTPClient,
        client: ClientInfo,
        clock: any SessionClock = SystemSessionClock()
    ) {
        self.credentials = credentials
        self.keyValues = keyValues
        self.persistence = persistence
        self.http = http
        self.client = client
        self.clock = clock
        connect = { hub, client in
            try HubSession(
                hub: hub, client: client,
                dial: URLSessionWireTransport.dialer(origin: hub.origin.root, token: hub.token),
                http: URLSessionHubHTTPClient(), clock: clock)
        }
        makeDemo = { DemoHub(scenario: $0) }
    }
}

/// Whether the app's scene is in front.
public enum SceneActivity: Hashable, Sendable {
    case active
    case inactive
    case background
}

/// A session that started needing the person while they were looking at
/// something else.
public struct SessionAlert: Identifiable, Hashable, Sendable {
    /// Counts up, so two alerts for one session are still two alerts.
    public let id: Int
    /// The Board's row for the session: its name, and why it needs the
    /// person (`state`, with the question, the approval or the failure).
    public let row: BoardRow

    public var ref: String { row.ref }
}

/// The root of the app's state.
///
/// It owns the saved hubs and, for the hub in use (a saved one, or the demo),
/// a `HubScope` holding everything scoped to that hub. A switch of hubs shuts
/// the old scope down and builds a new one. It follows the scene: the
/// background closes the connection, the foreground reconnects and every
/// store rereads, and none of that asks anything of the person.
@MainActor
@Observable
public final class AppModel {
    public let hubs: HubsStore
    /// The pairing flow behind the first screen and "Add a hub".
    public let pairing: PairingFlow
    public let router = AppRouter()
    public let settings: AppSettings

    /// The scope of the hub in use; nil while there is none, which is when
    /// the first-run screen shows.
    public private(set) var hub: HubScope?

    /// Opens a hub search result through the normal session selection.
    public func openSearchResult(ref: String, hit: SearchHit?, query: String) {
        router.open(ref)
        router.path = []
        if let conversation = hub?.conversation, conversation.ref == ref {
            if let hit { conversation.presentation.revealBoardHit(hit, query: query) }
            else {
                conversation.presentation.cancelBoardHit()
                conversation.presentation.leaveLocatedHistory()
            }
        }
    }
    /// The alert on show; it leaves by itself after `alertDuration`.
    public private(set) var alert: SessionAlert?
    /// How many alerts have been raised: it changes exactly when one
    /// arrives, which is the moment for the haptic.
    public private(set) var alertsRaised = 0

    /// How long an alert stays before it leaves by itself.
    public static let alertDuration: Duration = .seconds(5)

    @ObservationIgnored private let dependencies: AppDependencies
    @ObservationIgnored private let conversationCache: ConversationCache
    @ObservationIgnored private var demo: DemoHub?
    /// The active saved hub when the demo started. A different one since
    /// means the person paired or picked a hub, which ends the demo.
    @ObservationIgnored private var hubBeforeDemo: UUID?
    /// The demo started before the saved hubs were read, so the active one
    /// they load with is `hubBeforeDemo`, not a hub the person picked.
    @ObservationIgnored private var demoStartedBeforeHubsLoaded = false
    @ObservationIgnored private var activity = SceneActivity.active
    /// The person cleared downloaded history since the app last came to the
    /// screen from the background; no hub scope saves Board sessions until it does.
    @ObservationIgnored private var downloadsHeld = false
    @ObservationIgnored private var started = false
    @ObservationIgnored private var alertTimer: Task<Void, Never>?
    @ObservationIgnored private var nextAlertID = 0
    @ObservationIgnored private var alertEditors: Set<UUID> = []
    @ObservationIgnored private var pendingAlerts: [BoardRow] = []
    @ObservationIgnored private var keychainRetry: Task<Void, Never>?
    @ObservationIgnored private var updateRetry: Task<Void, Never>?
    /// How many times in a row the hub in use refused the handshake.
    @ObservationIgnored private var updateRetries = 0

    public init(dependencies: AppDependencies) {
        self.dependencies = dependencies
        let cache = dependencies.conversationCacheDirectory.map { ConversationCache(directory: $0) }
            ?? ConversationCache(persistence: dependencies.persistence)
        conversationCache = cache
        hubs = HubsStore(credentials: dependencies.credentials, settings: dependencies.keyValues, persistence: dependencies.persistence)
        pairing = PairingFlow(hubs: hubs, http: dependencies.http)
        settings = AppSettings(persistence: dependencies.persistence)
        hubs.purgeSavedHistory = { [weak self, persistence = dependencies.persistence] id in
            if self?.hub?.hub.id == id { self?.replaceHub(with: nil) }
            try? persistence.remove(forKey: BoardStore.snapshotKey(for: id))
            await cache.purge(hubID: id)
        }
        router.selectionChanged = { [weak self] ref in self?.hub?.show(ref) }
    }

    /// The app is running on the demo hub.
    public var isExploringDemo: Bool { hub?.isDemo == true }

    /// The name of the hub in use, as the person last named it.
    public var hubName: String? {
        guard let hub else { return nil }
        return hubs.hubs.first { $0.id == hub.hub.id }?.name ?? hub.hub.name
    }

    // MARK: Launch

    /// Reads the saved hubs and connects to the active one. Call it once, at
    /// launch.
    public func start() async {
        guard !started else { return }
        started = true
        await hubs.load()
        followHubs()
        followAlertContext()
        hubsChanged()
        retryKeychainWhileUnavailable()
    }

    /// A Keychain that cannot be read yet (a phone not unlocked since it
    /// started, say) is read again by itself until it can be.
    private func retryKeychainWhileUnavailable() {
        guard keychainRetry == nil, case .unavailable = hubs.phase else { return }
        keychainRetry = Task { [weak self, clock = dependencies.clock] in
            var failures = 0
            while !Task.isCancelled {
                failures += 1
                do { try await clock.sleep(for: RetryBackoff.delay(afterFailures: failures)) } catch { return }
                guard let self else { return }
                await self.hubs.load()
                if self.hubs.phase == .ready { break }
            }
            self?.keychainRetry = nil
        }
    }

    // MARK: The scene

    /// The scene moved between the foreground and the background.
    public func sceneChanged(to activity: SceneActivity) async {
        let previous = self.activity
        self.activity = activity
        switch activity {
        case .active:
            if previous == .background { downloadsHeld = false }
            if case .unavailable = hubs.phase { await hubs.load() }
            if let hub, hub.reach == .hubNeedsUpdate, !hub.isDemo {
                // The hub may have been updated while the app was away.
                connect(to: hub.hub, transition: .reconnect)
            } else {
                await hub?.resume()
            }
            deliverAlerts()
        case .background:
            dismissAlert()
            await hub?.suspend()
        case .inactive:
            break
        }
    }

    // MARK: The demo

    /// Runs the app on a hub that lives inside it, with no pairing.
    public func exploreDemo(_ scenario: DemoScenario = .standard) {
        let demo = dependencies.makeDemo(scenario)
        guard
            let session = try? HubSession(
                hub: demo.savedHub, client: dependencies.client, dial: demo.dialer, http: demo.http,
                clock: dependencies.clock)
        else { return }
        self.demo = demo
        hubBeforeDemo = hubs.activeHub?.id
        demoStartedBeforeHubsLoaded = hubs.phase != .ready
        // Nothing the person does in the demo is written to the phone.
        replaceHub(
            with: HubScope(
                hub: demo.savedHub, isDemo: true, session: session, persistence: InMemoryPersistence(),
                settings: settings, conversationCache: ConversationCache(persistence: InMemoryPersistence())))
    }

    /// Ends the demo: back to the active saved hub, or to first run.
    public func leaveDemo() {
        guard demo != nil else { return }
        demo = nil
        hubBeforeDemo = nil
        replaceHub(with: nil)
        hubsChanged()
    }

    // MARK: Following the saved hubs

    private func followHubs() {
        withObservationTracking {
            _ = hubs.activeHub
            _ = hubs.phase
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.hubsChanged()
                self.followHubs()
            }
        }
    }

    private func hubsChanged() {
        retryKeychainWhileUnavailable()
        let active = hubs.activeHub
        if demo != nil {
            if demoStartedBeforeHubsLoaded, hubs.phase == .ready {
                demoStartedBeforeHubsLoaded = false
                hubBeforeDemo = active?.id
            }
            guard active?.id != hubBeforeDemo, active != nil else { return }
            demo = nil
            hubBeforeDemo = nil
        }
        guard let active else {
            if hub != nil { replaceHub(with: nil) }
            return
        }
        // A rename keeps the connection; another address or token is
        // another hub as far as the connection goes.
        if let hub, hub.hub.id == active.id, hub.hub.origin == active.origin, hub.hub.token == active.token {
            return
        }
        connect(to: active)
    }

    /// The share belongs to this iPhone. Switch its destination Board while
    /// keeping the chooser and its selected incoming item on screen.
    public func chooseShareHub(_ id: UUID) {
        guard router.sheet == .sharedItems, let hub, !hub.isDemo,
              id != hub.hub.id, let saved = hubs.hubs.first(where: { $0.id == id }) else { return }
        hubs.activate(id)
        connect(to: saved, transition: .shareDestination)
    }

    private enum HubTransition { case switchHub, reconnect, shareDestination }

    private func connect(to saved: SavedHub, transition: HubTransition = .switchHub) {
        guard let session = try? dependencies.connect(saved, dependencies.client) else {
            replaceHub(with: nil)
            return
        }
        let scope = HubScope(
            hub: saved, isDemo: false, session: session, persistence: dependencies.persistence,
            settings: settings, conversationCache: conversationCache,
            retryingRefusedHandshake: transition == .reconnect && hub?.reach == .hubNeedsUpdate)
        scope.mutations.store.canWrite = { [hubs, id = saved.id] in hubs.acceptsOutboxWrites(for: id) }
        replaceHub(with: scope, transition: transition)
    }

    /// Shuts the scope in use down and puts `next` in its place. Nothing of
    /// another hub stays selected, presented or alerted.
    private func replaceHub(with next: HubScope?, transition: HubTransition = .switchHub) {
        let old = hub
        dismissAlert()
        pendingAlerts.removeAll()
        updateRetry?.cancel()
        updateRetry = nil
        if transition != .reconnect {
            router.reset(keepingShareChooser: transition == .shareDestination)
            updateRetries = 0
        }
        old?.shutDown()
        hub = next
        guard let next else { return }
        next.mutations.didResume = { [weak self, weak next] source, destination in
            guard let self, let next, self.hub === next else { return }
            router.followResume(from: source, to: destination)
            next.replaceRecentSession(source, with: destination)
        }
        // A clear covers every paired hub until the app next comes to the screen.
        if !next.isDemo {
            next.holdsDownloads = downloadsHeld
            next.downloadsCleared = { [weak self] in self?.downloadsHeld = true }
        }
        next.attentionChanged = { [weak self, weak next] rows in
            guard let self, let next, self.hub === next else { return }
            self.offerAlerts(rows)
        }
        followReach(of: next)
        // A scope that starts out as the next try of a refused handshake
        // owes another try if this one is refused too.
        reachChanged(of: next)
        if let selected = router.selectedSession { next.show(selected) }
        let background = activity == .background
        Task {
            // A hub that takes over while the app is in the background
            // connects when the app comes back.
            if background { await next.suspend() }
            await next.start()
        }
    }

    // MARK: A hub that needs an update

    private func followReach(of scope: HubScope) {
        withObservationTracking {
            _ = scope.reach
        } onChange: { [weak self, weak scope] in
            Task { @MainActor [weak self, weak scope] in
                guard let self, let scope, self.hub === scope else { return }
                self.reachChanged(of: scope)
                self.followReach(of: scope)
            }
        }
    }

    /// A handshake the hub refused is never tried again by the connection,
    /// but the hub can be updated at any moment, so the app tries again by
    /// itself, a little later each time.
    private func reachChanged(of scope: HubScope) {
        if scope.reach == .connected {
            updateRetries = 0
            deliverAlerts()
        }
        guard scope.reach == .hubNeedsUpdate, !scope.isDemo, updateRetry == nil else { return }
        updateRetries += 1
        let delay = RetryBackoff.delay(afterFailures: updateRetries)
        updateRetry = Task { [weak self, weak scope, clock = dependencies.clock] in
            do { try await clock.sleep(for: delay) } catch { return }
            guard let self, let scope, self.hub === scope else { return }
            self.updateRetry = nil
            // In the background the next try waits for the app to come back.
            guard scope.reach == .hubNeedsUpdate, self.activity != .background else { return }
            self.connect(to: scope.hub, transition: .reconnect)
        }
    }

    // MARK: Alerts

    public func setAlertEditing(_ owner: UUID, active: Bool) {
        if active { alertEditors.insert(owner) }
        else { alertEditors.remove(owner) }
        deliverAlerts()
    }

    private func followAlertContext() {
        withObservationTracking {
            _ = settings.failureAlerts
            _ = settings.questionAlerts
            _ = settings.holdAlerts
            _ = router.visibleConversation
            _ = router.sheet
            _ = router.path.last
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                self?.followAlertContext()
                self?.deliverAlerts()
            }
        }
    }

    private func offerAlerts(_ rows: [BoardRow]) {
        guard activity == .active else { return }
        for row in rows {
            pendingAlerts.removeAll { $0.ref == row.ref }
            if settings.wantsAlert(for: row.state), row.ref != router.visibleConversation {
                pendingAlerts.append(row)
            }
        }
        deliverAlerts()
    }

    private func deliverAlerts() {
        guard !pendingAlerts.isEmpty || alert != nil, activity == .active,
              let hub, hub.board.loaded, !hub.board.retained, hub.reach == .connected else { return }
        let bands = hub.board.bands
        let current = bands.needsYou
        func relevant(_ row: BoardRow) -> Bool {
            guard row.ref != router.visibleConversation, settings.wantsAlert(for: row.state) else { return false }
            if current.contains(where: { $0.ref == row.ref && $0.state == row.state }) { return true }
            return row.state == .awaitingAnswer && hub.alertBaseline.contains(row)
                && bands.working.contains { $0.ref == row.ref && $0.summary.awaitingAnswer }
        }
        pendingAlerts.removeAll { !relevant($0) }
        if let alert, !relevant(alert.row) { dismissAlert() }
        guard router.sheet == nil, alert == nil, !pendingAlerts.isEmpty else { return }
        if settings.holdAlerts {
            if !alertEditors.isEmpty { return }
            if case .document = router.path.last { return }
        }
        let next = pendingAlerts.removeFirst()
        raise(current.first(where: { $0.ref == next.ref && $0.state == next.state }) ?? next)
    }

    private func raise(_ row: BoardRow) {
        guard activity == .active else { return }
        nextAlertID += 1
        let id = nextAlertID
        alert = SessionAlert(id: id, row: row)
        alertsRaised += 1
        alertTimer?.cancel()
        alertTimer = Task { [weak self, clock = dependencies.clock] in
            do { try await clock.sleep(for: Self.alertDuration) } catch { return }
            guard let self, self.alert?.id == id else { return }
            self.alert = nil
            self.deliverAlerts()
        }
    }

    /// Opens the session an alert names, over whatever is presented.
    public func open(_ alert: SessionAlert) {
        dismissAlert()
        router.dismissSheet()
        router.open(alert.ref)
    }

    public func dismissAlert() {
        alertTimer?.cancel()
        alertTimer = nil
        if alert != nil { alert = nil }
    }
}

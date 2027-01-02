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
    /// The system's notifications; nil raises none, leaving the in-app
    /// banner.
    public var notifications: (any SessionNotifications)?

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

    /// Whether the person lets Evener notify them; nil until the system
    /// has said, and in an app without notifications.
    public private(set) var notificationPermission: NotificationPermission?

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
    @ObservationIgnored private var launching: Task<Void, Never>?
    /// Scopes of the paired hubs not in use, while a background refresh
    /// reads them.
    @ObservationIgnored private var visiting: [UUID: HubScope] = [:]
    /// The latest withdrawal of ended notifications; each waits for the one
    /// before.
    @ObservationIgnored private var reconciling: Task<Void, Never>?
    @ObservationIgnored private var alertTimer: Task<Void, Never>?
    @ObservationIgnored private var nextAlertID = 0
    @ObservationIgnored private var alertEditors: Set<UUID> = []
    @ObservationIgnored private var pendingAlerts: [BoardRow] = []
    @ObservationIgnored private var keychainRetry: Task<Void, Never>?
    @ObservationIgnored private var updateRetry: Task<Void, Never>?
    /// How many times in a row the hub in use refused the handshake.
    @ObservationIgnored private var updateRetries = 0
    /// A notification the person opened, until its hub is in use.
    @ObservationIgnored private var pendingTarget: SessionEventTarget?
    /// The count on the app's icon, as last set.
    @ObservationIgnored private var badge: Int?

    /// - Parameter activity: where the scene stands at launch. iOS launches
    ///   the app in the background, with no scene, for a background refresh.
    public init(dependencies: AppDependencies, activity: SceneActivity = .active) {
        self.dependencies = dependencies
        self.activity = activity
        let cache = dependencies.conversationCacheDirectory.map { ConversationCache(directory: $0) }
            ?? ConversationCache(persistence: dependencies.persistence)
        conversationCache = cache
        hubs = HubsStore(credentials: dependencies.credentials, settings: dependencies.keyValues, persistence: dependencies.persistence)
        pairing = PairingFlow(hubs: hubs, http: dependencies.http)
        settings = AppSettings(persistence: dependencies.persistence)
        hubs.flushLaunchDraft = { [weak self] id in
            if let hub = self?.hub, hub.hub.id == id { hub.launch.flushDraft() }
        }
        hubs.purgeSavedHistory = { [weak self, persistence = dependencies.persistence] id in
            if self?.hub?.hub.id == id { self?.replaceHub(with: nil) }
            try? persistence.remove(forKey: BoardStore.snapshotKey(for: id))
            try? persistence.remove(forKey: SessionEventTracker.key(for: id))
            self?.withdrawNotifications { SessionEventID($0)?.hub == id }
            await cache.purge(hubID: id)
        }
        // The Board and the notification record are saved by hub, so they stay
        // as they are. The old connection stops before its history is handed on.
        hubs.carrySavedHistory = { [weak self] old, new in
            if self?.hub?.hub.id == old.id { self?.replaceHub(with: nil) }
            await cache.carry(from: old, to: new)
        }
        router.selectionChanged = { [weak self] ref in self?.hub?.show(ref) }
        dependencies.notifications?.opened = { [weak self] target in self?.open(target) }
    }

    private var notifications: (any SessionNotifications)? { dependencies.notifications }

    /// The app is running on the demo hub.
    public var isExploringDemo: Bool { hub?.isDemo == true }

    /// The saved name of the hub in use, whether the hub or the person gave it.
    public var hubName: String? {
        guard let hub else { return nil }
        return hubs.hubs.first { $0.id == hub.hub.id }?.name ?? hub.hub.name
    }

    // MARK: Launch

    /// Reads the saved hubs and connects to the active one, unless the app
    /// is in the background. A second call returns once the first has.
    public func start() async {
        if launching == nil { launching = Task { await launch() } }
        await launching?.value
    }

    private func launch() async {
        started = true
        await hubs.load()
        followHubs()
        followAlertContext()
        hubsChanged()
        retryKeychainWhileUnavailable()
        await readNotificationPermission()
        openPendingTarget()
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
            endVisits()
            if previous == .background { downloadsHeld = false }
            if case .unavailable = hubs.phase { await hubs.load() }
            if !retryOutdatedHub() { await hub?.resume() }
            deliverAlerts()
            reconcileNotifications()
            await readNotificationPermission()
        case .background:
            dismissAlert()
            if let badge { notifications?.setBadge(badge) }
            await hub?.suspend()
        case .inactive:
            break
        }
    }

    // MARK: Background refresh

    /// How long one background refresh may take. iOS gives an app refresh
    /// task up to 30 seconds and may end it sooner; the rest is margin.
    public static let backgroundRefreshBudget: Duration = .seconds(20)
    /// How long each hub has, within the budget, to answer and settle its
    /// Board. A hub that does not is left for the next refresh.
    public static let backgroundSettleBound: Duration = .seconds(8)

    /// While the app is in the background, catches up with every paired hub
    /// at once, the hub in use and the others alike: each connects, its
    /// settled Board posts what changed since the app last looked and
    /// withdraws what ended, the saved conversations that need it are
    /// refreshed, and the connection closes again. Only the hub in use sets
    /// the badge, as it does in front.
    ///
    /// Returns within `backgroundRefreshBudget`, and promptly once
    /// cancelled, with every notification request handed to the system and
    /// every saved record whole. In front it does nothing: the app is live.
    public func refreshInBackground() async {
        let clock = dependencies.clock
        let deadline = clock.now() + Self.backgroundRefreshBudget
        await start()
        guard activity == .background, hubs.phase == .ready, !Task.isCancelled else { return }
        let settleBy = min(deadline, clock.now() + Self.backgroundSettleBound)
        retryOutdatedHub()
        for saved in hubs.hubs where saved.id != hub?.hub.id {
            visiting[saved.id] = visitingScope(for: saved)
        }
        let scopes = (hub.map { [$0] } ?? []) + visiting.values
        await withTaskGroup(of: Void.self) { group in
            for scope in scopes {
                group.addTask {
                    await scope.start(inBackground: true)
                    await scope.refreshInBackground(until: deadline, settleBy: settleBy)
                }
            }
        }
        endVisits()
        reconcileNotifications()
        await reconciling?.value
        await notifications?.flush()
    }

    /// A scope for a paired hub that is not in use, for one background
    /// refresh: it posts and withdraws that hub's notifications and leaves
    /// the badge to the hub in use.
    private func visitingScope(for saved: SavedHub) -> HubScope? {
        guard let session = try? dependencies.connect(saved, dependencies.client) else { return nil }
        let scope = HubScope(
            hub: saved, isDemo: false, session: session, persistence: dependencies.persistence,
            settings: settings, conversationCache: conversationCache)
        scope.mutations.store.canWrite = { [hubs, id = saved.id] in hubs.acceptsOutboxWrites(for: id) }
        followName(of: scope)
        scope.holdsDownloads = downloadsHeld
        scope.eventsChanged = { [weak self] changes, _ in
            guard let self, self.activity != .active else { return }
            self.notify(changes)
        }
        return scope
    }

    /// Shuts the visiting scopes down, ending their refresh: in front, and
    /// before one of their hubs comes into use, a hub has one scope only.
    private func endVisits() {
        let ending = visiting.values
        visiting.removeAll()
        for scope in ending { scope.shutDown() }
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
        // The demo's notifications lead nowhere once it has gone.
        reconcileNotifications()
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
            if hub.hub != active { hub.hub = active }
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

    /// Connects afresh to the hub in use when it refused this app's
    /// protocol: it may have been updated while the app was away. Out of
    /// front the scope says it is paused, and its session still holds the
    /// refusal. Whether it did.
    @discardableResult
    private func retryOutdatedHub() -> Bool {
        guard let hub, !hub.isDemo else { return false }
        let refused = if case .hubIncompatible = hub.session.connectionState { true } else { false }
        guard hub.reach == .hubNeedsUpdate || refused else { return false }
        connect(to: hub.hub, transition: .reconnect)
        return true
    }

    private func connect(to saved: SavedHub, transition: HubTransition = .switchHub) {
        // The replacement reads the same launch record during initialization.
        if hub?.hub.id == saved.id { hub?.launch.flushDraft() }
        visiting.removeValue(forKey: saved.id)?.shutDown()
        guard let session = try? dependencies.connect(saved, dependencies.client) else {
            // A notification that led here has nowhere to open.
            if pendingTarget?.hub == saved.id { pendingTarget = nil }
            replaceHub(with: nil)
            return
        }
        let scope = HubScope(
            hub: saved, isDemo: false, session: session, persistence: dependencies.persistence,
            settings: settings, conversationCache: conversationCache,
            retryingRefusedHandshake: transition == .reconnect && hub?.reach == .hubNeedsUpdate)
        if let hub, hub.hub.id == saved.id { scope.recoverDrafts(from: hub) }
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
        guard let next else {
            setBadge(0)
            return
        }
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
        next.eventsChanged = { [weak self, weak next] changes, catchingUp in
            guard let self, let next, self.hub === next else { return }
            self.sessionEventsChanged(changes, catchingUp: catchingUp, on: next)
        }
        followReach(of: next)
        followName(of: next)
        // A scope that starts out as the next try of a refused handshake
        // owes another try if this one is refused too.
        reachChanged(of: next)
        if let selected = router.selectedSession { next.show(selected) }
        // A hub that takes over while the app is in the background
        // connects when the app comes back.
        let background = activity == .background
        Task { await next.start(inBackground: background) }
        openPendingTarget()
    }

    // MARK: The hub's name

    /// The hub says its name in each handshake. The session holds the
    /// listener until the scope shuts it down.
    private func followName(of scope: HubScope) {
        _ = scope.session.listen { [weak self, weak scope] event in
            guard case .connected = event, let self, let scope,
                  let info = scope.session.initializeResult?.serverInfo
            else { return }
            let id = scope.hub.id
            // A refused save is tried again at the next handshake.
            Task { try? await self.hubs.adoptName(info.hubName, for: id) }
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
            _ = settings.needsYouAlerts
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
            return row.state == .awaitingAnswer && hub.events.holdsAwaitedReply(row.ref)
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

    // MARK: Notifications

    /// A settled Board's events: the banner while the app is in front, a
    /// notification otherwise. What the first Board after a launch or a
    /// return from the background raises happened while the app was away;
    /// a person in front of the app finds it on the Board, so it raises no
    /// banner.
    private func sessionEventsChanged(_ changes: SessionEventChanges, catchingUp: Bool, on scope: HubScope) {
        if activity == .active {
            if !changes.ended.isEmpty { notifications?.withdraw(changes.ended) }
            offerAlerts(catchingUp ? [] : changes.raised.compactMap { $0.kind == .stopped ? nil : $0.row })
        } else {
            notify(changes)
        }
        setBadge(scope.board.bands.needsYou.count)
        if catchingUp { reconcileNotifications() }
    }

    /// Withdraws the notifications of the events that ended and posts those
    /// raised whose kind the person wants.
    private func notify(_ changes: SessionEventChanges) {
        if !changes.ended.isEmpty { notifications?.withdraw(changes.ended) }
        for event in changes.raised where settings.notifies(event.kind) { notifications?.post(event) }
    }

    private func setBadge(_ count: Int) {
        guard count != badge else { return }
        badge = count
        notifications?.setBadge(count)
    }

    /// Withdraws every notification on show whose cause has ended, or
    /// whose hub is no longer paired.
    private func reconcileNotifications() {
        withdrawNotifications { [weak self] id in self?.notificationEnded(id) ?? false }
    }

    private func notificationEnded(_ id: String) -> Bool {
        guard let identity = SessionEventID(id) else { return true }
        if let hub, identity.hub == hub.hub.id { return !hub.events.active.contains(id) }
        // Until the saved hubs are read, another hub's are left alone.
        guard hubs.phase == .ready else { return false }
        guard hubs.hubs.contains(where: { $0.id == identity.hub }) else { return true }
        return !SessionEventTracker(hub: identity.hub, persistence: dependencies.persistence).active.contains(id)
    }

    private func withdrawNotifications(where ended: @escaping @MainActor (String) -> Bool) {
        guard let notifications else { return }
        let previous = reconciling
        reconciling = Task {
            await previous?.value
            let stale = await notifications.delivered().filter(ended)
            if !stale.isEmpty { notifications.withdraw(stale) }
        }
    }

    private func readNotificationPermission() async {
        guard let notifications else { return }
        notificationPermission = await notifications.permission()
    }

    /// Turns a kind of notification, and its banner, on or off. Turning
    /// one on is when the person is asked, if they have not been.
    public func setNotifies(_ kind: SessionEventKind, _ on: Bool) {
        switch kind {
        case .needsYou: settings.needsYouAlerts = on
        case .failed: settings.failureAlerts = on
        case .stopped: settings.stopAlerts = on
        }
        if on, notificationPermission == .undetermined { requestNotificationPermission() }
    }

    /// Shows the system's prompt, if the person has not been asked.
    public func requestNotificationPermission() {
        guard let notifications else { return }
        Task { notificationPermission = await notifications.requestPermission() }
    }

    /// The Board offers notifications, once, while the person has not been
    /// asked and has not dismissed the offer.
    public var offersNotifications: Bool {
        notificationPermission == .undetermined && !settings.notificationOfferDismissed && settings.notifiesAny
    }

    public func acceptNotificationOffer() {
        settings.notificationOfferDismissed = true
        requestNotificationPermission()
    }

    public func dismissNotificationOffer() {
        settings.notificationOfferDismissed = true
    }

    /// Opens the session a notification names, on its hub, over whatever
    /// is presented. A notification of a hub that is no longer paired opens
    /// nothing.
    public func open(_ target: SessionEventTarget) {
        pendingTarget = target
        openPendingTarget()
    }

    private func openPendingTarget() {
        guard let target = pendingTarget else { return }
        if let hub, hub.hub.id == target.hub {
            pendingTarget = nil
            dismissAlert()
            router.dismissSheet()
            if target.approval {
                router.openApproval(target.ref)
            } else {
                // The conversation shows, whatever was pushed over it.
                router.open(target.ref)
                router.path = []
            }
            return
        }
        // The saved hubs are read at launch; the target waits for them.
        guard started, hubs.phase == .ready else { return }
        guard hubs.hubs.contains(where: { $0.id == target.hub }) else {
            pendingTarget = nil
            return
        }
        if hubs.activeHub?.id != target.hub {
            hubs.activate(target.hub)
        } else if demo != nil {
            leaveDemo()
        } else {
            // The hub is in use but could not be connected to.
            pendingTarget = nil
        }
    }
}

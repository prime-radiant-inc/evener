import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Observation

/// How the app stands with the hub, as one fact for the shell to say.
public enum HubReach: Hashable, Sendable {
    /// Connecting, and nothing has gone wrong for long enough to mention.
    case connecting
    case connected
    /// The hub has not answered for a while. The app keeps trying by itself.
    case unreachable
    /// The app is in the background and holds no connection.
    case paused
    /// The hub refused this phone's credential. Pairing again fixes it.
    case credentialRefused
    /// The hub needs a newer version of this app than this one.
    case appNeedsUpdate
    /// The hub speaks a protocol this app does not: the hub needs an update.
    case hubNeedsUpdate
}

/// Why a transcript image could not be read.
public enum TranscriptImageError: Error, Hashable, Sendable {
    /// The image names nothing that can be fetched.
    case unavailable
    /// The hub, or the site the image is on, answered with this status.
    case refused(status: Int)
    case unreachable
    /// The image is larger than this app reads.
    case tooLarge
}

/// Everything scoped to the hub in use: its connection, the Board, the
/// thread registry, the mutation runtime, the new-session form, the
/// Needs-you deck, and the session scopes open on it. The app model builds
/// one for the active hub and shuts it down when another hub takes over.
@MainActor
@Observable
public final class HubScope {
    /// The hub this scope was built for, under its newest saved name.
    public internal(set) var hub: SavedHub
    /// The hub is the demo that lives in the app.
    public let isDemo: Bool
    public let session: HubSession
    public let board: BoardStore
    public let keyboardShortcuts: KeyboardShortcuts
    public let organization: BoardOrganization
    public let updates: HubUpdates
    public let threads: ThreadStores
    public let mutations: MutationRuntime
    /// The New session form. It outlives its sheet, so a start in flight
    /// lands somewhere that can clear its draft.
    public let launch: LaunchStore
    public let transcriptDisplay: TranscriptDisplayStore
    public let deck = NeedsYouDeck()
    /// Outlives the session scopes, which close when the person leaves them.
    private let forks = UnansweredForks()
    /// Keeps the saved copies of the Board's live and recent sessions current.
    @ObservationIgnored public private(set) lazy var refresher = ConversationRefresher(
        threads: threads, wire: session, cache: conversationCache, access: cacheAccess, clock: session.clock,
        bands: { [weak self] in
            guard let board = self?.board, board.loaded, !board.retained else { return nil }
            return board.bands
        },
        conversationReading: { [weak self] in self?.conversation?.thread.isReading == true },
        savedByView: { [weak self] ref in self?.scopes[ref]?.scope.openedForReading == true })

    public func provisioning(for host: HostRow) -> HostProvisioning {
        HostProvisioning(session: session, host: host, persistence: persistence)
    }

    public private(set) var reach: HubReach = .connecting
    public private(set) var downloadedHistoryRevision = 0
    /// The scope of the session whose conversation is open; nil when none is.
    public private(set) var conversation: SessionScope?
    /// Conversations the person left on this hub. A shortcut needs a name
    /// and a route, never another live thread subscription.
    public private(set) var recentConversations: [(ref: String, title: String, worked: Bool)] = []

    /// The most of an image this app reads: its own bound, since the hub's
    /// route sets none.
    public static let imageByteLimit = 32 * 1024 * 1024
    /// How long the hub may be away before the app says so. A reconnect
    /// that takes less than this is never mentioned.
    public static let unreachableNoticeDelay: Duration = .milliseconds(1500)

    @ObservationIgnored private let persistence: any Persistence
    @ObservationIgnored private let conversationCache: ConversationCache
    @ObservationIgnored private let cacheAccess: ConversationCache.Access
    @ObservationIgnored private let settings: AppSettings
    @ObservationIgnored private var scopes: [String: Entry] = [:]
    @ObservationIgnored private var questionDrafts: [String: QuestionStore.Draft] = [:]
    @ObservationIgnored private var unsavedDrafts: [String: ComposerStore.DraftRecovery] = [:]
    @ObservationIgnored private var conversationHandle: SessionScopeHandle?
    @ObservationIgnored private var rememberConversation = true
    @ObservationIgnored private var paused = false
    @ObservationIgnored private var closed = false
    @ObservationIgnored private var started = false
    @ObservationIgnored private var notice: Task<Void, Never>?
    /// The session events of this hub, compared across settled Boards and
    /// kept between launches.
    @ObservationIgnored private(set) var events: SessionEventTracker
    /// The first settled Board since the scope started or came back from
    /// the background has not been taken in yet: what it raises happened
    /// while the app was not looking. A background refresh waits on it.
    private var catchingUp = true
    /// A background refresh holds the connection open while the app stays
    /// in the background: Boards are taken in, but nothing comes to the front.
    @ObservationIgnored private var connectedInBackground = false
    /// The connection generation before the background refresh connected:
    /// the Board must bind a newer one before what it shows is news.
    @ObservationIgnored private var generationBeforeBackgroundRefresh = 0
    @ObservationIgnored private var backgroundRefresh: Task<Void, Never>?
    /// Every settled Board: what it raised and ended, and whether it is
    /// that first one. Queued alerts recheck on it too.
    @ObservationIgnored var eventsChanged: (@MainActor (SessionEventChanges, _ catchingUp: Bool) -> Void)?
    /// The person cleared the downloaded history on this scope.
    @ObservationIgnored var downloadsCleared: (@MainActor () -> Void)?
    /// Downloads were cleared since the app last came to the screen, so this
    /// scope saves no Board session until it does. Set before `start()`.
    @ObservationIgnored var holdsDownloads = false

    private final class Entry {
        let scope: SessionScope
        var holders = 0

        init(scope: SessionScope) {
            self.scope = scope
        }
    }

    /// - Parameter retryingRefusedHandshake: the hub refused the last scope's
    ///   handshake and this one is the next try. It keeps saying the hub
    ///   needs an update until the hub answers, so the screen that explains
    ///   it holds still between tries.
    init(
        hub: SavedHub, isDemo: Bool, session: HubSession, persistence: any Persistence, settings: AppSettings,
        conversationCache: ConversationCache, retryingRefusedHandshake: Bool = false
    ) {
        self.hub = hub
        self.isDemo = isDemo
        self.session = session
        keyboardShortcuts = KeyboardShortcuts(session: session, settings: settings)
        self.persistence = persistence
        self.conversationCache = conversationCache
        cacheAccess = conversationCache.bind(hub)
        self.settings = settings
        if retryingRefusedHandshake { reach = .hubNeedsUpdate }
        events = SessionEventTracker(hub: hub.id, persistence: persistence)
        board = BoardStore(session: session, persistence: persistence)
        organization = BoardOrganization(session: session)
        updates = HubUpdates(session: session)
        threads = ThreadStores(session: session)
        mutations = MutationRuntime(
            store: MutationOutboxStore(persistence: persistence, key: MutationOutboxStore.key(for: hub.id),
                                       now: { [clock = session.clock] in clock.wallTime() }),
            connection: session, clock: session.clock)
        launch = LaunchStore(session: session, persistence: persistence)
        board.manifestSourcesChanged = { [weak launch] sources in launch?.setSources(sources) }
        transcriptDisplay = TranscriptDisplayStore(session: session, settings: settings, persistence: persistence)
        deck.open = { [weak self] ref in self?.open(ref) }
        mutations.moveDraft = { [weak self] source, target, sendID in
            guard let self else { throw CancellationError() }
            let from = open(source)
            let to = open(target.ref)
            defer { from.release(); to.release() }
            try from.scope.composer.moveDraft(to: to.scope.composer, target: target, for: sendID)
        }
        board.archiveRequested = { [weak self] ref, archived in
            guard let self else { return }
            if archived { recentConversations.removeAll { $0.ref == ref } }
            if conversation?.ref == ref { rememberConversation = !archived }
        }
    }

    private func retrySavedWork() {
        mutations.store.retryRead()
        for entry in scopes.values { entry.scope.composer.retryRead() }
    }

    // MARK: Session scopes

    public func savedConversations() async -> [SavedConversation] {
        await conversationCache.list(cacheAccess)
    }

    /// Clears every saved conversation. The Board's sessions are not saved
    /// again until the app next comes to the screen or a session is opened.
    public func clearDownloadedHistory() async throws {
        await refresher.downloadsCleared()
        downloadsCleared?()
        try await conversationCache.clearDownloads()
        downloadedHistoryRevision += 1
    }

    public func shutdown(_ ref: String) async throws {
        try mutations.store.cancelUnattempted(ref)
        _ = try await session.call(.threadShutdown, ThreadShutdownParams(ref: ref))
    }

    public func forceShutdown(_ ref: String, expectedDaemon: DaemonIdentity? = nil) async throws {
        try mutations.store.cancelUnattempted(ref)
        try await session.forceShutdown(ref, expectedDaemon: expectedDaemon)
    }

    /// Deletes a local session and forgets every removed session's local
    /// copies. An already-deleted target answers empty, so the requested ref
    /// is what leaves stale history then.
    public func deleteSession(_ ref: String, includeChildren: Bool = false) async throws -> SessionDeleteResponse {
        let result = try await organization.deleteSession(ref, includeChildren: includeChildren)
        await forgetDeletedSessions(result.deleted.isEmpty && result.skipped.isEmpty ? [ref] : result.deleted)
        return result
    }

    /// Deletion responses identify local sessions by their daemon ID.
    public func forgetDeletedSessions(_ ids: [String]) async {
        let refs = Set(ids.map { $0.contains(":") ? $0 : "\(LaunchHost.local):\($0)" })
        recentConversations.removeAll { refs.contains($0.ref) }
        if let ref = conversation?.ref, refs.contains(ref) { rememberConversation = false }
        for ref in refs {
            questionDrafts[ref] = nil
            unsavedDrafts[ref] = nil
            scopes[ref]?.scope.deletedFromHub()
            await conversationCache.forget(ref, for: cacheAccess)
        }
        if !refs.isEmpty { downloadedHistoryRevision += 1 }
    }

    func scopeIfOpen(_ ref: String) -> SessionScope? { scopes[ref]?.scope }

    /// Takes a share of `ref`'s session scope, opening it on first use. The
    /// scope closes when its last holder releases, or drops, its handle.
    public func open(_ ref: String) -> SessionScopeHandle {
        let entry: Entry
        if let held = scopes[ref] {
            entry = held
        } else {
            let draft = questionDrafts.removeValue(forKey: ref)
            entry = Entry(scope: SessionScope(ref: ref, context: context, questionDraft: draft))
            if let unsaved = unsavedDrafts.removeValue(forKey: ref) {
                entry.scope.composer.restoreUnsaved(unsaved)
            }
            scopes[ref] = entry
        }
        entry.holders += 1
        let scope = entry.scope
        return SessionScopeHandle(scope: scope) { [weak self] in self?.release(scope) }
    }

    /// Imports only into this hub's durable storage. Opening an unreadable
    /// conversation normally falls back to an empty composer; a shared file
    /// must stay pending until its selected draft can be saved and reread.
    public func acceptShare(id: UUID, text: String, attachments: [ComposerAttachment], ref: String?, pending: Set<UUID>) throws {
        guard !isDemo, !closed else { throw ComposerSubmitError.unavailable }
        if let ref {
            let key = "draft.\(hub.id.uuidString.lowercased()).\(ref)"
            _ = try persistence.load(ComposerDraft.self, forKey: key)
            let handle = open(ref)
            defer { handle.release() }
            try handle.scope.composer.acceptShare(id: id, text: text, attachments: attachments, pending: pending)
            let saved: ComposerDraft?
            do { saved = try persistence.load(ComposerDraft.self, forKey: key) }
            catch { throw ShareDeliveryError.verificationPending }
            guard saved?.receivedShares?.contains(id) == true else {
                throw CocoaError(.fileWriteUnknown)
            }
        } else {
            try launch.acceptShare(id: id, text: text, attachments: attachments, pending: pending)
        }
    }

    private func release(_ scope: SessionScope) {
        guard let entry = scopes[scope.ref], entry.scope === scope else { return }
        entry.holders -= 1
        guard entry.holders <= 0 else { return }
        questionDrafts[scope.ref] = scope.questionDraft
        scopes[scope.ref] = nil
        scope.close()
        if scope.composer.draftSaveFailed { unsavedDrafts[scope.ref] = scope.composer.draftRecovery }
    }

    /// A protocol retry replaces the connection underneath the open editors.
    func recoverDrafts(from previous: HubScope) {
        unsavedDrafts = previous.unsavedDrafts
        for (ref, entry) in previous.scopes {
            let composer = entry.scope.composer
            composer.flushDraft()
            if composer.draftSaveFailed { unsavedDrafts[ref] = composer.draftRecovery }
        }
        if previous.launch.storageProblem == .cannotSave {
            launch.restoreDraft(recovering: previous.launch)
        }
    }

    private var context: SessionScopeContext {
        SessionScopeContext(
            hubName: { [weak self, hub] in self?.hub.name ?? hub.name },
            session: session, display: transcriptDisplay, threads: threads, mutations: mutations, forks: forks,
            persistence: persistence, cache: conversationCache, cacheAccess: cacheAccess,
            open: { [weak self] ref in self?.open(ref) },
            reach: { [weak self] in self?.reach ?? .connecting },
            boardRow: { [weak self] ref in self?.row(for: ref) },
            hostSource: { [weak self] host in self?.board.manifest?.sources.first { $0.id == host } },
            listedHosts: { [weak self] in self?.board.manifest?.sources.map(\.id) ?? [] },
            imageData: { [weak self] src in
                guard let self else { throw TranscriptImageError.unavailable }
                return try await self.imageData(src: src)
            })
    }

    /// The Board's row for a session, from the bands it has loaded.
    public func row(for ref: String) -> BoardRow? {
        let bands = board.bands
        return bands.needsYou.first { $0.ref == ref } ?? bands.working.first { $0.ref == ref }
            ?? bands.waiting.first { $0.ref == ref }
            ?? bands.idle.first { $0.ref == ref }
    }

    /// The share route opens this conversation in the hub's web client.
    /// The in-process demo has no web address to share.
    public func conversationURL(for ref: String) -> URL? {
        isDemo ? nil : hub.origin.root.appending(component: "thread").appending(component: ref)
    }

    /// The bytes of an image by its transcript `src`: the item's own bytes,
    /// or a read from the hub with its token, or from another site without.
    public func imageData(src: String) async throws -> Data {
        switch TranscriptImageSource(src: src, hubOrigin: session.hub.origin) {
        case .inline(let data):
            return data
        case .unavailable:
            throw TranscriptImageError.unavailable
        case .remote(let url):
            let response: HubHTTPResponse
            do {
                response = try await session.get(url, responseLimit: Self.imageByteLimit)
            } catch HubHTTPError.responseTooLarge {
                throw TranscriptImageError.tooLarge
            } catch {
                throw TranscriptImageError.unreachable
            }
            guard (200..<300).contains(response.status) else {
                throw TranscriptImageError.refused(status: response.status)
            }
            return response.body
        }
    }

    // MARK: The conversation in front

    func replaceRecentSession(_ source: String, with destination: String) {
        guard let index = recentConversations.firstIndex(where: { $0.ref == source }) else { return }
        if conversation?.ref == destination || recentConversations.contains(where: { $0.ref == destination }) {
            recentConversations.remove(at: index)
        } else {
            recentConversations[index].ref = destination
        }
    }

    /// Makes `ref`'s session the one whose conversation is open, or none.
    func show(_ ref: String?) {
        guard ref != conversation?.ref else { return }
        recentConversations.removeAll { $0.ref == ref }
        if let conversation {
            if rememberConversation {
                let title = conversation.title
                let thread = conversation.thread.model
                let row = row(for: conversation.ref)
                let worked = thread?.lastTurnEndedAt != nil || thread?.runningTurnId != nil
                    || row?.turnEndedAt != nil || row?.lastMessage != nil
                recentConversations.insert((conversation.ref, title.isEmpty ? conversation.ref : title, worked), at: 0)
                recentConversations = Array(recentConversations.prefix(4))
            }
            conversation.leftFront()
        }
        rememberConversation = true
        let previous = conversationHandle
        conversationHandle = nil
        conversation = nil
        if let ref, !closed {
            let handle = open(ref)
            conversationHandle = handle
            conversation = handle.scope
            if !paused { cameToFront(handle.scope) }
        }
        previous?.release()
    }

    private func cameToFront(_ scope: SessionScope) {
        board.opened(ref: scope.ref)
        scope.cameToFront(visit: board.visit(ref: scope.ref), openAtUnread: settings.openAtUnread)
    }

    // MARK: Lifecycle

    /// Starts everything that follows the connection, and connects unless
    /// the app is in the background, where `resume()` will.
    /// - Parameter inBackground: the app is in the background, so the scope
    ///   starts as `suspend()` leaves it.
    func start(inBackground: Bool = false) async {
        guard !started, !closed else { return }
        started = true
        if inBackground {
            paused = true
            reach = .paused
        }
        board.start()
        keyboardShortcuts.start()
        mutations.start()
        transcriptDisplay.start()
        connectionChanged()
        followConnection()
        boardChanged()
        followBoard()
        if paused {
            board.pause()
            // A background refresh saves nothing either while downloads are held.
            if holdsDownloads { await refresher.downloadsCleared() }
        } else {
            refresher.resume(holdingDownloads: holdsDownloads)
            await session.start()
        }
    }

    /// The app went to the background: the socket closes and reads stop.
    func suspend() async {
        launch.flushDraft()
        for entry in scopes.values { entry.scope.composer.flushDraft() }
        guard !paused, !closed else { return }
        paused = true
        reach = .paused
        notice?.cancel()
        notice = nil
        conversation?.leftFront()
        catchingUp = true
        if started { board.pause() }
        // The refresher stops before the first wait, so a return to the front
        // during these saves finds it stopped and starts it again.
        await refresher.suspend()
        for entry in Array(scopes.values) { await entry.scope.finishSavingConversation() }
        guard paused, !closed else { return }
        for entry in Array(scopes.values) { entry.scope.suspendSaving() }
        await session.suspend()
    }

    /// The app is in front again: reconnect, and everything rereads.
    func resume() async {
        guard paused, !closed else { return }
        paused = false
        for entry in Array(scopes.values) { entry.scope.resumeSaving() }
        // A background refresh still running hands the connection over.
        if let run = backgroundRefresh {
            run.cancel()
            await run.value
            // The app may have left the front again meanwhile.
            guard !paused, !closed else { return }
        }
        retrySavedWork()
        connectionChanged()
        refresher.resume()
        await session.resume()
        board.resume()
        if let conversation { cameToFront(conversation) }
    }

    /// One background refresh while the app stays in the background: connect,
    /// take in one settled Board (its events go out through `eventsChanged`
    /// as a catch-up), save fresh copies of the conversations that need them
    /// with plain reads, and close the connection again. Nothing comes to the
    /// front, so the open conversation marks nothing seen.
    ///
    /// Returns by `deadline` on the session clock, and gives up on the hub
    /// once `settleBy` passes without a settled Board. Cancelled, it stops at
    /// once. Either way the connection is closed and every saved record is
    /// whole: the event record is saved with each Board it takes in, and a
    /// read that is cut off leaves its saved copy as it was. A return to the
    /// front meanwhile ends the run and keeps the connection.
    func refreshInBackground(until deadline: Duration, settleBy: Duration) async {
        guard started, paused, !closed, backgroundRefresh == nil else { return }
        let run = Task { await runInBackground(until: deadline, settleBy: settleBy) }
        backgroundRefresh = run
        await withTaskCancellationHandler {
            await run.value
        } onCancel: {
            run.cancel()
        }
        backgroundRefresh = nil
    }

    private func runInBackground(until deadline: Duration, settleBy: Duration) async {
        connectedInBackground = true
        generationBeforeBackgroundRefresh = session.generation
        catchingUp = true
        await session.resume()
        board.resume()
        if await settles(by: settleBy, { !self.catchingUp }), !Task.isCancelled {
            _ = await refresher.refresh(until: deadline, holding: false)
            // The refresher leaves a conversation being read by a view to its
            // own store, whose read and its retries have until the same
            // deadline.
            _ = await settles(by: deadline) {
                self.scopes.values.allSatisfy { !$0.scope.openedForReading || !$0.scope.thread.owesRead }
            }
        }
        connectedInBackground = false
        guard paused, !closed else { return }
        board.pause()
        // What the conversations' own stores and the held sessions read
        // meanwhile is saved before the connection goes.
        await refresher.suspend()
        for entry in Array(scopes.values) { await entry.scope.finishSavingConversation() }
        guard paused, !closed else { return }
        catchingUp = true
        await session.suspend()
    }

    /// Whether `condition` holds before `deadline`; false when cancelled first.
    private func settles(by deadline: Duration, _ condition: @escaping @MainActor @Sendable () -> Bool) async -> Bool {
        await withTaskGroup(of: Bool.self) { group in
            group.addTask {
                do {
                    try await waitUntil(condition)
                    return true
                } catch {
                    return false
                }
            }
            group.addTask { [clock = session.clock] in
                try? await clock.sleep(until: deadline)
                return false
            }
            let settled = await group.next() ?? false
            group.cancelAll()
            return settled
        }
    }

    /// Another hub took over: every session scope closes, every store stops
    /// and the connection is closed. Nothing of this hub acts afterwards.
    func shutDown() {
        guard !closed else { return }
        closed = true
        backgroundRefresh?.cancel()
        launch.retire()
        notice?.cancel()
        notice = nil
        show(nil)
        deck.close()
        refresher.close()
        let open = scopes.values.map(\.scope)
        scopes.removeAll()
        questionDrafts.removeAll()
        unsavedDrafts.removeAll()
        for scope in open { scope.close() }
        mutations.close()
        transcriptDisplay.close()
        board.stop()
        keyboardShortcuts.close()
        threads.close()
        Task { [session] in await session.close() }
    }

    // MARK: Following the connection

    private func followConnection() {
        withObservationTracking {
            _ = session.connectionState
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, !self.closed else { return }
                self.connectionChanged()
                self.followConnection()
            }
        }
    }

    private func connectionChanged() {
        guard !paused else { return }
        switch session.connectionState {
        case .ready:
            retrySavedWork()
            notice?.cancel()
            notice = nil
            reach = .connected
            refresher.schedulePass()
        case .suspended, .connecting, .waitingToRetry, .closed:
            // A hub that needed an update says so until it answers.
            guard reach != .hubNeedsUpdate else { return }
            if reach != .unreachable, reach != .connecting { reach = .connecting }
            guard reach == .connecting, notice == nil else { return }
            notice = Task { [weak self, clock = session.clock] in
                do { try await clock.sleep(for: Self.unreachableNoticeDelay) } catch { return }
                guard let self, self.reach == .connecting else { return }
                self.reach = .unreachable
            }
        case .unauthorized:
            board.stop()
            try? persistence.remove(forKey: BoardStore.snapshotKey(for: hub.id))
            Task { [conversationCache, cacheAccess] in await conversationCache.revoke(cacheAccess) }
            reach = .credentialRefused
        case .upgradeRequired:
            reach = .appNeedsUpdate
        case .hubIncompatible:
            reach = .hubNeedsUpdate
        }
    }

    // MARK: Following the Board

    private func followBoard() {
        withObservationTracking {
            _ = board.bands
            _ = board.loaded
            _ = board.needsYouLoaded
            _ = board.needsYouWalked
            _ = board.reading
            _ = board.manifest
            _ = board.retained
        } onChange: { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, !self.closed else { return }
                self.boardChanged()
                self.followBoard()
            }
        }
    }

    /// Cards and session events use the same settled Board.
    private func boardChanged() {
        let bands = board.bands
        deck.sync(with: board)
        // Rows kept from an earlier connection say nothing about now.
        guard board.loaded, !board.retained else { return }
        if paused {
            // Out of front, only a Board a background refresh bound counts.
            guard connectedInBackground, board.boundGeneration > generationBeforeBackgroundRefresh else { return }
        }
        refresher.schedulePass()
        // In front a later page joins the Board when it lands. A background
        // run closes the connection once it has caught up, so it waits for
        // every page this connection reads; a page that cannot be read
        // leaves the saved record for the next run.
        guard paused ? board.needsYouWalked : board.needsYouLoaded else { return }
        let before = events
        let offline = Set((board.manifest?.sources ?? []).filter { !$0.online }.map(\.id))
        let changes = events.update(
            bands, complete: board.live.remaining == 0, offlineHosts: offline, readsSettled: !board.reading)
        if events != before { events.save(to: persistence) }
        let first = catchingUp
        catchingUp = false
        eventsChanged?(changes, first)
    }
}

import AppWire
import AppWireTypes
import Foundation
import Observation

/// The Board: every session on one hub, ordered by who needs the person.
/// Port of `createBoardController` in `mobile-native/src/board/boardData.ts`
/// and the project browser in `mobile-native/src/projectBrowser.ts`.
///
/// Once the hub session is ready it reads Live, Needs you, the pin catalog
/// (then each pinned section), and the manifest, and keeps them current with
/// the hub's invalidations. Needs you, the pin catalog, and each pinned
/// section are read to completion, since a session that needs the person
/// must never hide behind paging. Live pages on request. The project
/// catalog loads when Projects is first shown, and a project's sessions when
/// it is expanded.
///
/// Across a reconnect the rows already shown stay until the new
/// connection's read of the same list lands. A failed read is retried on the
/// reconnect backoff without anyone asking. `pause()` (the app going to the
/// background) drops the reads in flight; `resume()` catches up.
@MainActor
@Observable
public final class BoardStore {
    // MARK: What the Board shows

    /// False when the hub's handshake declared no navigation this app can
    /// read; nil before the first handshake.
    public private(set) var servesNavigation: Bool?
    /// The hub's sources and section counts.
    public private(set) var manifest: NavigationManifest?
    /// Needs you, Working, Waiting and Idle, each in Live order.
    public private(set) var bands = BoardBands()
    /// Live's own pages, presented in Live order.
    public private(set) var live = NavigationPageState<BoardRow>()
    /// The pinned sections, in the catalog's order.
    public private(set) var pinSections: [BoardPinSection] = []
    /// The project catalog, once Projects has been shown.
    public private(set) var projects = NavigationPageState<NavigationProjectSummary>()
    /// The person's browse selection. Search reads ordinary projects independently of this selection.
    public private(set) var catalog = NavigationCatalog.projects
    public private(set) var visibleCatalog = NavigationCatalog.projects
    /// Each catalog project with the sessions read for it, in the catalog's
    /// order.
    public private(set) var projectGroups: [BoardProjectGroup] = []
    /// Live has loaded once for this hub; never false again.
    public private(set) var loaded = false
    /// A disk snapshot carries rows but no record of how many pages remain.
    public var liveComplete: Bool { loaded && live.remaining == 0 }
    /// Needs you has loaded to its last page once for this hub; never false
    /// again. A request can stand there alone, so the Board is whole only
    /// once both have.
    private(set) var needsYouLoaded = false
    /// Needs you has loaded to its last page over the current binding. A
    /// page that cannot be read leaves it false: the rows past it are
    /// unknown, not gone.
    private(set) var needsYouWalked = false
    /// Some rows shown were read over an earlier connection and the current
    /// one has not replaced them yet.
    public private(set) var retained = false
    /// When the last saved Board changed. Restoring it does not freshen it.
    public var updatedAt: Date? { savedSnapshot?.updatedAt }

    /// A connected socket does not mean this connection's Board has arrived.
    public var needsSavedConversations: Bool {
        !session.isConnectionReady || boundGeneration != session.generation || !loaded || !needsYouWalked || retained
    }

    /// Search can load projects before Live. A pin page alone cannot take a
    /// saved conversation's place in Recent while the Board is still loading.
    public var showsPinsAndProjects: Bool { loaded || bands != BoardBands() || !projects.rows.isEmpty }

    /// A saved Board can still be shown when the hub cannot refresh it.
    /// While disconnected the connection line explains the interruption.
    public var showsLoadNote: Bool {
        session.isConnectionReady && (servesNavigation == false || failed)
    }

    /// Saved titles can open history, but say nothing about attention, current
    /// state or project membership. Give the Board's own rows precedence.
    public func recentConversations(
        in saved: [SavedConversation], deck: NeedsYouDeck, groupedByHost: Bool = false
    ) -> [SavedConversation] {
        guard needsSavedConversations, !saved.isEmpty else { return [] }
        // A successful retry can clear the card before navigation drops the failure.
        var listed = Set(deck.cards.map(\.ref))
        for band in BoardBand.allCases where band != .needsYou {
            listed.formUnion(bands[band].map(\.ref))
        }
        if showsPinsAndProjects {
            for section in pinSections { listed.formUnion(section.page.rows.map(\.ref)) }
            for group in projectGroups where group.expanded {
                // The catalog can drop a host before its retained rows refresh.
                let hosts = group.project.boardHosts
                for row in group.sessions where !groupedByHost || hosts.contains(row.hostId) {
                    listed.insert(row.ref)
                }
            }
        }
        return saved.filter { listed.insert($0.ref).inserted }
    }

    /// One of the Board's reads is out.
    public private(set) var reading = false
    /// One of the Board's reads failed; it is being retried.
    public private(set) var failed = false

    public let search: BoardSearch
    /// An archive choice admitted to the journal, including one whose hub
    /// confirmation is still pending.
    @ObservationIgnored var archiveRequested: ((String, Bool) -> Void)?
    /// Only the current connection's manifest can authorize operations on a remote host.
    @ObservationIgnored var manifestSourcesChanged: (([Source]?) -> Void)?

    // MARK: Dependencies and readers

    @ObservationIgnored private let session: HubSession
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private let persistence: any Persistence
    /// Where the Board's last fresh lists are saved for the next launch.
    @ObservationIgnored private let snapshotKey: String
    /// The snapshot as last saved or restored, so an unchanged Board is not
    /// written again.
    private var savedSnapshot: BoardSnapshot?
    @ObservationIgnored private var readers: Readers?
    @ObservationIgnored private var kept = Kept()
    @ObservationIgnored private var paused = false
    @ObservationIgnored private var events: Task<Void, Never>?
    @ObservationIgnored private var generations: Task<Void, Never>?
    @ObservationIgnored private var connectionStates: Task<Void, Never>?
    /// How many `BoardObservation`s are open.
    @ObservationIgnored private var observers = 0
    @ObservationIgnored private var retry: Task<Void, Never>?
    @ObservationIgnored private var retries = 0
    @ObservationIgnored private var projectsShown = false
    /// The catalog each shown project was read from, so a legacy test-run
    /// project's sessions and archive list use that catalog.
    @ObservationIgnored private var projectSources: [String: NavigationCatalog] = [:]
    @ObservationIgnored private var expansions: [NavigationCatalog: [String]] = [:]
    private var expanded: [String] {
        get { expansions[visibleCatalog] ?? [] }
        set { expansions[visibleCatalog] = newValue }
    }
    @ObservationIgnored private lazy var seenMarks = HubSeenMarks(
        send: { [weak self] marks in
            guard let self else { return }
            _ = try await session.call(.evenerSessionSeenSet, SessionSeenSetParams(sessions: marks))
        },
        onChange: { [weak self] in self?.publish() }
    )
    @ObservationIgnored private lazy var activity = ActivityPoll(
        read: { [weak self] in
            guard let self else { throw CancellationError() }
            return try await session.call(.evenerActivityRead, ActivityReadParams())
        },
        clock: clock,
        onChange: { [weak self] in self?.publish() }
    )
    @ObservationIgnored private var visits: [SessionSeenVisit] = []
    @ObservationIgnored private var prunedAgainst: [NavigationSessionSummary] = []
    @ObservationIgnored private let journal: NavigationActionJournal
    @ObservationIgnored private lazy var actions = NavigationActions(
        journal: journal,
        request: { [weak self] params in
            guard let self else { throw CancellationError() }
            return try await session.call(.evenerArchiveSet, params)
        },
        check: { [weak self] checkpoint, confirmReceipt in
            guard let self else { throw CancellationError() }
            return try await BoardArchive.check(
                checkpoint, read: navigationRead, current: organizationScope(), confirmReceipt: confirmReceipt)
        },
        onChange: { [weak self] in self?.organizationChanged() }
    )
    /// The session an unresolved archive change is about.
    private var archivingSessionID: String?
    /// Moves whenever the Board's organization binding does: a new
    /// connection, the app leaving the front, or the Board leaving the
    /// screen. A change that outlives its binding is left for the next one
    /// to check.
    @ObservationIgnored private var organizationBinding = 0
    /// The connection generation the Board last bound.
    @ObservationIgnored private(set) var boundGeneration = 0

    /// The Board for `session`, which supplies the connection and the
    /// clock, with archive changes journaled in `persistence`, the device's
    /// own store, so a change whose answer was lost is checked after a
    /// relaunch. The Board's last lists are saved there too, and shown at
    /// once, retained, until this launch's first reads replace them.
    public init(session: HubSession, persistence: any Persistence) {
        self.session = session
        clock = session.clock
        self.persistence = persistence
        liveOrder = (try? persistence.load(ProjectSessionOrder.self, forKey: "board.liveSessionOrder")) ?? .created
        projectOrder = (try? persistence.load(ProjectSessionOrder.self, forKey: "board.projectSessionOrder")) ?? .created
        snapshotKey = Self.snapshotKey(for: session.hub.id)
        journal = NavigationActionJournal(hubID: session.hub.id, persistence: persistence)
        search = BoardSearch(session: session)
        search.projectSearchChanged = { [weak self] in self?.updateProjectCatalog() }
        organizationChanged()
        restoreSnapshot()
    }

    /// The Board for `session` with its archive journal held in memory, so
    /// an unresolved change is forgotten when the app quits.
    public convenience init(session: HubSession) {
        self.init(session: session, persistence: InMemoryPersistence())
    }

    static func snapshotKey(for hub: UUID) -> String { "board.snapshot.\(hub.uuidString.lowercased())" }

    /// Starts following the session: each ready connection binds fresh
    /// readers, and the hub's invalidations keep them current.
    public func start() {
        guard events == nil else { return }
        // A new generation is the session's own record of a handshake, made
        // after it took the handshake's answer, so the features it declared
        // are known by the time the Board binds.
        generations = Task { [weak self, session] in
            for await _ in session.generations() {
                guard let self else { return }
                self.bind()
            }
        }
        connectionStates = Task { [weak self, session] in
            for await _ in Observations({ session.isConnectionReady }) {
                guard let self else { return }
                self.updatePolling()
            }
        }
        events = Task { [weak self, session] in
            for await event in await session.notifications() {
                guard let self else { return }
                switch event {
                case .connected:
                    break
                case .missed:
                    // Notifications were lost: reread as after a reconnect.
                    self.bind()
                case .notification(let notification):
                    if let payload = try? notification.params(as: .evenerNavigationInvalidated) {
                        self.invalidate(payload)
                    }
                }
            }
        }
    }

    /// Stops following the session and drops every read.
    public func stop() {
        events?.cancel()
        events = nil
        generations?.cancel()
        generations = nil
        connectionStates?.cancel()
        connectionStates = nil
        retry?.cancel()
        retry = nil
        unbind()
        activity.stop()
    }

    /// Something on screen shows the Board. Keep the observation while it
    /// shows and call `end()` when it goes. The activity pulse is polled
    /// only while one is open and the connection is ready, and opening one
    /// reads again what the project browser never landed.
    public func observe() -> BoardObservation {
        observers += 1
        if observers == 1 { organizationBindingMoved() }
        updatePolling()
        retryProjectReads()
        return BoardObservation(board: self)
    }

    func endObservation() {
        observers -= 1
        if observers == 0 { organizationBindingMoved() }
        updatePolling()
    }

    /// A new organization binding: whatever change the journal holds is
    /// checked against the hub once the Board is on screen and connected.
    private func organizationBindingMoved() {
        organizationBinding += 1
        if organizationOpen { Task { await reconcileOrganization() } }
    }

    /// The activity poll is running.
    var pollingActivity: Bool { activity.polling }

    private func updatePolling() {
        if observers > 0, !paused, readers != nil, session.isConnectionReady {
            activity.start()
        } else {
            activity.stop()
        }
    }

    /// The app went to the background: drop the reads in flight, since a
    /// connection held there may never answer them, and read nothing new.
    public func pause() {
        paused = true
        retry?.cancel()
        retry = nil
        organizationBindingMoved()
        updatePolling()
        guard let readers else { return }
        for page in readers.pages { page.cancel() }
        readers.manifest.pause()
        for group in readers.groups.values { group.cancel() }
    }

    /// The app is in front again: retry what failed and catch up on what
    /// the hub announced meanwhile.
    public func resume() {
        paused = false
        guard let readers else { return }
        organizationBindingMoved()
        updatePolling()
        for page in readers.boardPages {
            let state = page.pageStatus
            if !state.loaded, !state.loading {
                Task { await page.refresh() }
                continue
            }
            page.resume()
            if state.failed, !state.stale, !state.loading, state.remaining > 0 { Task { await page.more() } }
        }
        readers.manifest.resume()
        readers.catalog?.resume()
        readers.legacyCatalog?.resume()
        for group in readers.groups.values { group.resume() }
        retryProjectReads()
        fillAll()
        publish()
    }

    /// Reads again what the project browser shows and never landed: the
    /// catalog after a failed or cut-off read, and each expanded project's
    /// tiers that have not loaded. Port of `readWhatNeverLanded` and
    /// `retry` in `mobile-native/src/board/useProjectSections.ts` and
    /// `mobile-native/src/projectBrowser.ts`, which run when the Board comes
    /// back into view.
    public func retryProjectReads() {
        guard !paused, let readers else { return }
        for catalog in [readers.catalog, readers.legacyCatalog].compactMap({ $0 }) {
            guard !catalog.state.loading, catalog.state.failed || !catalog.state.loaded else { continue }
            if catalog.state.loaded, !catalog.state.rows.isEmpty {
                Task { await catalog.more() }
            } else {
                Task { await catalog.refresh() }
            }
        }
        for key in expanded { readers.groups[key]?.refreshUnloaded() }
    }

    /// Reads the next page of Live.
    public func loadMoreLive() async {
        guard !paused, let readers else { return }
        await readers.live.more()
    }

    // MARK: Projects

    /// A host-grouped project targets its own host. A merged project uses
    /// the same owner order as the web rail, with this hub first.
    public func launchHost(for project: NavigationProjectSummary, on host: String?) -> String? {
        let hasDirectory = project.members.isEmpty
            ? !project.workingDir.isEmpty
            : project.members.contains { !$0.workingDir.isEmpty }
        guard !project.isArchived, wireProjectKey(project.key) != "no-project", hasDirectory
        else { return nil }
        let owners = project.boardHosts
        let sources = manifest?.sources ?? []
        if let host {
            guard owners.contains(host),
                LaunchHost.isLocal(host) || sources.contains(where: { $0.id == host && $0.online }),
                launchWorkingDir(for: project, on: host) != nil
            else { return nil }
            return host
        }
        if owners.contains(LaunchHost.local) {
            return launchWorkingDir(for: project, on: LaunchHost.local) == nil ? nil : LaunchHost.local
        }
        return sources.filter {
            $0.online && owners.contains($0.id) && launchWorkingDir(for: project, on: $0.id) != nil
        }.min {
            let order = $0.label.localizedCompare($1.label)
            return order == .orderedSame ? $0.id < $1.id : order == .orderedAscending
        }?.id
    }

    /// The directory a new session starts in for `project` on `host`. A
    /// project coalesced across hosts has a working directory per member;
    /// an ordinary project has only its own.
    public func launchWorkingDir(for project: NavigationProjectSummary, on host: String) -> String? {
        let local = LaunchHost.isLocal(host)
        if !project.members.isEmpty {
            let candidates = project.members.filter {
                local ? LaunchHost.isLocal($0.source) : $0.source == host
            }
            if let representative = candidates.first(where: {
                !$0.workingDir.isEmpty && $0.workingDir == project.workingDir
            }) {
                return representative.workingDir
            }
            return candidates.first(where: { !$0.workingDir.isEmpty })?.workingDir
        }
        return project.workingDir.isEmpty ? nil : project.workingDir
    }

    /// Projects is on screen: read the catalog, once per connection.
    public func showProjects() {
        projectsShown = true
        guard let readers, readers.catalog == nil else { return }
        attachCatalog()
        publish()
    }

    public func loadMoreProjects() async {
        guard let readers else { return }
        for catalog in [readers.catalog, readers.legacyCatalog].compactMap({ $0 }) {
            let state = catalog.state
            guard !state.loading, !state.failed, state.loaded, state.remaining > 0 else { continue }
            await catalog.more()
            // A failed read leaves the visible page end's remaining count unchanged.
            if !catalog.state.failed { return }
        }
    }

    public func selectCatalog(_ next: NavigationCatalog) {
        guard catalog != next else { return }
        catalog = next
        updateProjectCatalog()
    }

    /// The catalog a shown project was read from.
    public func sourceCatalog(for project: NavigationProjectSummary) -> NavigationCatalog {
        projectSource(project.key)
    }

    // An older hub can send identical unresolved folders in two catalogs.
    // Give only the legacy row a separate identity for display and expansion.
    private static let legacyFolder = "test_runs:no-project"

    public func wireProjectKey(_ key: String) -> String {
        key == Self.legacyFolder ? "no-project" : key
    }

    private func projectSource(_ key: String) -> NavigationCatalog {
        projectSources[key] ?? visibleCatalog
    }

    public private(set) var liveOrder: ProjectSessionOrder

    public func selectLiveOrder(_ next: ProjectSessionOrder) {
        guard next != liveOrder else { return }
        liveOrder = next
        try? persistence.save(next, forKey: "board.liveSessionOrder")
        derive()
    }

    public var supportsProjectOrder: Bool { session.features.navigationProjectSort }
    public private(set) var projectOrder: ProjectSessionOrder
    private var effectiveProjectOrder: ProjectSessionOrder { supportsProjectOrder ? projectOrder : .created }

    public func selectProjectOrder(_ next: ProjectSessionOrder) {
        guard next != projectOrder else { return }
        projectOrder = next
        try? persistence.save(next, forKey: "board.projectSessionOrder")
        guard supportsProjectOrder else { publish(); return }
        kept.groups.removeAll()
        let previous = readers?.groups ?? [:]
        readers?.groups.removeAll()
        for group in previous.values { group.cancel() }
        if let readers { for key in expanded { readGroup(key, readers) } }
        publish()
    }

    /// A project key may occur in several catalogs. Every tier opened from a
    /// search hit must use the same ordinary catalog that supplied the hit.
    private func updateProjectCatalog() {
        let next = search.query.isEmpty ? catalog : .projects
        guard visibleCatalog != next else {
            publish()
            return
        }
        visibleCatalog = next
        kept.catalog = nil
        kept.groups.removeAll()
        projects = NavigationPageState()
        projectGroups.removeAll()
        guard let previous = readers else { return }
        readers?.catalog = nil
        readers?.groups.removeAll()
        previous.catalog?.cancel()
        for group in previous.groups.values { group.cancel() }
        showProjects()
        if let readers {
            for key in expanded { readGroup(key, readers) }
        }
    }

    /// Shows a project's sessions, reading its tiers the first time.
    public func expand(projectKey: String) {
        guard !expanded.contains(projectKey) else { return }
        expanded.append(projectKey)
        if let readers { readGroup(projectKey, readers) }
        publish()
    }

    /// Hides a project's sessions; what was read stays.
    public func collapse(projectKey: String) {
        expanded.removeAll { $0 == projectKey }
        publish()
    }

    public func loadMoreSessions(projectKey: String, tier: NavigationProjectTier) async {
        guard expanded.contains(projectKey), let page = readers?.groups[projectKey]?.page(tier) else { return }
        let state = page.state
        guard !state.loading, !state.failed, state.loaded, state.remaining > 0 else { return }
        await page.more()
    }

    // MARK: Archive

    /// Whether `row` can be archived or unarchived from here: a session of
    /// its own whose ref the hub's navigation can confirm the change by.
    public func canArchive(_ row: BoardRow) -> Bool {
        BoardArchive.target(row.summary) != nil
    }

    /// A stopped session can be archived from its conversation. A source
    /// going offline does not stop its sessions.
    public func stoppedSessionToArchive(_ ref: String) async -> BoardRow? {
        let generation = session.generation
        guard session.servesNavigationReads,
            let location = try? await BoardOrganization(session: session).location(ref),
            session.generation == generation, !Task.isCancelled,
            location.topLevel, location.tier != BoardArchive.archivedTier,
            let row = location.session, row.ref == ref, !row.offline, !row.dormant,
            BoardArchive.target(row) != nil
        else { return nil }
        switch Attention.normalize(row.state) {
        case WireSessionState.ended, WireSessionState.notLoaded: return BoardClassifier().row(row)
        default: return nil
        }
    }

    /// An archive or unarchive of `row` is on its way or unresolved; the
    /// row dims until the hub's navigation settles it.
    public func isArchiving(_ row: BoardRow) -> Bool {
        guard let archivingSessionID else { return false }
        return BoardArchive.target(row.summary) == archivingSessionID
    }

    /// Archives `row` through the journal and confirms it against the
    /// hub's navigation. Port of `archiveRow` in
    /// `mobile-native/src/board/rowSwipes.ts`. Undo is `unarchive`.
    public func archive(_ row: BoardRow) async -> BoardArchiveOutcome {
        await setArchived(row, true)
    }

    /// Unarchives `row`, as `archive` archives it.
    public func unarchive(_ row: BoardRow) async -> BoardArchiveOutcome {
        await setArchived(row, false)
    }

    private func setArchived(_ row: BoardRow, _ archived: Bool) async -> BoardArchiveOutcome {
        guard let id = BoardArchive.target(row.summary), actions.free else { return .notTaken }
        let params = ArchiveParams(kind: .session, id: id, archived: archived)
        guard await actions.archive(params, current: organizationScope()) else { return .notTaken }
        archiveRequested?(row.ref, archived)
        search.refresh()
        if actions.free, actions.state.recovery == nil { return .confirmed }
        // The change is settled once, and the row then shows wherever the
        // hub has it.
        Task { await reconcileOrganization() }
        return .unconfirmed
    }

    /// Settles a change the journal holds, while the Board is on screen and
    /// connected.
    private func reconcileOrganization() async {
        await actions.reconcile(current: organizationScope())
    }

    /// The test a change's steps pass while its binding holds: the same
    /// connection, ready, with the Board on screen and the app in front.
    private func organizationScope() -> @MainActor () -> Bool {
        let binding = organizationBinding
        return { [weak self] in
            guard let self else { return false }
            return binding == organizationBinding && organizationOpen
        }
    }

    /// The Board is bound, on screen, in front, and connected.
    private var organizationOpen: Bool {
        readers != nil && observers > 0 && !paused && session.isConnectionReady
    }

    private func organizationChanged() {
        let next = actions.archivingSessionID
        if archivingSessionID != next { archivingSessionID = next }
    }

    private var navigationRead: NavigationRead {
        { [weak self] params in
            guard let self else { throw CancellationError() }
            return try await session.call(.evenerNavigationRead, params)
        }
    }

    // MARK: Seen

    /// The person opened a row: mark it read through its turn end and, on a
    /// hub that tracks seen-through marks, its last motion.
    public func opened(ref: String) {
        guard let row = fleetRow(ref) else { return }
        markRead(row)
    }

    /// The conversation for `ref` came to the front. Keep the visit while it
    /// stays there, tell it what the conversation loads, and call `leave()`
    /// when it goes. A visit observes the Board until it leaves, since the
    /// motion it marks comes from the Board's activity poll.
    public func visit(ref: String) -> SessionSeenVisit {
        let visit = SessionSeenVisit(ref: ref, board: self, observation: observe())
        visits.append(visit)
        visit.boardChanged()
        return visit
    }

    func endVisit(_ visit: SessionSeenVisit) {
        visits.removeAll { $0 === visit }
    }

    func isSeen(_ row: NavigationSessionSummary) -> Bool {
        seenMarks.isSeenOnHub(row) ?? true
    }

    /// The session's tree moved after the hub's seen mark for it, or this
    /// device's newer pending one.
    func movedSinceSeen(_ row: NavigationSessionSummary) -> Bool {
        guard let moved = lastMovedAt(row.ref), let mark = HubTimestamp.milliseconds(row.seenThrough) else {
            return false
        }
        return moved > max(mark, seenMarks.pendingSeenThrough(row.ref) ?? 0)
    }

    /// When the session's tree last moved, from a fresh activity read.
    func lastMovedAt(_ ref: String) -> Int64? {
        guard let moved = activity.activity(ref)?.lastMovedAt, moved > 0 else { return nil }
        return Int64(moved)
    }

    /// Marks a row read through the later of its turn end and, on a hub that
    /// tracks seen-through marks, its last motion.
    func markRead(_ row: NavigationSessionSummary) {
        let ended = HubTimestamp.milliseconds(row.turnEndedAt) ?? 0
        let moved = row.seenThrough != nil ? lastMovedAt(row.ref) ?? 0 : 0
        let through = max(ended, moved)
        if through > 0 { seenMarks.markSeen([(row.ref, through)]) }
    }

    func markSeen(ref: String, through: Int64) {
        seenMarks.markSeen([(ref, through)])
    }

    /// The hub's row for `ref` in any list the Board has loaded.
    func fleetRow(_ ref: String) -> NavigationSessionSummary? {
        loadedSummaries.first { $0.ref == ref }
    }

    /// Navigation publishes top-level rows. Older search replies do not mark
    /// the ancestry of message hits, so only these already known refs qualify.
    public var knownSearchRoots: Set<String> { Set(loadedSummaries.map(\.ref)) }

    private var loadedSummaries: [NavigationSessionSummary] {
        guard let readers else { return [] }
        var rows = shown(readers.live, kept.live).rows + shown(readers.needsYou, kept.needsYou).rows
        for page in readers.categories.values { rows += page.state.rows }
        for group in readers.groups.values { rows += group.current.state.rows + group.recent.state.rows }
        return rows
    }

    // MARK: Binding

    private struct Readers {
        let generation: Int
        let live: NavigationPageReader<NavigationSessionSummary>
        let needsYou: NavigationPageReader<NavigationSessionSummary>
        let pins: NavigationPageReader<NavigationPinSectionDescriptor>
        let manifest: ManifestReader
        var categories: [String: NavigationPageReader<NavigationSessionSummary>] = [:]
        var catalog: NavigationPageReader<NavigationProjectSummary>?
        /// An older hub's test-run catalog, read alongside the chosen one.
        var legacyCatalog: NavigationPageReader<NavigationProjectSummary>?
        var groups: [String: ProjectGroupReaders] = [:]

        /// Every paged reader the Board itself keeps current.
        var pages: [any BoardPagedReader] {
            var pages = boardPages
            if let catalog { pages.append(catalog) }
            if let legacyCatalog { pages.append(legacyCatalog) }
            return pages
        }

        /// The paged readers whose failure the Board retries by rebinding:
        /// all but the project browser's.
        var boardPages: [any BoardPagedReader] {
            [live, needsYou, pins] + Array(categories.values)
        }
    }

    /// What the Board showed when its last connection went away, per list,
    /// until the current connection's read of that list lands.
    private struct Kept {
        var live: NavigationPageState<NavigationSessionSummary>?
        var needsYou: NavigationPageState<NavigationSessionSummary>?
        var pins: NavigationPageState<NavigationPinSectionDescriptor>?
        var categories: [String: NavigationPageState<NavigationSessionSummary>] = [:]
        var catalog: NavigationPageState<NavigationProjectSummary>?
        var legacyCatalog: NavigationPageState<NavigationProjectSummary>?
        var groups: [String: (current: NavigationPageState<NavigationSessionSummary>?, recent: NavigationPageState<NavigationSessionSummary>?)] = [:]
        var manifest: NavigationManifest?

        var isEmpty: Bool {
            live == nil && needsYou == nil && pins == nil && categories.isEmpty && catalog == nil
                && legacyCatalog == nil && groups.isEmpty && manifest == nil
        }
    }

    /// A ready connection: keep what is shown, replace the readers, and read.
    /// A hub that no longer serves navigation reads nothing, and what the
    /// Board showed stays, retained, as across any reconnect.
    private func bind() {
        guard session.servesNavigationReads else {
            servesNavigation = false
            if let readers { kept = keep(readers) }
            unbind()
            updatePolling()
            publish()
            return
        }
        servesNavigation = true
        retry?.cancel()
        retry = nil
        retries = 0
        if let readers { kept = keep(readers) }
        unbind()
        let generation = session.generation
        let read: NavigationRead = { [weak self] params in
            guard let self else { throw CancellationError() }
            return try await session.call(.evenerNavigationRead, params)
        }
        let readers = Readers(
            generation: generation,
            live: sessionReader(.section(.live, offset: 0, limit: NavigationResourceKey.sectionLimit), read),
            needsYou: sessionReader(.section(.needsYou, offset: 0, limit: NavigationResourceKey.sectionLimit), read),
            pins: NavigationPageReader(
                key: .pinCatalog(offset: 0, limit: NavigationResourceKey.catalogLimit),
                read: read,
                materialize: { NavigationCodec.pinSections($0) },
                identity: \.id,
                onChange: { [weak self] in self?.publish() }
            ),
            manifest: ManifestReader(read: read, onChange: { [weak self] in
                guard let self, session.generation == generation else { return }
                manifestSourcesChanged?(self.readers?.manifest.state.manifest?.sources)
                publish()
            })
        )
        self.readers = readers
        if projectsShown { attachCatalog() }
        for key in expanded { readGroup(key, readers) }
        if paused {
            for page in self.readers?.pages ?? [] { page.cancel() }
            readers.manifest.pause()
        } else {
            for page in readers.pages { Task { await page.refresh() } }
            readers.manifest.start()
        }
        updatePolling()
        seenMarks.flush(connection: generation)
        // The Board rebinds on its own retries and on missed notifications
        // too; only a new connection is news to the search and a new
        // organization binding.
        if boundGeneration != generation {
            boundGeneration = generation
            search.connectionChanged(ready: true)
            organizationBindingMoved()
        }
        publish()
    }

    private func unbind() {
        guard let readers else { return }
        self.readers = nil
        if needsYouWalked { needsYouWalked = false }
        manifestSourcesChanged?(nil)
        for page in readers.pages { page.cancel() }
        for group in readers.groups.values { group.cancel() }
        readers.manifest.dispose()
        seenMarks.flush(connection: nil)
    }

    private func keep(_ readers: Readers) -> Kept {
        func kept<Row>(_ reader: NavigationPageReader<Row>, _ previous: NavigationPageState<Row>?)
            -> NavigationPageState<Row>?
        {
            var page = shown(reader, previous)
            guard page.loaded else { return nil }
            page.loading = false
            return page
        }
        var next = Kept()
        next.live = kept(readers.live, self.kept.live)
        next.needsYou = kept(readers.needsYou, self.kept.needsYou)
        next.pins = kept(readers.pins, self.kept.pins)
        for (id, reader) in readers.categories {
            next.categories[id] = kept(reader, self.kept.categories[id])
        }
        if let catalog = readers.catalog { next.catalog = kept(catalog, self.kept.catalog) }
        if let catalog = readers.legacyCatalog { next.legacyCatalog = kept(catalog, self.kept.legacyCatalog) }
        // Only an expanded project is read again by the next connection; a
        // collapsed one's rows would never be replaced, so they are not kept.
        for (key, group) in readers.groups where expanded.contains(key) {
            let previous = self.kept.groups[key]
            next.groups[key] = (kept(group.current, previous?.current), kept(group.recent, previous?.recent))
        }
        next.manifest = readers.manifest.state.loaded ? readers.manifest.state.manifest : self.kept.manifest
        return next
    }

    private func sessionReader(_ key: NavigationResourceKey, _ read: @escaping NavigationRead)
        -> NavigationPageReader<NavigationSessionSummary>
    {
        NavigationPageReader(
            key: key,
            read: read,
            materialize: { NavigationCodec.sessions($0) },
            identity: \.ref,
            onChange: { [weak self] in self?.publish() }
        )
    }

    private func attachCatalog() {
        let catalog = projectReader(visibleCatalog)
        readers?.catalog = catalog
        if paused { catalog.cancel() } else { Task { await catalog.refresh() } }
    }

    private func projectReader(_ catalog: NavigationCatalog) -> NavigationPageReader<NavigationProjectSummary> {
        NavigationPageReader(
            key: .catalog(catalog, offset: 0, limit: Self.projectCatalogLimit),
            read: { [weak self] params in
                guard let self else { throw CancellationError() }
                return try await session.call(.evenerNavigationRead, params)
            },
            materialize: { NavigationCodec.projects($0) },
            identity: \.key,
            onChange: { [weak self] in self?.publish() }
        )
    }

    /// Both views share the older hub's reader, including all loaded pages.
    private func followLegacyCatalog(_ manifest: NavigationManifest?) {
        guard projectsShown, (manifest?.catalogs.testRuns.count ?? 0) > 0 else {
            guard let legacy = readers?.legacyCatalog else { return }
            readers?.legacyCatalog = nil
            kept.legacyCatalog = nil
            legacy.cancel()
            return
        }
        guard readers?.legacyCatalog == nil else { return }
        let legacy = projectReader(.testRuns)
        readers?.legacyCatalog = legacy
        if paused { legacy.cancel() } else { Task { await legacy.refresh() } }
    }

    private func readGroup(_ projectKey: String, _ readers: Readers) {
        if let group = readers.groups[projectKey] {
            guard group.sourceCatalog != projectSource(projectKey) else {
                if !paused { group.refreshUnloaded() }
                return
            }
            group.cancel()
        }
        let read: NavigationRead = { [weak self] params in
            guard let self else { throw CancellationError() }
            return try await session.call(.evenerNavigationRead, params)
        }
        let source = projectSource(projectKey)
        let wireKey = wireProjectKey(projectKey)
        let group = ProjectGroupReaders(
            current: sessionReader(
                .projectPage(projectKey: wireKey, tier: .current, offset: 0, limit: Self.projectPageLimit, catalog: source, order: effectiveProjectOrder), read),
            recent: sessionReader(
                .projectPage(projectKey: wireKey, tier: .recent, offset: 0, limit: Self.projectPageLimit, catalog: source, order: effectiveProjectOrder), read)
        )
        self.readers?.groups[projectKey] = group
        if paused { group.cancel() } else { group.refreshUnloaded() }
    }

    /// `mobile-native/src/projectBrowser.ts` reads the catalog 50 projects
    /// at a time and each tier 20 sessions at a time.
    static let projectCatalogLimit = 50
    static let projectPageLimit = 20

    // MARK: Invalidations

    private func invalidate(_ payload: NavigationInvalidatedPayload) {
        // A session that moved on the Board may have moved in a search's
        // answer too: archived, finished, or started needing the person.
        search.refresh()
        guard let readers else { return }
        for page in readers.pages { page.invalidate(payload) }
        for group in readers.groups.values {
            group.current.invalidate(payload)
            group.recent.invalidate(payload)
        }
        readers.manifest.invalidate(payload)
    }

    // MARK: Publishing

    /// Needs you, the pin catalog, and each pinned section must be complete,
    /// so each is paged until the hub has no more rows.
    private func fill(_ page: some BoardPagedReader) {
        guard !paused else { return }
        let state = page.pageStatus
        if state.loaded, !state.loading, !state.failed, !state.stale, state.remaining > 0 {
            Task { await page.more() }
        }
    }

    private func fillAll() {
        guard let readers else { return }
        fill(readers.needsYou)
        fill(readers.pins)
        for page in readers.categories.values { fill(page) }
        if !search.query.isEmpty {
            if let catalog = readers.catalog { fill(catalog) }
            if let legacy = readers.legacyCatalog { fill(legacy) }
        }
    }

    private func publish() {
        if var readers {
            // A fresh read that landed replaces what the last connection
            // showed.
            if readers.live.state.loaded {
                kept.live = nil
                loaded = true
            }
            if readers.needsYou.state.loaded {
                kept.needsYou = nil
                // Its pages are walked to the end; one that cannot be read
                // stops the walk, and what has landed is the Board.
                let walked = readers.needsYou.state.remaining == 0 || readers.needsYou.state.failed
                if walked, !needsYouLoaded { needsYouLoaded = true }
                let read = readers.needsYou.state.remaining == 0
                if needsYouWalked != read { needsYouWalked = read }
            }
            if readers.pins.state.loaded { kept.pins = nil }
            if readers.manifest.state.loaded { kept.manifest = nil }
            if let catalog = readers.catalog, catalog.state.loaded { kept.catalog = nil }
            if let legacy = readers.legacyCatalog, legacy.state.loaded { kept.legacyCatalog = nil }
            for (key, group) in readers.groups {
                if group.current.state.loaded { kept.groups[key]?.current = nil }
                if group.recent.state.loaded { kept.groups[key]?.recent = nil }
                if kept.groups[key].map({ $0.current == nil && $0.recent == nil }) == true { kept.groups[key] = nil }
            }
            followCatalog(&readers)
            self.readers = readers
            fillAll()
            saveSnapshot(readers)
        }
        derive()
        if let readers {
            for key in expanded
            where projectSources[key] != nil && readers.groups[key]?.sourceCatalog != projectSources[key] {
                readGroup(key, readers)
            }
        }
        scheduleRetry()
    }

    // MARK: The snapshot

    /// Shows what the last launch saved, retained like rows kept across a
    /// reconnect, until this launch's reads of the same lists land.
    private func restoreSnapshot() {
        guard let snapshot = try? persistence.load(BoardSnapshot.self, forKey: snapshotKey) else { return }
        savedSnapshot = snapshot
        kept.live = .landed(snapshot.live)
        kept.needsYou = .landed(snapshot.needsYou)
        kept.manifest = snapshot.manifest
        derive()
    }

    /// Saves Live and Needs you once both are fresh, with the manifest when
    /// it is.
    private func saveSnapshot(_ readers: Readers) {
        guard readers.live.state.loaded, readers.needsYou.state.loaded else { return }
        var snapshot = BoardSnapshot(
            live: readers.live.state.rows, needsYou: readers.needsYou.state.rows,
            manifest: readers.manifest.state.loaded ? readers.manifest.state.manifest : savedSnapshot?.manifest,
            updatedAt: savedSnapshot?.updatedAt)
        guard snapshot != savedSnapshot || snapshot.updatedAt == nil else { return }
        snapshot.updatedAt = clock.wallTime()
        do {
            try persistence.save(snapshot, forKey: snapshotKey)
            savedSnapshot = snapshot
        } catch {
            // Keep showing the live Board and retry on the next refresh.
        }
    }

    /// Keeps one reader per section the shown catalog lists, and forgets the
    /// kept rows of a section that left it or whose fresh read landed.
    private func followCatalog(_ readers: inout Readers) {
        let listed = shown(readers.pins, kept.pins).rows.map(\.id)
        let listedSet = Set(listed)
        for (id, page) in readers.categories where !listedSet.contains(id) {
            readers.categories[id] = nil
            page.cancel()
        }
        for id in listed where readers.categories[id] == nil {
            let page = sessionReader(
                .pinSection(id: id, offset: 0, limit: NavigationResourceKey.sectionLimit),
                { [weak self] params in
                    guard let self else { throw CancellationError() }
                    return try await session.call(.evenerNavigationRead, params)
                })
            readers.categories[id] = page
            if paused { page.cancel() } else { Task { await page.refresh() } }
        }
        kept.categories = kept.categories.filter { id, _ in
            listedSet.contains(id) && readers.categories[id]?.state.loaded != true
        }
    }

    /// Live, Needs you and the manifest as shown: the fresh reads once they
    /// land, what was kept until then.
    @discardableResult
    private func deriveLists(
        live liveSummaries: NavigationPageState<NavigationSessionSummary>,
        needsYou needsYouSummaries: NavigationPageState<NavigationSessionSummary>,
        manifest nextManifest: NavigationManifest?
    ) -> BoardClassifier {
        let classifier = BoardClassifier(
            needsYouSection: needsYouSummaries.rows,
            isSeen: { [unowned self] in isSeen($0) },
            movedSinceSeen: { [unowned self] in movedSinceSeen($0) },
            activity: { [activity] in activity.activity($0) },
            sinceRead: activity.sinceFreshRead ?? .zero
        )
        if manifest != nextManifest { manifest = nextManifest }
        let nextBands = classifier.bands(live: liveSummaries.rows, needsYou: needsYouSummaries.rows, order: liveOrder)
        if bands != nextBands { bands = nextBands }
        var nextLive = liveSummaries.mapRows(classifier.row)
        nextLive.rows = liveOrder.sorted(nextLive.rows)
        if live != nextLive { live = nextLive }
        return classifier
    }

    private func derive() {
        guard let manifestState = readers?.manifest.state else {
            // Before the first connection binds, only kept rows can show:
            // those a relaunch restored.
            if let keptLive = kept.live {
                deriveLists(live: keptLive, needsYou: kept.needsYou ?? NavigationPageState(), manifest: kept.manifest)
            }
            reading = false
            failed = false
            retained = !kept.isEmpty
            return
        }
        let manifest = manifestState.loaded ? manifestState.manifest : kept.manifest
        followLegacyCatalog(manifest)
        // Capture the readers after the manifest adds or removes the legacy catalog.
        guard let readers else { return }
        let classifier = deriveLists(
            live: shown(readers.live, kept.live), needsYou: shown(readers.needsYou, kept.needsYou), manifest: manifest)

        let pins = shown(readers.pins, kept.pins)
        let nextPins = pins.rows.map { descriptor in
            BoardPinSection(
                descriptor: descriptor,
                page: (readers.categories[descriptor.id].map { shown($0, kept.categories[descriptor.id]) }
                    ?? kept.categories[descriptor.id] ?? NavigationPageState()).mapRows(classifier.row)
            )
        }
        if pinSections != nextPins { pinSections = nextPins }

        let selectedCatalog = readers.catalog.map { shown($0, kept.catalog) } ?? kept.catalog ?? NavigationPageState()
        let legacyCatalog = readers.legacyCatalog.map { shown($0, kept.legacyCatalog) } ?? kept.legacyCatalog
        let (catalog, nextSources) = showProjectsPage(selectedCatalog, legacyCatalog)
        if projects != catalog { projects = catalog }
        if projectSources != nextSources { projectSources = nextSources }
        let nextGroups = catalog.rows.compactMap { project -> BoardProjectGroup? in
            let group = readers.groups[project.key]
            let previous = kept.groups[project.key]
            guard group != nil || previous != nil else { return nil }
            let current = group.map { shown($0.current, previous?.current) } ?? previous?.current ?? NavigationPageState()
            let recent = group.map { shown($0.recent, previous?.recent) } ?? previous?.recent ?? NavigationPageState()
            return BoardProjectGroup(
                project: project,
                order: projectOrder,
                expanded: expanded.contains(project.key),
                current: current.mapRows(classifier.row),
                recent: recent.mapRows(classifier.row)
            )
        }
        if projectGroups != nextGroups { projectGroups = nextGroups }

        let statuses = readers.pages.map(\.pageStatus) + readers.groups.values.flatMap(\.statuses)
        let nextReading = statuses.contains { $0.loading } || readers.manifest.state.loading
        if reading != nextReading { reading = nextReading }
        // A failed project read is retried by the project browser's own
        // rules (`retryProjectReads`), never by rebinding the Board.
        let nextFailed = readers.boardPages.contains { $0.pageStatus.failed } || readers.manifest.state.failed
        if failed != nextFailed { failed = nextFailed }
        let nextRetained = !kept.isEmpty
        if retained != nextRetained { retained = nextRetained }

        // A pending mark is pruned once a loaded row shows it landed, so only
        // a change to the loaded rows can prune one.
        let loadedRows = loadedSummaries
        if loadedRows != prunedAgainst {
            prunedAgainst = loadedRows
            seenMarks.prune(loadedRows)
        }
        for visit in visits { visit.boardChanged() }
    }

    /// The chosen catalog's page and, on an older hub, its test-run projects
    /// placed by their own archive status. Each source keeps its own pages,
    /// retries, and reconnects; a failed read adds nothing and blanks nothing.
    private func showProjectsPage(
        _ selected: NavigationPageState<NavigationProjectSummary>,
        _ legacy: NavigationPageState<NavigationProjectSummary>?
    ) -> (page: NavigationPageState<NavigationProjectSummary>, sources: [String: NavigationCatalog]) {
        var sources = Dictionary(uniqueKeysWithValues: selected.rows.map { ($0.key, visibleCatalog) })
        guard let legacy else { return (selected, sources) }
        var page = selected
        let archived = visibleCatalog == .archivedProjects
        var keys = Set(page.rows.map(\.key))
        for var row in legacy.rows where row.isArchived == archived {
            if row.key == "no-project" { row.key = Self.legacyFolder }
            guard keys.insert(row.key).inserted else { continue }
            page.rows.append(row)
            sources[row.key] = .testRuns
        }
        page.loaded = selected.loaded || legacy.loaded
        page.remaining += legacy.remaining
        page.loading = selected.loading || legacy.loading
        page.failed = selected.failed || legacy.failed
        page.stale = selected.stale || legacy.stale
        return (page, sources)
    }

    /// While a read has failed on a ready connection, retry after a backoff
    /// that grows with each attempt: an idle fleet sends no invalidations,
    /// so nothing else would retry it. The retry waits while another read is
    /// out, and a clean Board starts the count over.
    private func scheduleRetry() {
        let searchCatalogFailed = !search.query.isEmpty && projects.failed
        let needsRetry = failed || searchCatalogFailed
        if loaded, !retained, !needsRetry, !reading { retries = 0 }
        guard needsRetry, !reading, !paused, readers != nil else {
            if !needsRetry {
                retry?.cancel()
                retry = nil
            }
            return
        }
        guard retry == nil else { return }
        let delay = RetryBackoff.delay(afterFailures: retries + 1)
        retry = Task { [weak self, clock] in
            do { try await clock.sleep(for: delay) } catch { return }
            guard let self else { return }
            self.retry = nil
            if let live = self.readers?.live, live.state.failed, live.state.loaded {
                // Only this reader knows how far the failed page reached.
                self.retries += 1
                await live.refresh()
                return
            }
            let count = self.retries + 1
            if self.failed { self.bind() } else { self.retryProjectReads() }
            self.retries = count
        }
    }
}

/// Something showing the Board, from `BoardStore.observe()` until `end()`.
@MainActor
public final class BoardObservation {
    private weak var board: BoardStore?
    private var ended = false

    init(board: BoardStore) {
        self.board = board
    }

    /// The Board is no longer shown here. Ending twice ends once.
    public func end() {
        guard !ended else { return }
        ended = true
        board?.endObservation()
    }
}

/// A pinned section and its sessions.
public struct BoardPinSection: Identifiable, Hashable, Sendable {
    public let descriptor: NavigationPinSectionDescriptor
    public let page: NavigationPageState<BoardRow>
    public var id: String { descriptor.id }
}

extension NavigationProjectSummary {
    public var boardHosts: [String] { sources.isEmpty ? [LaunchHost.local] : sources }
}

/// A catalog project and the sessions read for it.
public struct BoardProjectGroup: Identifiable, Hashable, Sendable {
    public let project: NavigationProjectSummary
    public var order: ProjectSessionOrder = .created
    public let expanded: Bool
    /// Sessions of the last day.
    public let current: NavigationPageState<BoardRow>
    /// Sessions before it.
    public let recent: NavigationPageState<BoardRow>
    public var id: String { project.key }

    /// The current and recent sessions, each once.
    public var sessions: [BoardRow] {
        var seen: Set<String> = []
        return order.sorted((current.rows + recent.rows).filter { seen.insert($0.ref).inserted })
    }
}

extension ProjectSessionOrder {
    func sorted(_ rows: [BoardRow]) -> [BoardRow] {
        let stamped = rows.map { row in
            let updated = row.updatedAt
            let created = row.createdAt ?? updated ?? .distantPast
            // A live Project Manager leads its section ahead of the date order.
            let manager = row.summary.live && row.summary.manager && row.summary.projectManager
            return (
                row: row, manager: manager, created: created,
                stamp: self == .lastActivity ? updated ?? created : created
            )
        }
        return stamped.sorted { lhs, rhs in
            if lhs.manager != rhs.manager { return lhs.manager }
            if lhs.stamp != rhs.stamp { return lhs.stamp > rhs.stamp }
            if lhs.created != rhs.created { return lhs.created > rhs.created }
            // The hub's order is authoritative when it supplies no dates.
            if lhs.stamp == .distantPast { return false }
            let titles = lhs.row.title.localizedCaseInsensitiveCompare(rhs.row.title)
            if titles != .orderedSame { return titles == .orderedAscending }
            if lhs.row.title != rhs.row.title { return lhs.row.title < rhs.row.title }
            return lhs.row.ref < rhs.row.ref
        }.map(\.row)
    }
}

/// A project's two navigation tiers.
@MainActor
final class ProjectGroupReaders {
    let current: NavigationPageReader<NavigationSessionSummary>
    let recent: NavigationPageReader<NavigationSessionSummary>

    init(current: NavigationPageReader<NavigationSessionSummary>, recent: NavigationPageReader<NavigationSessionSummary>) {
        self.current = current
        self.recent = recent
    }

    func page(_ tier: NavigationProjectTier) -> NavigationPageReader<NavigationSessionSummary> {
        switch tier {
        case .current: current
        case .recent: recent
        }
    }

    var statuses: [NavigationPageStatus] { [current.pageStatus, recent.pageStatus] }

    var sourceCatalog: NavigationCatalog? {
        guard case .projectPage(_, _, _, _, let catalog, _) = current.resourceKey else { return nil }
        return catalog
    }

    /// Reads each tier that has neither loaded nor a read out.
    func refreshUnloaded() {
        for page in [current, recent] where !page.state.loaded && !page.state.loading {
            Task { await page.refresh() }
        }
    }

    func cancel() {
        current.cancel()
        recent.cancel()
    }

    func resume() {
        current.resume()
        recent.resume()
    }
}

/// The flags of a page, whatever its rows.
struct NavigationPageStatus {
    var loaded: Bool
    var remaining: Int
    var loading: Bool
    var failed: Bool
    var stale: Bool
}

/// What the Board drives on each of its readers, whatever their rows.
@MainActor
protocol BoardPagedReader: AnyObject {
    var pageStatus: NavigationPageStatus { get }
    func invalidate(_ payload: NavigationInvalidatedPayload)
    func cancel()
    func resume()
    @discardableResult func refresh() async -> Bool
    func more() async
}

extension NavigationPageReader: BoardPagedReader {
    var pageStatus: NavigationPageStatus {
        NavigationPageStatus(
            loaded: state.loaded, remaining: state.remaining, loading: state.loading, failed: state.failed,
            stale: state.stale)
    }
}

/// The Board's last fresh Live and Needs you lists and its manifest, as saved
/// for the next launch to show before the hub answers.
struct BoardSnapshot: Codable, Equatable {
    var live: [NavigationSessionSummary]
    var needsYou: [NavigationSessionSummary]
    var manifest: NavigationManifest?
    var updatedAt: Date?
}

extension NavigationPageState {
    /// A page read earlier, holding `rows`.
    static func landed(_ rows: [Row]) -> NavigationPageState {
        var page = NavigationPageState()
        page.loaded = true
        page.rows = rows
        return page
    }

    func mapRows<Other>(_ transform: (Row) -> Other) -> NavigationPageState<Other> {
        var page = NavigationPageState<Other>()
        page.loaded = loaded
        page.rows = rows.map(transform)
        page.remaining = remaining
        page.loading = loading
        page.failed = failed
        page.stale = stale
        return page
    }
}

/// The fresh reader's page once it has loaded, the kept copy until then.
/// The kept rows carry the fresh reader's loading and failure, so the Board
/// says what the current connection's read is doing.
@MainActor
private func shown<Row>(_ reader: NavigationPageReader<Row>, _ kept: NavigationPageState<Row>?)
    -> NavigationPageState<Row>
{
    let fresh = reader.state
    if fresh.loaded { return fresh }
    guard var kept else { return fresh }
    kept.loading = fresh.loading
    kept.failed = fresh.failed
    return kept
}

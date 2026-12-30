import AppWire
import AppWireTypes
import Foundation
import Observation

// Port of appwire-client/typescript/sessionActivityStore.ts without the
// pushed-delegate merge: every `evener/delegate/updated` frame is treated as
// ineligible (the reference's `pushEligible` false), so delegate changes land
// through the activity invalidation's reread, exactly as they do against a
// source that predates the push. That leaves out the frame buffer, the
// boot-generation and hold-sample attribution, and announced epochs, which
// exist only to order pushed frames against reads.

/// How one activity read is going.
public struct ActivityReadState: Hashable, Sendable {
    /// A read is in flight.
    public var loading = false
    /// More is owed: a read waits for the connection, a source is catching
    /// up, or a walk has not reconciled yet.
    public var pending = false
    public var failure: ActivityFailure?
    /// The source cannot serve this read as it stands.
    public var unavailable = false
    /// No automatic retry will run; an explicit refresh or a changed
    /// condition tries again.
    public var permanent = false

    public init() {}
}

extension ActivityFailure: Hashable {
    public func hash(into hasher: inout Hasher) {
        switch self {
        case .hub(let error):
            hasher.combine(0)
            hasher.combine(error.code)
            hasher.combine(error.evenerErrorInfo)
        case .connection(let error):
            hasher.combine(1)
            hasher.combine(error)
        case .unreadable:
            hasher.combine(2)
        }
    }
}

/// One paged collection as loaded: its rows, and how complete they are.
public struct ActivityCollection<Row: Hashable & Sendable>: Hashable, Sendable {
    public var rows: [Row] = []
    public var context: SessionActivityContext?
    /// The rows are the whole collection, with no unresolved source issue.
    public var complete = false
    /// A cursor to load more from.
    public var hasMore = false
    /// Sources that could not answer; rows they own may be missing.
    public var issues: [SessionActivityIssue] = []
    public var read = ActivityReadState()

    public init() {}
}

/// The collections a view can observe.
public enum ActivityCollectionKind: Sendable, CaseIterable {
    case delegates, jobs, watches
}

/// A view's demand on an activity resource. Release it when the view goes away;
/// dropping the last reference releases it too.
@MainActor
public final class ActivityObservation {
    private var onRelease: (() -> Void)?

    init(_ onRelease: @escaping () -> Void) {
        self.onRelease = onRelease
    }

    isolated deinit {
        release()
    }

    /// Gives up the demand. Later calls do nothing.
    public func release() {
        let release = onRelease
        onRelease = nil
        release?()
    }
}

/// One session's activity (its summary counts, delegates, jobs, and watches)
/// for one scope: delegates use `.subtree`, jobs and watches `.session`.
///
/// The summary is read while observed or after `start()`; a collection is read while
/// something observes it. Reads coalesce, one per resource in flight; a
/// reread walks pages until it passes the last row on screen before it
/// trusts the result to say what is gone; failures retry with capped
/// backoff; a context naming another session resets everything.
@MainActor
@Observable
public final class SessionActivityStore {
    public let ref: String
    public let scope: SessionActivityScope

    /// The newest context a response carried.
    public private(set) var context: SessionActivityContext?
    /// What the shared thread subscription knows, qualified by this store's
    /// session and the status frames it has seen. Nil until known.
    public private(set) var runtime: ThreadSubscriptionMetadata?
    public private(set) var summary: SessionActivitySummary?
    public private(set) var summaryState = ActivityReadState()
    public private(set) var delegates = ActivityCollection<SessionDelegate>()
    public private(set) var jobs = ActivityCollection<JobActivityJob>()
    public private(set) var watches = ActivityCollection<SessionWatch>()

    @ObservationIgnored let hub: any ActivityHub
    @ObservationIgnored private let subscriptions: any ThreadSubscriptions
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private let reads: [Resource: ResourceRead] = Dictionary(
        uniqueKeysWithValues: Resource.allCases.map { ($0, ResourceRead()) }
    )
    @ObservationIgnored private var lifetimeSummary: ActivityObservation?
    @ObservationIgnored private var listener: Task<Void, Never>?
    /// Whether reads may start: the connection was ready when this store
    /// last looked, and no read has since failed for want of it.
    @ObservationIgnored private var online = false
    @ObservationIgnored private var connectedGeneration: Int?
    @ObservationIgnored private var lease: (any ThreadSubscriptionLease)?
    @ObservationIgnored private var disposed = false
    /// Bumped by everything that makes a read in flight stale: a reconnect, a
    /// resync, a replaced session, disposal.
    private var generation = 0
    @ObservationIgnored private var runtimeThreadId: String?
    @ObservationIgnored private var statusRevision = 0
    @ObservationIgnored private var statusUpdate: ThreadSubscriptionStatus?
    /// The merge order each loaded delegate row reached, by row identity: a
    /// later read's row wins at an equal or higher revision. Scoped to the
    /// delegates read's epoch, because a replacement journal rebuilds
    /// revisions from 1.
    @ObservationIgnored private var appliedDelegates: [String: AppliedDelegate] = [:]
    /// Escalations still pending, so resolving one of several keeps the
    /// approval until the last leaves.
    @ObservationIgnored private var pendingEscalations: Set<String> = []
    /// Collections a read served since the last summary request went out.
    /// That summary can answer from before the hub counted them, so an
    /// unknown count it brings is read again.
    @ObservationIgnored private var warmedCounts: Set<Resource> = []

    /// `scope` must be `.session` or `.subtree`. A blank `ref` names no
    /// session: every read fails for good without asking the hub.
    public init(
        hub: any ActivityHub,
        subscriptions: any ThreadSubscriptions,
        ref: String,
        scope: SessionActivityScope = .session,
        clock: any SessionClock
    ) {
        precondition(scope == .session || scope == .subtree, "Unknown session activity scope")
        self.hub = hub
        self.subscriptions = subscriptions
        self.ref = ref
        self.scope = scope
        self.clock = clock
    }

    // MARK: Demand

    /// Reads the summary, and keeps it current while this store lives.
    public func start() {
        guard !disposed, lifetimeSummary == nil else { return }
        lifetimeSummary = observeSummary()
    }

    /// Reads the counts for this store's scope while the caller needs them.
    public func observeSummary() -> ActivityObservation {
        observe(resource: .summary)
    }

    /// Reads `kind` and keeps it current until the observation is released.
    public func observe(_ kind: ActivityCollectionKind) -> ActivityObservation {
        observe(resource: Resource(kind))
    }

    private func observe(resource: Resource) -> ActivityObservation {
        guard !disposed else { return ActivityObservation {} }
        let read = reads[resource]!
        read.observers += 1
        if read.observers == 1 { request(resource, .root) }
        return ActivityObservation { [weak self] in
            guard let self, !self.disposed else { return }
            read.observers -= 1
            if read.observers == 0 {
                // Whoever asked has gone, explicit loads included: the read in
                // flight drops its reply and nothing queued behind it runs.
                read.releases += 1
                self.stopReadDemand(read, rootQueued: false)
                read.oneShot = false
                read.refresh?.advance = false
                self.change(resource) { $0.pending = false }
            }
            self.releaseIdle()
        }
    }

    /// Reads `kind` once from the top, without keeping it current.
    public func load(_ kind: ActivityCollectionKind) async {
        await request(Resource(kind), .root, explicit: true)?.value
    }

    /// Reads the next page of `kind`, when there is one.
    public func loadMore(_ kind: ActivityCollectionKind) async {
        let resource = Resource(kind)
        guard reads[resource]!.cursor != nil else { return }
        await request(resource, .page, explicit: true)?.value
    }

    /// Whether the connection is ready for a read.
    public var isConnected: Bool { hub.isConnected }

    /// One of this session's jobs, read by its id and kept out of `jobs`,
    /// whose pages are the list's own. Nil when the hub gives none.
    func readJob(_ id: String) async -> JobActivityJob? {
        guard !disposed, hub.isConnected,
              let job = try? await hub.call(.evenerJobsGet, JobsGetParams(ref: ref, jobId: id)).data,
              job.jobId == id
        else { return nil }
        return job
    }

    public struct ScanID: Equatable, Sendable {
        fileprivate let context: SessionActivityContext
        fileprivate let readGeneration: Int
    }

    /// Names a walk of the rest of `collection`; nil when there is nothing to
    /// walk. A new read generation restarts a walk even for the same collection.
    public func scanID<Row>(for collection: ActivityCollection<Row>) -> ScanID? {
        guard collection.hasMore, !collection.read.unavailable,
              collection.read.failure == nil, let context = collection.context else { return nil }
        return ScanID(context: context, readGeneration: generation)
    }

    public func searchScanID<Row>(
        for collection: ActivityCollection<Row>, matching query: SessionObjectQuery
    ) -> ScanID? {
        query.isActive ? scanID(for: collection) : nil
    }

    /// Extend the shared collection for a search, stopping when its view leaves
    /// or the current read cannot advance. The observed store retries read failures.
    public func loadRemaining(_ kind: ActivityCollectionKind) async {
        guard !disposed, !Task.isCancelled, hub.isConnected else { return }
        let resource = Resource(kind)
        let read = reads[resource]!
        if let inFlight = read.inFlight {
            await inFlight.value
        } else if read.sessionId == nil {
            await load(kind)
        }
        let searchGeneration = generation
        var visited: Set<String> = []
        while !Task.isCancelled, !disposed, hub.isConnected, generation == searchGeneration,
              readState(resource).failure == nil, !readState(resource).unavailable,
              let cursor = read.cursor, visited.insert(cursor).inserted {
            await loadMore(kind)
        }
    }

    /// Find a watch within its receiving session without changing the owning scope.
    public func revealWatch(_ id: String, receiverRef: String) async {
        guard !disposed, !Task.isCancelled, hub.isConnected else { return }
        if watches.context == nil { await load(.watches) }
        var visited: Set<String> = []
        let context = watches.context
        while !Task.isCancelled, hub.isConnected, watches.context == context,
              watches.read.failure == nil,
              !watches.rows.contains(where: { $0.receiverRef == receiverRef && $0.watch.id == id }),
              let cursor = reads[.watches]?.cursor, visited.insert(cursor).inserted {
            await loadMore(.watches)
        }
    }

    /// A recorded ID can name a settled child outside the live roster. An ID
    /// repeated under two children is ambiguous, even across a page boundary.
    func lookupChild(_ id: String, sessionID: String?) async -> String? {
        guard !disposed, !Task.isCancelled else { return nil }
        if delegates.context == nil, hub.isConnected { await load(.delegates) }
        var visited: Set<String> = []
        while !Task.isCancelled, let context = delegates.context, context.ref == ref,
              sessionID == nil || sessionID == context.sessionId {
            if delegates.complete { return delegates.childRef(for: id, owner: ref) }
            guard hub.isConnected, delegates.read.failure == nil, let cursor = reads[.delegates]?.cursor,
                  visited.insert(cursor).inserted else { return nil }
            await loadMore(.delegates)
        }
        return nil
    }

    /// Rereads the summary and every observed collection, even after a
    /// permanent refusal.
    public func refresh() async {
        let tasks = Resource.allCases
            .filter { $0 == .summary || reads[$0]!.observers > 0 }
            .compactMap { request($0, .root, explicit: true) }
        for task in tasks { await task.value }
    }

    /// Stops every read and drops the subscription. Nothing a read in flight
    /// returns lands afterward.
    public func dispose() {
        if disposed { return }
        disposed = true
        lifetimeSummary = nil
        generation += 1
        for read in reads.values {
            stopReadDemand(read, rootQueued: false)
            read.boundary = nil
            read.refresh = nil
            read.observers = 0
        }
        lease?.release()
        lease = nil
        runtimeThreadId = nil
        statusUpdate = nil
        appliedDelegates.removeAll()
        runtime = nil
        listener?.cancel()
        listener = nil
    }

    // MARK: Connection

    private func listen() {
        if disposed || listener != nil { return }
        online = hub.isConnected
        connectedGeneration = nil
        let events = hub.activityEvents()
        listener = Task { [weak self] in
            for await event in events {
                guard let self, !Task.isCancelled else { return }
                self.handle(event)
            }
        }
    }

    private func handle(_ event: ActivityHubEvent) {
        guard !disposed else { return }
        switch event {
        case .connected(let connected):
            let known = connectedGeneration
            connectedGeneration = connected
            if let known, connected > known {
                connectionReplaced()
                online = true
                connectionReady()
            } else if !online {
                // A walk that found no connection ended at once: a new
                // generation starts it again.
                generation += 1
                online = true
                connectionReady()
            }
        case .missed:
            for resource in Resource.allCases where reads[resource]!.observers > 0 {
                request(resource, .root)
            }
        case .notification(let notification):
            invalidate(notification)
        }
    }

    /// The connection the store was reading through is gone: nothing in
    /// flight on it may land, and the subscription's facts are unknown until
    /// the next read.
    private func connectionReplaced() {
        generation += 1
        for read in reads.values {
            cancelTimer(read)
            cancelPace(read)
            read.refresh = nil
        }
        runtimeThreadId = nil
        statusUpdate = nil
        appliedDelegates.removeAll()
        runtime = seedEscalations(nil)
    }

    private func connectionReady() {
        for resource in Resource.allCases {
            let read = reads[resource]!
            if read.observers > 0 || read.rootQueued || read.pageQueued, !readState(resource).permanent {
                request(resource, .root)
            }
        }
    }

    // MARK: Reads

    @discardableResult
    private func request(_ resource: Resource, _ mode: ReadMode, explicit: Bool = false) -> Task<Void, Never>? {
        if disposed || (!explicit && readState(resource).permanent) { return nil }
        if ref.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            change(resource) { state in
                state.failure = .unreadable
                state.unavailable = true
                state.permanent = true
                state.pending = false
            }
            return nil
        }
        listen()
        let read = reads[resource]!
        cancelTimer(read)
        if explicit { read.oneShot = true }
        if mode == .root { read.rootQueued = true } else { read.pageQueued = true }
        if let inFlight = read.inFlight { return inFlight }
        if mode == .root { read.refresh = nil }
        guard online else {
            change(resource) { $0.pending = true }
            return nil
        }
        if explicit { read.failures = 0 }
        read.inFlightID += 1
        let id = read.inFlightID
        // Installed before anything is published, so a view reacting to the
        // publish joins this read instead of starting a second.
        let task = Task { [weak self] in
            guard let self else { return }
            await self.drain(resource)
            await self.finishDrain(resource, id)
        }
        read.inFlight = task
        change(resource) { state in
            state.loading = true
            state.failure = nil
            state.unavailable = false
            state.permanent = false
        }
        return task
    }

    private func finishDrain(_ resource: Resource, _ id: Int) async {
        let read = reads[resource]!
        guard read.inFlightID == id, read.inFlight != nil else { return }
        read.inFlight = nil
        // Demand queued after the drain's last check is carried into a new
        // read rather than dropped.
        if !disposed, online, read.rootQueued || read.pageQueued {
            await request(resource, read.rootQueued ? .root : .page, explicit: true)?.value
            return
        }
        read.oneShot = false
        change(resource) { $0.loading = false }
        releaseIdle()
    }

    private func drain(_ resource: Resource) async {
        let read = reads[resource]!
        while !disposed, online,
            read.rootQueued || read.pageQueued || ((read.refresh?.advance ?? false) && (read.observers > 0 || read.oneShot))
        {
            // Finish the admitted walk before servicing coalesced
            // invalidations; restarting at every change would starve later pages.
            let advancingRefresh = read.refresh?.advance ?? false
            let root = read.rootQueued && !advancingRefresh
            if root {
                read.rootQueued = false
            } else if advancingRefresh {
                read.refresh?.advance = false
            } else {
                read.pageQueued = false
            }
            if root, resource != .summary {
                // A stale cursor or reconnect restarts the walk, not its
                // displayed boundary: provisional rows never extend it.
                if read.boundary == nil { read.boundary = rows(of: resource).last?.identity }
                read.refresh = read.boundary == nil ? nil : RefreshWalk()
            }
            let cursor = root ? nil : read.cursor
            var readGeneration = generation
            let releases = read.releases
            // Stale once disposed, replaced, or released: nothing it does lands.
            func stale() -> Bool {
                disposed || readGeneration != generation || releases != read.releases
            }
            // A dropped read the hub served may have warmed the hub's count.
            func dropped() -> Bool {
                guard stale() else { return false }
                refreshWarmedCount(resource, readGeneration)
                return true
            }
            let statusRevisionAtStart = statusRevision
            do {
                let lease = self.lease ?? subscriptions.acquire(ref)
                self.lease = lease
                try await lease.ensure()
                if stale() || !online { continue }
                if resource == .summary { warmedCounts.removeAll() }
                let result = try await fetch(resource, cursor: cursor)
                if dropped() { continue }
                guard result.scope == scope else { throw ActivityResponseError.scopeMismatch }
                readGeneration = acceptContext(result.context, source: resource)
                if stale() { continue }
                // A source replacement shows only in a response's epoch.
                let epoch = result.context.epoch
                let session = result.context.sessionId
                let replacedSession = read.sessionId != session
                let crossing = read.epoch != nil && read.epoch != epoch
                if crossing, resource == .delegates {
                    // The merge order is epoch-scoped; a fresh read recounts it.
                    appliedDelegates.removeAll()
                    read.rootQueued = true
                }
                read.epoch = epoch
                // A page cannot cross epochs or sessions: its rows extend a
                // retired walk, so the walk restarts from the top.
                if !root, crossing || replacedSession {
                    read.sessionId = session
                    read.cursor = nil
                    read.refresh = nil
                    read.rootQueued = true
                    continue
                }
                read.sessionId = session
                switch result {
                case .summary(let summary):
                    applySummary(summary, read: read, statusRevision: statusRevisionAtStart, stale: stale)
                case .page(let page):
                    let next = applyPage(
                        page,
                        resource: resource,
                        read: read,
                        root: root,
                        cursor: cursor,
                        readGeneration: readGeneration,
                        statusRevision: statusRevisionAtStart,
                        dropped: dropped
                    )
                    if next == .pace { await pacePage(read) }
                }
            } catch {
                if stale() { continue }
                if let wire = error as? WireCallError, wire.hasInfo(.sessionActivityCursorStale), cursor != nil {
                    read.cursor = nil
                    read.refresh = nil
                    read.rootQueued = true
                    continue
                }
                if isConnectionFailure(error), !hub.isConnected {
                    // Waits for the next ready connection, which rereads.
                    online = false
                    read.rootQueued = true
                    change(resource) { $0.pending = true }
                    continue
                }
                read.rootQueued = false
                read.pageQueued = false
                read.failures += 1
                let permanent = isPermanentActivityError(error)
                let update = { (state: inout ActivityReadState) in
                    state.failure = ActivityFailure(error)
                    state.permanent = permanent
                    state.unavailable = isUnavailableActivityError(error)
                    state.pending = false
                }
                if resource == .summary { summary = nil }
                change(resource, update)
                if stale() { continue }
                // A changed condition is a new one: the delegates get a fresh
                // reconciling read when another resource is refused for good.
                if permanent, resource != .delegates { reconcileDelegates() }
                if !permanent { retry(resource, cursor == nil ? .root : .page) }
            }
        }
    }

    private func applySummary(
        _ summary: SessionActivitySummary,
        read: ResourceRead,
        statusRevision: Int,
        stale: () -> Bool
    ) {
        let unavailable = !summary.issues.isEmpty
        if !unavailable { read.failures = 0 }
        context = summary.context
        runtime = seedEscalations(runtimeFor(summary.context, statusRevision: statusRevision))
        self.summary = summary
        summaryState.pending = unavailable || !summary.context.ancestryKnown || summary.refreshPending
        summaryState.failure = nil
        summaryState.unavailable = false
        summaryState.permanent = false
        if stale() { return }
        if unavailable {
            read.failures += 1
            retry(.summary)
        } else if !summary.context.ancestryKnown || summary.refreshPending
            || warmedCounts.contains(where: { counts(of: $0, in: summary)?.known == false })
        {
            schedule(.summary, after: .milliseconds(100))
        }
    }

    private func applyPage(
        _ page: FetchedPage,
        resource: Resource,
        read: ResourceRead,
        root: Bool,
        cursor: String?,
        readGeneration: Int,
        statusRevision: Int,
        dropped: () -> Bool
    ) -> PageNext {
        let currentRows = rows(of: resource)
        let currentIssues = collectionIssues(resource)
        let walk = read.refresh
        // Admitted paging extends displayed coverage even while a partial
        // root needs recovery; a fresh walk's rows stay provisional.
        if !root, walk == nil, read.boundary != nil, let last = page.rows.last { read.boundary = last.identity }
        var reachedBoundary = false
        if let walk {
            reachedBoundary = page.page.complete
            // A served page is authoritative: keep every row it returned,
            // even two under one identity. Only a row a later page serves
            // again replaces its earlier place.
            var pageSeen: Set<String> = []
            for row in page.rows {
                let identity = row.identity
                if !pageSeen.contains(identity), let at = walk.index[identity] {
                    walk.rows[at] = row
                } else {
                    if walk.index[identity] == nil { walk.index[identity] = walk.rows.count }
                    walk.rows.append(row)
                }
                pageSeen.insert(identity)
                if identity == read.boundary { reachedBoundary = true }
            }
            walk.issues = mergeIssues(walk.issues, page.page.issues)
        }
        let freshIssues = walk?.issues ?? page.page.issues
        // Only a fresh walk through the displayed boundary, or a whole
        // collection, proves a row absent; partial issues never do.
        var rows: [ActivityRow]
        var reconciled = false
        if let walk, reachedBoundary, freshIssues.isEmpty {
            rows = walk.rows
            reconciled = true
        } else if walk == nil, root, freshIssues.isEmpty {
            rows = page.rows
            reconciled = true
        } else {
            rows = mergeRows(currentRows, page.rows)
        }
        // A clean continuation cannot acknowledge an unresolved root scan.
        let issues = reconciled ? [] : mergeIssues(currentIssues, freshIssues)
        if resource == .delegates {
            rows = joinDelegateRows(rows, previous: currentRows, served: Set(page.rows.map(\.identity)))
        }
        if reachedBoundary {
            read.refresh = nil
            if reconciled { read.boundary = nil }
        }
        read.cursor = page.page.nextCursor.isEmpty ? nil : page.page.nextCursor
        read.incomplete = !page.page.complete || !issues.isEmpty || read.refresh != nil
        let complete = page.page.complete && issues.isEmpty && read.refresh == nil
        setCollection(resource, rows: rows, context: page.context, complete: complete, issues: issues) { state in
            state.pending = !page.context.ancestryKnown || read.incomplete
            state.failure = nil
            state.unavailable = false
            state.permanent = false
        }
        if dropped() { return .next }
        context = page.context
        runtime = seedEscalations(runtimeFor(page.context, statusRevision: statusRevision))
        if dropped() { return .next }
        // Collection reads can warm the hub's count without a notification. A
        // complete page counts whatever is already shown: a source that
        // replaced the one before it builds its index anew.
        let progressed = !page.rows.isEmpty || (read.cursor != nil && read.cursor != cursor) || page.page.complete
        if progressed { refreshWarmedCount(resource, readGeneration) }
        let demanded = read.observers > 0 || read.oneShot
        if let refresh = read.refresh, read.cursor != nil, read.cursor != cursor, demanded {
            refresh.advance = true
            return .pace
        } else if page.rows.isEmpty, read.cursor != nil, read.cursor != cursor, !page.page.complete, demanded {
            read.pageQueued = true
        } else if !issues.isEmpty || (!page.page.complete && read.cursor == nil)
            || (page.rows.isEmpty && read.cursor == cursor && !page.page.complete)
        {
            read.failures += 1
            retry(resource)
        } else {
            read.failures = 0
            if !page.context.ancestryKnown { schedule(resource, after: .milliseconds(100)) }
        }
        return .next
    }

    private func fetch(_ resource: Resource, cursor: String?) async throws -> Fetched {
        let params = SessionActivityListParams(ref: ref, scope: scope, cursor: cursor ?? "")
        switch resource {
        case .summary:
            return .summary(try await hub.call(.evenerThreadActivityRead, SessionActivityReadParams(ref: ref, scope: scope)))
        case .delegates:
            let response = try await hub.call(.evenerThreadDelegatesList, params)
            return .page(FetchedPage(
                context: response.context, scope: response.scope, page: response.page,
                rows: response.delegates.map(ActivityRow.delegate)
            ))
        case .jobs:
            let response = try await hub.call(.evenerThreadJobsList, params)
            return .page(FetchedPage(
                context: response.context, scope: response.scope, page: response.page,
                rows: response.jobs.map(ActivityRow.job)
            ))
        case .watches:
            let response = try await hub.call(.evenerThreadWatchesList, params)
            return .page(FetchedPage(
                context: response.context, scope: response.scope, page: response.page,
                rows: response.watches.map(ActivityRow.watch)
            ))
        }
    }

    /// A routing alias can resolve to a replacement session: its evidence and
    /// cursors retire together, and every demanded read starts over. An
    /// opaque epoch change alone is not a replacement.
    private func acceptContext(_ next: SessionActivityContext, source: Resource) -> Int {
        guard let current = context, current.sessionId != next.sessionId else { return generation }
        generation += 1
        appliedDelegates.removeAll()
        let metadata = lease?.metadata
        if metadata?.sessionId != next.sessionId || statusUpdate?.threadId != metadata?.threadId { statusUpdate = nil }
        for resource in Resource.allCases {
            let read = reads[resource]!
            let demanded = read.observers > 0 || read.oneShot || read.rootQueued || read.pageQueued
            stopReadDemand(read, rootQueued: resource == source ? read.rootQueued : demanded)
            read.cursor = nil
            read.epoch = nil
            read.sessionId = nil
            read.incomplete = false
            read.boundary = nil
            read.refresh = nil
        }
        context = next
        runtime = nil
        summary = nil
        summaryState = freshReadState(.summary)
        delegates = freshCollection(.delegates)
        jobs = freshCollection(.jobs)
        watches = freshCollection(.watches)
        for resource in Resource.allCases where resource != source && reads[resource]!.rootQueued {
            request(resource, .root)
        }
        return generation
    }

    private func freshReadState(_ resource: Resource) -> ActivityReadState {
        var state = ActivityReadState()
        state.loading = reads[resource]!.inFlight != nil
        state.pending = reads[resource]!.rootQueued
        return state
    }

    private func freshCollection<Row>(_ resource: Resource) -> ActivityCollection<Row> {
        var collection = ActivityCollection<Row>()
        collection.read = freshReadState(resource)
        return collection
    }

    /// A served row joins the loaded one the way the projector joins two
    /// snapshots: within the read's epoch it wins at an equal or higher
    /// revision, and latestActivityAt only moves forward.
    private func joinDelegateRows(_ incoming: [ActivityRow], previous: [ActivityRow], served: Set<String>) -> [ActivityRow] {
        var previousByIdentity: [String: SessionDelegate] = [:]
        for case .delegate(let row) in previous { previousByIdentity[ActivityRow.delegate(row).identity] = row }
        let epoch = reads[.delegates]!.epoch
        return incoming.map { incomingRow in
            guard case .delegate(var row) = incomingRow else { return incomingRow }
            // A served row rides the same intent bound a frame does.
            if !intentWithinBound(row.latestIntent) { row.latestIntent = "" }
            let identity = incomingRow.identity
            let existing = previousByIdentity[identity]
            var merged = row
            if let applied = appliedDelegates[identity], applied.epoch == epoch {
                let candidate = joinDelegateState(row, existing ?? row, incomingWins: row.projectionRevision >= applied.revision)
                merged = existing == candidate ? existing! : candidate
            }
            if served.contains(identity) {
                appliedDelegates[identity] = AppliedDelegate(epoch: epoch, revision: merged.projectionRevision)
            }
            return .delegate(merged)
        }
    }

    /// A collection read can warm the hub's count: refresh a summary count
    /// still unknown, unless the read belongs to a replaced context.
    private func refreshWarmedCount(_ resource: Resource, _ readGeneration: Int) {
        guard resource != .summary, !disposed, readGeneration == generation else { return }
        warmedCounts.insert(resource)
        if let summary, counts(of: resource, in: summary)?.known == false {
            schedule(.summary, after: .milliseconds(100))
        }
    }

    /// The summary's counts of one collection; nil for the summary itself.
    private func counts(of resource: Resource, in summary: SessionActivitySummary) -> SessionActivityCounts? {
        switch resource {
        case .delegates: summary.delegates
        case .jobs: summary.jobs
        case .watches: summary.watches
        case .summary: nil
        }
    }

    /// The subscription's facts, when they describe this store's session, with
    /// a qualified live status frame laid over a read that predates it.
    private func runtimeFor(_ context: SessionActivityContext, statusRevision: Int) -> ThreadSubscriptionMetadata? {
        guard let metadata = lease?.metadata, metadata.sessionId == context.sessionId,
            runtimeThreadId == nil || metadata.threadId == runtimeThreadId
        else { return nil }
        if let update = statusUpdate, update.revision >= statusRevision, update.threadId == metadata.threadId {
            var qualified = metadata
            update.apply(to: &qualified)
            return qualified
        }
        return metadata
    }

    /// Keeps the local escalation set aligned with the metadata a read or
    /// status frame supplies.
    private func seedEscalations(_ metadata: ThreadSubscriptionMetadata?) -> ThreadSubscriptionMetadata? {
        pendingEscalations = Set(metadata?.pendingEscalationIds ?? [])
        return metadata
    }

    /// A permanent refusal stops automatic reads, but a changed condition is
    /// a new one: clear it so this recovery attempt is really made.
    private func reconcileDelegates() {
        let read = reads[.delegates]!
        guard read.observers > 0 || read.oneShot else { return }
        change(.delegates) { $0.permanent = false }
        request(.delegates, .root)
    }

    // MARK: Notifications

    private func invalidate(_ notification: ActivityNotification) {
        guard notification.ref == ref || notification.ref == context?.ref else { return }
        var changed: [Resource]
        var isResync = false
        switch notification {
        case .statusChanged(let params):
            applyStatus(params)
            return
        case .escalationRequested(let params):
            applyEscalation(threadId: params.threadId, id: params.escalationId, pending: true)
            return
        case .escalationResolved(let params):
            applyEscalation(threadId: params.threadId, id: params.escalationId, pending: false)
            return
        case .activityChanged(let params):
            if scope == .session, let context, params.sessionId != context.sessionId { return }
            changed = params.resources.compactMap(Resource.init(wire:))
        case .resync(let params):
            applyResync(params)
            changed = Resource.allCases
            isResync = true
        case .taskUpdated:
            return
        }
        for resource in changed where reads[resource]!.observers > 0 || reads[resource]!.oneShot {
            request(resource, .root, explicit: isResync)
        }
    }

    private func applyStatus(_ params: ThreadStatusChangedParams) {
        guard online else { return }
        if let runtimeThreadId, params.threadId != runtimeThreadId { return }
        let metadata = lease?.metadata
        if let metadata, params.threadId != metadata.threadId, params.threadId != runtimeThreadId { return }
        if let metadata, params.threadId == metadata.threadId, let context, context.sessionId != metadata.sessionId,
            params.threadId != runtimeThreadId
        {
            return
        }
        statusRevision += 1
        let update = ThreadSubscriptionStatus(params, revision: statusRevision, following: statusUpdate)
        statusUpdate = update
        if var metadata, params.threadId == metadata.threadId, context?.sessionId == metadata.sessionId {
            update.apply(to: &metadata)
            runtime = seedEscalations(metadata)
        }
    }

    private func applyEscalation(threadId: String, id: String, pending: Bool) {
        guard var runtime, threadId == runtime.threadId else { return }
        if pending { pendingEscalations.insert(id) } else { pendingEscalations.remove(id) }
        let ids = pendingEscalations.sorted()
        runtime.approvalPending = !ids.isEmpty
        runtime.pendingEscalationIds = ids
        self.runtime = runtime
    }

    private func applyResync(_ params: ThreadResyncParams) {
        for read in reads.values {
            read.refresh = nil
            cancelPace(read)
        }
        // A reply the hub sent before the resync must not publish after it.
        generation += 1
        runtimeThreadId = params.threadId.isEmpty ? nil : params.threadId
        // The recovery read is newer than any status cached before it.
        statusUpdate = nil
        if summaryState.failure != nil {
            summaryState.failure = nil
            summaryState.unavailable = false
            summaryState.permanent = false
        }
        let knownThreadId = runtime?.threadId ?? lease?.metadata?.threadId
        let replaced = knownThreadId != nil && knownThreadId != runtimeThreadId
        if replaced { runtime = nil }
        // An interruption can hide a resolution or a new question. For the
        // same thread the recovery read is authoritative; a replacement
        // thread's resync retires the runtime instead.
        if !replaced, let lease {
            Task { [weak self] in await self?.refreshThreadMetadata(lease, attempt: 0) }
        }
        appliedDelegates.removeAll()
    }

    /// Rereads the subscription's facts after a resync. A read that a newer
    /// boundary overtook reads again under it; a transient failure retries
    /// with backoff.
    private func refreshThreadMetadata(_ lease: any ThreadSubscriptionLease, attempt: Int) async {
        while true {
            guard !disposed, self.lease === lease else { return }
            let readGeneration = generation
            do {
                _ = try await lease.read(ThreadReadParams(includeTurns: false))
                guard !disposed, self.lease === lease else { return }
                if readGeneration != generation { continue }
                guard let metadata = lease.metadata else { return }
                if let context, context.sessionId != metadata.sessionId { return }
                if let runtimeThreadId, metadata.threadId != runtimeThreadId { return }
                runtime = seedEscalations(metadata)
                return
            } catch {
                guard !disposed, self.lease === lease, !isPermanentActivityError(error) else { return }
                if readGeneration != generation { continue }
                break
            }
        }
        do {
            try await clock.sleep(for: RetryBackoff.delay(afterFailures: attempt + 1))
        } catch {
            return
        }
        await refreshThreadMetadata(lease, attempt: attempt + 1)
    }

    // MARK: Timers

    private func retry(_ resource: Resource, _ mode: ReadMode = .root) {
        schedule(resource, after: RetryBackoff.delay(afterFailures: reads[resource]!.failures), mode)
    }

    private func schedule(_ resource: Resource, after delay: Duration, _ mode: ReadMode = .root) {
        let read = reads[resource]!
        if disposed || read.observers == 0 || !online || readState(resource).permanent { return }
        cancelTimer(read)
        read.timer = Task { [weak self, clock] in
            do {
                try await clock.sleep(for: delay)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            read.timer = nil
            self.request(resource, mode)
        }
    }

    private func pacePage(_ read: ResourceRead) async {
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            let pace = Pace(continuation) { [weak read] in read?.pace = nil }
            read.pace = pace
            pace.timer = Task { [clock] in
                try? await clock.sleep(for: .milliseconds(100))
                pace.resume()
            }
        }
    }

    private func cancelPace(_ read: ResourceRead) {
        guard let pace = read.pace else { return }
        pace.timer?.cancel()
        pace.resume()
    }

    /// Stops a read's scheduled and queued requests and restarts its backoff.
    private func stopReadDemand(_ read: ResourceRead, rootQueued: Bool) {
        cancelTimer(read)
        cancelPace(read)
        read.rootQueued = rootQueued
        read.pageQueued = false
        read.failures = 0
    }

    private func cancelTimer(_ read: ResourceRead) {
        read.timer?.cancel()
        read.timer = nil
    }

    private func releaseIdle() {
        let busy = reads.values.contains { $0.observers > 0 || $0.inFlight != nil || $0.rootQueued || $0.pageQueued }
        if busy { return }
        lease?.release()
        lease = nil
        runtimeThreadId = nil
        statusUpdate = nil
        listener?.cancel()
        listener = nil
        if runtime != nil { runtime = seedEscalations(nil) }
    }

    // MARK: State access

    private func readState(_ resource: Resource) -> ActivityReadState {
        switch resource {
        case .summary: summaryState
        case .delegates: delegates.read
        case .jobs: jobs.read
        case .watches: watches.read
        }
    }

    private func change(_ resource: Resource, _ update: (inout ActivityReadState) -> Void) {
        guard !disposed else { return }
        switch resource {
        case .summary: update(&summaryState)
        case .delegates: update(&delegates.read)
        case .jobs: update(&jobs.read)
        case .watches: update(&watches.read)
        }
    }

    private func rows(of resource: Resource) -> [ActivityRow] {
        switch resource {
        case .summary: []
        case .delegates: delegates.rows.map(ActivityRow.delegate)
        case .jobs: jobs.rows.map(ActivityRow.job)
        case .watches: watches.rows.map(ActivityRow.watch)
        }
    }

    private func collectionIssues(_ resource: Resource) -> [SessionActivityIssue] {
        switch resource {
        case .summary: []
        case .delegates: delegates.issues
        case .jobs: jobs.issues
        case .watches: watches.issues
        }
    }

    private func setCollection(
        _ resource: Resource,
        rows: [ActivityRow],
        context: SessionActivityContext,
        complete: Bool,
        issues: [SessionActivityIssue],
        _ update: (inout ActivityReadState) -> Void
    ) {
        guard !disposed else { return }
        let hasMore = reads[resource]!.cursor != nil
        func fill<Row>(_ collection: inout ActivityCollection<Row>, _ typed: [Row]) {
            collection.rows = typed
            collection.context = context
            collection.complete = complete
            collection.hasMore = hasMore
            collection.issues = issues
            update(&collection.read)
        }
        switch resource {
        case .summary: break
        case .delegates: fill(&delegates, rows.compactMap(\.delegate))
        case .jobs: fill(&jobs, rows.compactMap(\.job))
        case .watches: fill(&watches, rows.compactMap(\.watch))
        }
    }
}

// MARK: Internal types

private enum Resource: CaseIterable, Hashable {
    case summary, delegates, jobs, watches

    init(_ kind: ActivityCollectionKind) {
        switch kind {
        case .delegates: self = .delegates
        case .jobs: self = .jobs
        case .watches: self = .watches
        }
    }

    init?(wire: SessionActivityResource) {
        switch wire {
        case .summary: self = .summary
        case .delegates: self = .delegates
        case .jobs: self = .jobs
        case .watches: self = .watches
        default: return nil
        }
    }
}

private enum ReadMode {
    case root, page
}

private enum PageNext {
    case next, pace
}

private enum ActivityResponseError: Error {
    case scopeMismatch
}

private struct AppliedDelegate {
    let epoch: String?
    let revision: UInt
}

/// One activity row of any collection, keyed the way the reference keys it.
private enum ActivityRow {
    case delegate(SessionDelegate)
    case job(JobActivityJob)
    case watch(SessionWatch)

    /// A delegate is (delegateId, childRef): a read can serve one id twice. A
    /// job is (ownerRef, jobId) and a watch (receiverRef, watch id).
    var identity: String {
        switch self {
        case .delegate(let row): "\(row.delegateId)\u{0}\(row.childRef)"
        case .job(let row): "\(row.ownerRef)\u{0}\(row.jobId)"
        case .watch(let row): "\(row.receiverRef)\u{0}\(row.watch.id)"
        }
    }

    var delegate: SessionDelegate? {
        if case .delegate(let row) = self { return row }
        return nil
    }

    var job: JobActivityJob? {
        if case .job(let row) = self { return row }
        return nil
    }

    var watch: SessionWatch? {
        if case .watch(let row) = self { return row }
        return nil
    }
}

private struct FetchedPage {
    let context: SessionActivityContext
    let scope: SessionActivityScope
    let page: SessionActivityPage
    let rows: [ActivityRow]
}

private enum Fetched {
    case summary(SessionActivitySummary)
    case page(FetchedPage)

    var context: SessionActivityContext {
        switch self {
        case .summary(let summary): summary.context
        case .page(let page): page.context
        }
    }

    var scope: SessionActivityScope {
        switch self {
        case .summary(let summary): summary.scope
        case .page(let page): page.scope
        }
    }
}

/// A reread walking pages toward the displayed boundary.
@MainActor
private final class RefreshWalk {
    var advance = false
    var rows: [ActivityRow] = []
    /// Identity to the position of its row in `rows`.
    var index: [String: Int] = [:]
    var issues: [SessionActivityIssue] = []
}

@MainActor
private final class Pace {
    private var continuation: CheckedContinuation<Void, Never>?
    private let onResume: () -> Void
    var timer: Task<Void, Never>?

    init(_ continuation: CheckedContinuation<Void, Never>, onResume: @escaping () -> Void) {
        self.continuation = continuation
        self.onResume = onResume
    }

    func resume() {
        guard let continuation else { return }
        self.continuation = nil
        onResume()
        continuation.resume()
    }
}

@MainActor
private final class ResourceRead {
    var observers = 0
    var oneShot = false
    var inFlight: Task<Void, Never>?
    var inFlightID = 0
    var rootQueued = false
    var pageQueued = false
    var failures = 0
    var timer: Task<Void, Never>?
    var cursor: String?
    var epoch: String?
    /// The session these rows belong to; a page naming another restarts.
    var sessionId: String?
    var incomplete = false
    /// The identity of the last displayed row a reread must walk past.
    var boundary: String?
    var refresh: RefreshWalk?
    var pace: Pace?
    /// Bumped when the last observer leaves; a read begun before it drops.
    var releases = 0
}

/// Rows keyed by identity, first-seen order, later values replacing earlier.
private func mergeRows(_ existing: [ActivityRow], _ incoming: [ActivityRow]) -> [ActivityRow] {
    keyedMerge(existing + incoming, key: \.identity)
}

/// Issues keyed by (ref, code), first-seen order, later values replacing earlier.
private func mergeIssues(_ existing: [SessionActivityIssue], _ incoming: [SessionActivityIssue]) -> [SessionActivityIssue] {
    keyedMerge(existing + incoming) { "\($0.ref)\u{0}\($0.code)" }
}

private func keyedMerge<Element>(_ elements: [Element], key: (Element) -> String) -> [Element] {
    var merged: [Element] = []
    var index: [String: Int] = [:]
    for element in elements {
        if let at = index[key(element)] {
            merged[at] = element
        } else {
            index[key(element)] = merged.count
            merged.append(element)
        }
    }
    return merged
}

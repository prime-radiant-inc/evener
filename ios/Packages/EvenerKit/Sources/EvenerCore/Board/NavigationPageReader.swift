import AppWireTypes

/// Sends one `evener/navigation/read`.
typealias NavigationRead = @MainActor (NavigationReadParams) async throws -> NavigationReadResponse

/// One paged list's state as the Board shows it.
public struct NavigationPageState<Row: Hashable & Sendable>: Hashable, Sendable {
    /// A read of this list has landed.
    public var loaded = false
    public var rows: [Row] = []
    /// How many rows the hub holds past the loaded ones.
    public var remaining = 0
    public var loading = false
    /// The last read failed. A failed automatic reread leaves this and
    /// `stale` set together.
    public var failed = false
    /// The loaded rows predate a change the hub announced; a reread is owed.
    public var stale = false

    public init() {}
}

/// Reads one navigation list a page at a time and keeps it current with the
/// hub's invalidations. Port of `NavigationPages` in
/// `mobile-native/src/navigationPages.ts`, for snapshot reads only: it sends
/// no base, so it never sees a delta or a not-modified answer, and it takes
/// no mutation receipts.
///
/// The acceptance fence: a read is refused when it comes from another hub
/// generation than the newest invalidation names, when its revision is below
/// the revision the invalidations announced, or when an invalidation without
/// a revision (or a missed one) arrived while it was out. A refused first
/// page is read once more when a notification arrived during the read;
/// otherwise the hub served an older revision than it announced and the
/// list stays stale rather than spin.
@MainActor
final class NavigationPageReader<Row: Hashable & Sendable> {
    private(set) var state = NavigationPageState<Row>()
    let resourceKey: NavigationResourceKey

    private let read: NavigationRead
    private let materialize: (NavigationGraph) -> NavigationCodec.Page<Row>
    private let identity: (Row) -> String
    private let onChange: @MainActor () -> Void

    private var request = 0
    private var offset = 0
    private var version: NavigationReadBase?
    private var notifiedGeneration = ""
    private var requiredRevision: UInt = 0
    private var sequence: UInt = 0
    private var uncertain = 0
    private var notificationEpoch = 0
    private var paused = false
    /// A recovery walk is running; a joined refresh reports its outcome.
    private var recovering = false
    /// The row depth a failed reread still owes: the reader had reached it,
    /// so the next reread restores this depth, not whatever survived.
    private var owedDepth: Int?
    /// The owed depth belongs to a recovery walk rather than a plain failed
    /// page read, so resume restores it.
    private var recoveryDepth = false
    private lazy var rereads = SingleFlight(
        run: { [weak self] in _ = await self?.recover() },
        idle: { [weak self] in self.map { !$0.paused && !$0.state.loading } ?? false }
    )

    init(
        key: NavigationResourceKey,
        read: @escaping NavigationRead,
        materialize: @escaping (NavigationGraph) -> NavigationCodec.Page<Row>,
        identity: @escaping (Row) -> String,
        onChange: @escaping @MainActor () -> Void
    ) {
        resourceKey = key
        self.read = read
        self.materialize = materialize
        self.identity = identity
        self.onChange = onChange
    }

    private func publish(_ change: (inout NavigationPageState<Row>) -> Void) {
        var next = state
        change(&next)
        guard next != state else { return }
        state = next
        onChange()
    }

    // MARK: Invalidations

    func invalidate(_ payload: NavigationInvalidatedPayload) {
        if notifiedGeneration != payload.generationId {
            notifiedGeneration = payload.generationId
            sequence = 0
            requiredRevision = 0
        }
        guard payload.sequence > sequence else { return }
        let gap = NavigationInvalidation.isSequenceGap(last: sequence, payload.sequence)
        sequence = payload.sequence
        notificationEpoch += 1
        let targets = NavigationInvalidation.matchingTargets(resourceKey, payload.targets)
        if gap || targets.contains(where: { !NavigationInvalidation.announcesRevision($0) }) { uncertain += 1 }
        requiredRevision = max(requiredRevision, NavigationInvalidation.requiredRevision(resourceKey, payload.targets))
        var held = false
        if !gap, let version, version.generationId == payload.generationId {
            held = targets.allSatisfy { NavigationInvalidation.announcesRevision($0) && $0.revision <= version.revision }
        }
        if !targets.isEmpty || gap, !held { publish { $0.stale = true } }
        // A read in flight sees this through its own fence and retries once,
        // so only an idle list starts a reread. The rows stay stale either
        // way, so a cancelled read still leaves the owed reread behind.
        if state.stale, !state.loading { rereads.request() }
    }

    // MARK: Lifecycle

    /// Drops the read in flight and holds rereads until `resume()`. The
    /// dropped read may never settle (a connection held through the
    /// background), so its flight is abandoned rather than left running.
    func cancel() {
        request += 1
        paused = true
        rereads.abandon()
        publish { $0.loading = false }
        if state.stale { rereads.request() }
    }

    func resume() {
        paused = false
        // A recovery cancelled mid-walk may have landed its earlier pages
        // clean; the depth it owes is the only record of the rows the reader
        // had, and returning restores them.
        if state.stale {
            rereads.request()
        } else if recoveryDepth, owedDepth != nil {
            rereads.request()
        }
        rereads.drain()
    }

    /// Reads from the first page. While a recovery owes depth, completes
    /// that recovery instead and reports whether it finished.
    @discardableResult
    func refresh() async -> Bool {
        paused = false
        if owedDepth != nil {
            rereads.request()
            await rereads.settled()
            return !recovering
        }
        return await load(reset: true) == true
    }

    /// Reads the next page. Stale rows cannot be paged past, so a stale list
    /// catches up from the first page instead.
    func more() async {
        if state.stale, !state.loading {
            await load(reset: true)
        } else {
            await load(reset: false)
        }
    }

    // MARK: Rereads

    private func recover() async -> Bool {
        recovering = true
        defer { recovering = false }
        return await rereadLoadedDepth()
    }

    /// Rereads from the first page down to the depth already loaded, so the
    /// list keeps its length and the reader's place in it.
    private func rereadLoadedDepth() async -> Bool {
        let depth = max(offset, owedDepth ?? 0)
        owedDepth = depth
        recoveryDepth = true
        var landed = await load(reset: true, walker: true) == true
        if landed, offset < depth, state.remaining > 0 {
            while offset < depth, state.remaining > 0 {
                guard await load(reset: false, walker: true) == true else {
                    landed = false
                    break
                }
            }
        }
        if landed {
            owedDepth = nil
            recoveryDepth = false
            if state.failed { publish { $0.failed = false } }
        }
        return landed
    }

    // MARK: Reading

    /// True when a page landed, false when the fence refused it, nil when
    /// nothing was read or the read was dropped or failed.
    @discardableResult
    private func load(reset: Bool, retried: Bool = false, recovered: Bool = false, walker: Bool = false) async
        -> Bool?
    {
        if !reset, state.loading || state.stale || state.remaining == 0 { return nil }
        request += 1
        let request = request
        let uncertainAtStart = uncertain
        let epoch = notificationEpoch
        let keepFailure = owedDepth.map { offset < $0 } ?? false
        publish {
            $0.loading = true
            // A reread that still owes depth keeps its failure: recovery is
            // not done until the depth it owes is restored.
            if !keepFailure { $0.failed = false }
        }
        defer { rereads.drain() }
        let pageOffset = reset ? 0 : offset
        let key = resourceKey.at(offset: pageOffset)
        let decoded: DecodedNavigationRead
        do {
            let response = try await read(key.readParams())
            guard request == self.request else { return nil }
            do {
                decoded = try NavigationCodec.decode(key, response)
            } catch .baseInvalid where !recovered {
                return await load(reset: true, retried: retried, recovered: true, walker: walker)
            }
        } catch {
            return failed(request: request, reset: reset)
        }
        let version = decoded.version
        if reset, epoch == notificationEpoch, version.generationId != notifiedGeneration {
            notifiedGeneration = version.generationId
            requiredRevision = 0
            sequence = 0
        }
        if (!notifiedGeneration.isEmpty && version.generationId != notifiedGeneration)
            || version.revision < requiredRevision || uncertainAtStart != uncertain
        {
            publish {
                $0.loading = false
                $0.stale = true
            }
            // A notification that arrived during this read explains the
            // mismatch: read once more. A deeper page funnels into a reread
            // from the top.
            if !reset {
                rereads.request()
            } else if epoch != notificationEpoch, !retried {
                return await load(reset: reset, retried: true, recovered: recovered, walker: walker)
            }
            return false
        }
        guard case .snapshot(_, let graph) = decoded else {
            // Gone: the results have ended, so any depth a recovery owed
            // cannot exist and the recovery completes here.
            offset = 0
            self.version = nil
            owedDepth = nil
            recoveryDepth = false
            rereads.settle()
            publish {
                $0.loaded = true
                $0.rows = []
                $0.remaining = 0
                $0.loading = false
                $0.stale = false
                $0.failed = false
            }
            return true
        }
        let page = materialize(graph)
        guard page.rows.count > 0 || page.remaining == 0 else {
            // Zero rows with more to come would page forever.
            return failed(request: request, reset: reset)
        }
        // Every page of one list must come from one hub revision; a deeper
        // page from another forces a reread from the top.
        if !reset, self.version?.generationId != version.generationId || self.version?.revision != version.revision {
            publish {
                $0.loading = false
                $0.stale = true
            }
            rereads.request()
            return nil
        }
        var rows = reset ? [] : state.rows
        var index: [String: Int] = [:]
        for (position, row) in rows.enumerated() { index[identity(row)] = position }
        for row in page.rows {
            let key = identity(row)
            guard !key.isEmpty else { return failed(request: request, reset: reset) }
            if let position = index[key] {
                rows[position] = row
            } else {
                index[key] = rows.count
                rows.append(row)
            }
        }
        offset = pageOffset + page.rows.count
        self.version = version
        if let owed = owedDepth, offset < owed, page.remaining > 0 {
            // An independent read that landed short of the owed depth hands
            // the rest to the flight; the walk drives its own next page.
            if !walker { rereads.request() }
        } else {
            owedDepth = nil
            recoveryDepth = false
            rereads.settle()
        }
        let incomplete = owedDepth.map { offset < $0 } ?? false
        publish {
            $0.loaded = true
            $0.rows = rows
            $0.remaining = page.remaining
            $0.loading = false
            $0.stale = false
            if !incomplete { $0.failed = false }
        }
        return true
    }

    private func failed(request: Int, reset: Bool) -> Bool? {
        guard request == self.request else { return nil }
        // A paging read that fails owed its next page: remember the depth it
        // reached for, so the next reread restores the reader's full depth.
        if !reset { owedDepth = max(owedDepth ?? 0, offset + resourceKey.effectiveLimit) }
        publish {
            $0.loading = false
            $0.failed = true
        }
        return nil
    }
}

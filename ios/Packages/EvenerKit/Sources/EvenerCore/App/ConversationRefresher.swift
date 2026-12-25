import AppWire
import AppWireTypes
import Foundation
import Observation
import os

/// What one refresh pass did.
public struct ConversationRefreshReport: Equatable, Sendable {
    /// Sessions whose saved copy the pass wrote from a read.
    public var refreshed = 0
    /// Refresh reads the pass sent.
    public var reads = 0
    /// Reads that failed and left the saved copy as it was.
    public var failed = 0
    /// Background subscriptions the pass took.
    public var subscribed = 0
    /// The pass reached the end of its work before its deadline.
    public var finished = true
}

/// Keeps the saved copy of every session on the Board's Needs-you, Working,
/// Waiting and Recent sections current, so tapping one paints its
/// conversation at once. It never shows anything and never blocks a view.
///
/// - A live session (Needs-you, Working or Waiting), up to
///   `subscriptionLimit` of them with the waiting ones after the rest and the
///   most recently active first, is held: a share of its thread
///   store and of the shared subscription lease, the same ones its
///   conversation joins when opened. Its frames fold into the thread model
///   and are written through to the saved copy `writeDelay` after they
///   arrive. No transcript projection runs for it until a view opens it.
/// - Every other session is read once, keeping no subscription, when it has no saved
///   copy or its Board row's mark differs from the one its copy was saved
///   under. The read is the one the conversation itself opens with, merged by
///   the same thread store code.
///
/// A session leaving the live sections has its final state saved, its hold
/// released, and one more read. A pass runs when the connection is ready,
/// when the Board changes, and when a failed read's backoff is over; it never
/// starts a read while the open conversation is reading, and keeps at most
/// `readLimit` reads in flight.
@MainActor
public final class ConversationRefresher {
    /// Background subscriptions held at most.
    static let subscriptionLimit = 8
    /// Reads in flight at most, holds' first reads included.
    static let readLimit = 2
    /// How long a held session's frames gather before its copy is saved.
    static let writeDelay: Duration = .seconds(1)

    private let threads: ThreadStores
    private let wire: any ThreadWire
    private let cache: ConversationCache
    private let access: ConversationCache.Access
    private let clock: any SessionClock
    /// The Board's sections, or nil while the Board holds no rows of this
    /// connection.
    private let bands: @MainActor () -> BoardBands?
    /// The open conversation is reading: the refresher starts nothing.
    private let conversationReading: @MainActor () -> Bool
    /// A view of the session saves its own copy.
    private let savedByView: @MainActor (String) -> Bool

    @MainActor
    private final class Hold {
        let handle: ThreadStoreHandle
        var pendingWrite: Task<Void, Never>?
        var lastSaved: ConversationCheckpoint?
        /// The write of `lastSaved`, until it has finished.
        var write: Task<Void, Never>?
        var store: ThreadStore { handle.store }

        init(handle: ThreadStoreHandle) {
            self.handle = handle
        }
    }

    private var holds: [String: Hold] = [:]
    /// Sessions released from a hold that owe one more read.
    private var released: Set<String> = []
    private var failures: [String: Int] = [:]
    private var notBefore: [String: Duration] = [:]
    private var awaitingRetry: Set<String> = []
    /// Sessions the hub refused to serve, by the row they were read under.
    private var unreadable: [String: ConversationMark] = [:]
    private var active = false
    /// Set by `downloadsCleared()` until the next `resume()`.
    private var savingStopped = false
    private var closed = false
    private var pass: Task<Void, Never>?
    private var passAgain = false
    private var retry: Task<Void, Never>?

    private static let logger = Logger(subsystem: "com.primeradiant.evener.ios", category: "ConversationRefresh")

    init(
        threads: ThreadStores,
        wire: any ThreadWire,
        cache: ConversationCache,
        access: ConversationCache.Access,
        clock: any SessionClock,
        bands: @escaping @MainActor () -> BoardBands?,
        conversationReading: @escaping @MainActor () -> Bool,
        savedByView: @escaping @MainActor (String) -> Bool
    ) {
        self.threads = threads
        self.wire = wire
        self.cache = cache
        self.access = access
        self.clock = clock
        self.bands = bands
        self.conversationReading = conversationReading
        self.savedByView = savedByView
    }

    // MARK: Driven by the hub scope

    /// The app is on screen: passes may run.
    /// - Parameter holdingDownloads: downloads were cleared since the app last
    ///   came to the screen; keep saving stopped as `downloadsCleared()` does.
    func resume(holdingDownloads: Bool = false) {
        guard !closed else { return }
        active = true
        failures.removeAll()
        notBefore.removeAll()
        unreadable.removeAll()
        if holdingDownloads {
            savingStopped = true
        } else if savingStopped {
            savingStopped = false
            for hold in holds.values { save(hold) }
        }
        schedulePass()
    }

    /// The person cleared the downloaded conversations. Nothing is saved again
    /// until the app next comes to the screen or launches: no pass runs and
    /// no held session writes through, though holds stay subscribed. A
    /// session the person opens is saved by its own view, as always. Returns
    /// once no write of the refresher's is still on its way.
    func downloadsCleared() async {
        savingStopped = true
        retry?.cancel()
        retry = nil
        let running = pass
        running?.cancel()
        await running?.value
        for hold in holds.values {
            if let pending = hold.pendingWrite {
                pending.cancel()
                hold.pendingWrite = nil
                follow(hold.store.ref, hold)
            }
            await hold.write?.value
            hold.lastSaved = nil
        }
    }

    /// Something a pass reads changed: the connection, or the Board. Passes
    /// coalesce; one already running runs once more when it ends.
    func schedulePass() {
        guard active, !closed, !savingStopped else { return }
        if pass != nil {
            passAgain = true
            return
        }
        pass = Task { [weak self] in
            while let self, self.active, !Task.isCancelled {
                self.passAgain = false
                _ = await self.refresh(until: nil, holding: true)
                guard self.passAgain else { break }
            }
            guard let self else { return }
            self.pass = nil
            // A return to the screen while this cancelled pass wound down
            // asked for a pass that no later trigger may bring.
            if self.active, self.passAgain {
                self.schedulePass()
            } else {
                self.scheduleRetry()
            }
        }
    }

    /// The app left the screen: reads in flight are cancelled and every held
    /// session's copy is saved. Holds stay, like the conversation's store,
    /// and reread when the connection is back.
    func suspend() async {
        active = false
        retry?.cancel()
        retry = nil
        let running = pass
        running?.cancel()
        await running?.value
        for hold in holds.values { await flush(hold) }
    }

    /// The hub scope closed: nothing runs again.
    func close() {
        closed = true
        active = false
        pass?.cancel()
        retry?.cancel()
        for hold in holds.values {
            hold.pendingWrite?.cancel()
            hold.handle.release()
        }
        holds.removeAll()
    }

    // MARK: The pass

    /// Runs one refresh pass to its end or until `deadline` on the session
    /// clock, whichever is first, and returns what it did. Work it finished
    /// is saved; a read the deadline cuts off leaves its copy as it was.
    ///
    /// - Parameter holding: hold live sessions as described on the type.
    ///   Without it every session that needs it is read once, keeping no subscription,
    ///   which is all a pass may do when the connection will not outlive it.
    public func refresh(until deadline: Duration?, holding: Bool) async -> ConversationRefreshReport {
        let started = clock.now()
        var report = ConversationRefreshReport()
        awaitingRetry.removeAll()
        // Cleared downloads stay cleared until the app next comes to the screen.
        if savingStopped { return report }
        guard !closed, wire.isConnectionReady, let bands = bands() else {
            report.finished = false
            return report
        }
        let ordered = Self.ordered(bands)
        let rows = Dictionary(ordered.map { ($0.ref, $0) }, uniquingKeysWith: { first, _ in first })
        let live = ordered.filter { $0.band == .needsYou || $0.band == .working || $0.band == .waiting }
        // Sessions that need the person or whose own turn runs take places
        // first; a waiting session's thread stays quiet until something wakes
        // it, so it takes what they leave. Within each, a held session keeps its hold while it is live,
        // so sessions near the limit do not trade holds on every tool round,
        // and free places go to the most recently active.
        var wanted: Set<String> = []
        for group in [live.filter { $0.state != .waiting }, live.filter { $0.state == .waiting }] {
            for row in group where holds[row.ref] != nil && wanted.count < Self.subscriptionLimit {
                wanted.insert(row.ref)
            }
            for row in group.sorted(by: { Self.activity($0) > Self.activity($1) })
            where wanted.count < Self.subscriptionLimit {
                wanted.insert(row.ref)
            }
        }
        if holding {
            for (ref, hold) in holds where !wanted.contains(ref) {
                // Saved before letting go, so the copy has every frame the hold folded.
                await flush(hold)
                holds[ref] = nil
                hold.handle.release()
                released.insert(ref)
            }
        }
        let marks = await cache.marks(access)
        let now = clock.now()
        var work: [(row: BoardRow, holds: Bool)] = []
        for row in ordered {
            let ref = row.ref
            if holding, wanted.contains(ref) {
                if holds[ref] == nil { work.append((row, true)) }
                continue
            }
            if let due = notBefore[ref], due > now {
                awaitingRetry.insert(ref)
                continue
            }
            // A view reading the session saves its own copy.
            if savedByView(ref) { continue }
            if unreadable[ref] == ConversationMark(row.summary) { continue }
            let saved = marks[ref]
            let current = saved.map { $0 == ConversationMark(row.summary) } ?? false
            if !current || released.contains(ref) { work.append((row, false)) }
        }
        released.formIntersection(rows.keys)
        // Backoff belongs to a session this pass may still read.
        notBefore = notBefore.filter { rows[$0.key] != nil && !(holding && wanted.contains($0.key)) }
        failures = failures.filter { notBefore[$0.key] != nil }
        unreadable = unreadable.filter { rows[$0.key] != nil }

        report.finished = await withTaskGroup(of: PassEvent.self, returning: Bool.self) { group in
            if let deadline {
                group.addTask { [clock] in
                    do { try await clock.sleep(until: deadline) } catch { return .cancelled }
                    return .deadline
                }
            }
            var pending = work[...]
            var running = 0
            var watchingConversation = false
            while true {
                while running < Self.readLimit, let item = pending.first, !conversationReading(), !Task.isCancelled {
                    pending.removeFirst()
                    running += 1
                    if item.holds {
                        report.subscribed += 1
                        let ref = item.row.ref
                        group.addTask {
                            await self.hold(ref)
                            return .held
                        }
                    } else {
                        report.reads += 1
                        let mark = ConversationMark(item.row.summary)
                        let ref = item.row.ref, title = item.row.title
                        group.addTask { .read(await self.read(ref, mark: mark, title: title)) }
                    }
                }
                if Task.isCancelled { break }
                if pending.isEmpty, running == 0 {
                    group.cancelAll()
                    return true
                }
                if !pending.isEmpty, conversationReading(), !watchingConversation {
                    watchingConversation = true
                    group.addTask { await self.conversationSettled() }
                }
                guard let event = await group.next() else { break }
                switch event {
                case .held: running -= 1
                case .read(let outcome):
                    running -= 1
                    if outcome == .refreshed { report.refreshed += 1 }
                    if outcome == .failed { report.failed += 1 }
                case .conversationSettled: watchingConversation = false
                case .deadline:
                    group.cancelAll()
                    return false
                case .cancelled: break
                }
            }
            group.cancelAll()
            return false
        }
        // A pass that found nothing to do, as most Board changes do, says nothing.
        guard !work.isEmpty else { return report }
        let elapsed = clock.now() - started
        Self.logger.info(
            "refresh pass: \(ordered.count) sessions, \(report.reads) reads, \(report.refreshed) refreshed, \(report.failed) failed, \(report.subscribed) subscribed, \(self.holds.count) held, \(elapsed)")
        return report
    }

    private func conversationSettled() async -> PassEvent {
        do { try await waitUntil { !self.conversationReading() } } catch { return .cancelled }
        return .conversationSettled
    }

    /// Needs-you, then Working, then Waiting, then Recent, the newest first
    /// within each.
    static func ordered(_ bands: BoardBands) -> [BoardRow] {
        [bands.needsYou, bands.working, bands.waiting, bands.idle].flatMap { rows in
            rows.sorted { activity($0) > activity($1) }
        }
    }

    private static func activity(_ row: BoardRow) -> Date {
        row.updatedAt ?? row.turnEndedAt ?? .distantPast
    }

    // MARK: Refresh reads

    private enum ReadOutcome: Sendable { case refreshed, failed, skipped }

    private enum PassEvent: Sendable {
        case held
        case read(ReadOutcome)
        case conversationSettled
        case deadline
        case cancelled
    }

    private func read(_ ref: String, mark: ConversationMark, title: String) async -> ReadOutcome {
        // A view reading the session saves its own copy.
        if savedByView(ref) { return .skipped }
        // A share of the session's own store: a view that opens the session
        // meanwhile joins this read and its model, and giving the share back
        // ends the subscription the read took unless a view still holds it.
        // (A hub subscribes a connection that reads a session with a live
        // relay, asked or not.)
        let shared = threads.store(for: ref) != nil
        let handle = threads.open(ref, checkpoint: shared ? nil : cache.load(ref, for: access))
        defer { handle.release() }
        let store = handle.store
        // A card holding the store read the session earlier: read it again now.
        if shared { store.requestRead() }
        do { try await waitUntil { !store.isReading } } catch { return .skipped }
        if store.readFailure?.targetDeleted == true {
            await cache.forget(ref, for: access)
            return .skipped
        }
        if let failure = store.readFailure,
           failure.permanent || failure.errorInfo == ErrorInfo.transcriptHistoryFailed.rawValue {
            // A saved copy nobody has open is not worth polling a history the
            // hub refuses: it waits for the row to move, not a timer. A store
            // that is open or held retries by itself.
            unreadable[ref] = mark
            return .failed
        }
        // A saved-index answer standing in for a failed live read never
        // speaks for the live history, so it must not replace the copy.
        guard store.readFailure == nil, store.model?.servingFacts?.isHistoryFallback != true,
              var record = store.conversationCheckpoint else {
            readFailed(ref)
            return .failed
        }
        // A view that began reading meanwhile saves its own copy.
        if savedByView(ref) || Task.isCancelled { return .skipped }
        if record.title.isEmpty { record.title = title }
        record.boardMark = mark
        guard await cache.schedule(record, for: access).value else {
            readFailed(ref)
            return .failed
        }
        failures[ref] = nil
        notBefore[ref] = nil
        unreadable[ref] = nil
        released.remove(ref)
        return .refreshed
    }

    private func readFailed(_ ref: String) {
        awaitingRetry.insert(ref)
        let count = (failures[ref] ?? 0) + 1
        failures[ref] = count
        notBefore[ref] = clock.now() + RetryBackoff.delay(afterFailures: count)
    }

    /// A pass after the earliest failed read's backoff ends.
    private func scheduleRetry() {
        retry?.cancel()
        retry = nil
        // Only sessions the last pass failed or held back for their backoff: an
        // older entry belongs to a session it skipped for another reason, and
        // retrying it would only skip it again.
        guard active, !closed, let due = awaitingRetry.compactMap({ notBefore[$0] }).min() else { return }
        retry = Task { [weak self, clock] in
            do { try await clock.sleep(until: due) } catch { return }
            self?.retry = nil
            self?.schedulePass()
        }
    }

    // MARK: Held sessions

    private func hold(_ ref: String) async {
        guard !closed, holds[ref] == nil else { return }
        let checkpoint = threads.store(for: ref) == nil ? cache.load(ref, for: access) : nil
        let hold = Hold(handle: threads.open(ref, checkpoint: checkpoint))
        holds[ref] = hold
        follow(ref, hold)
        // The hold's first read takes a read slot until it settles. A store
        // another holder already read has no change left to announce, so
        // what it holds is saved now.
        try? await waitUntil { !hold.store.isReading }
        if holds[ref] === hold { save(hold) }
    }

    /// Saves `hold`'s copy `writeDelay` after the first change since its
    /// last save. Changes inside the delay ride along with that save.
    private func follow(_ ref: String, _ hold: Hold) {
        withObservationTracking {
            _ = hold.store.model
            _ = hold.store.readFailure
        } onChange: { [weak self, weak hold] in
            Task { @MainActor [weak self, weak hold] in
                guard let self, let hold, self.holds[ref] === hold, hold.pendingWrite == nil else { return }
                hold.pendingWrite = Task { [weak self, weak hold, clock] in
                    do { try await clock.sleep(for: Self.writeDelay) } catch { return }
                    guard let self, let hold, self.holds[ref] === hold else { return }
                    hold.pendingWrite = nil
                    self.save(hold)
                    self.follow(ref, hold)
                }
            }
        }
    }

    @discardableResult
    private func save(_ hold: Hold) -> Task<Void, Never>? {
        guard !savingStopped else { return nil }
        let store = hold.store
        let ref = store.ref
        if store.readFailure?.targetDeleted == true {
            hold.lastSaved = nil
            return Task { [cache, access] in await cache.forget(ref, for: access) }
        }
        // A saved-index answer standing in for a failed live read must not
        // replace the copy; the hold saves again once a live read lands.
        guard !savedByView(ref), store.model?.servingFacts?.isHistoryFallback != true,
              var record = store.conversationCheckpoint else { return nil }
        if record.title.isEmpty, let title = bands().flatMap({ Self.row(ref, in: $0) })?.title { record.title = title }
        guard record != hold.lastSaved else { return hold.write }
        hold.lastSaved = record
        let scheduled = cache.schedule(record, for: access)
        let write = Task { [weak hold] in
            // A copy that could not be written is written again by the next save.
            if !(await scheduled.value), hold?.lastSaved == record { hold?.lastSaved = nil }
        }
        hold.write = write
        return write
    }

    /// Saves now what a pending write would have saved, and waits for it.
    private func flush(_ hold: Hold) async {
        if let pending = hold.pendingWrite {
            pending.cancel()
            hold.pendingWrite = nil
            follow(hold.store.ref, hold)
        }
        await save(hold)?.value
        // A save that failed while this one waited is tried once more.
        if hold.lastSaved == nil { await save(hold)?.value }
    }

    static func row(_ ref: String, in bands: BoardBands) -> BoardRow? {
        bands.needsYou.first { $0.ref == ref } ?? bands.working.first { $0.ref == ref }
            ?? bands.waiting.first { $0.ref == ref }
            ?? bands.idle.first { $0.ref == ref }
    }
}

/// Returns once `condition` holds, checking again after each change to what
/// it read. Throws `CancellationError` when the waiting task is cancelled.
@MainActor
func waitUntil(_ condition: @escaping @MainActor () -> Bool) async throws {
    while true {
        let (changes, changed) = AsyncStream.makeStream(of: Void.self)
        let holds = withObservationTracking {
            condition()
        } onChange: {
            changed.yield()
            changed.finish()
        }
        if holds { return }
        try Task.checkCancellation()
        for await _ in changes { break }
        try Task.checkCancellation()
    }
}

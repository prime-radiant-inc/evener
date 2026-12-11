import AppWire
import AppWireTypes
import Observation

// Ported from appwire-client/typescript/historyPaging.ts: older-page demand
// that survives failures and inactive readers. The thread store owns cursors
// and merging; this only paces reads. Failures back off 1 s doubling to 30 s
// and never limit how many attempts are made; a hub that requires an upgrade
// or a session that was deleted stops paging for good.

/// Where the next older page starts.
public enum HistoryPageKey: Hashable, Sendable {
    /// Nothing to read from yet: the thread has not been read.
    case unavailable
    /// The source named the end of older history.
    case end
    /// The opaque cursor of the next older page.
    case cursor(String)
}

@MainActor
@Observable
public final class HistoryPaging {
    public struct State: Hashable, Sendable {
        /// A page read is on the wire.
        public var loading = false
        /// Someone wants an older page that has not arrived yet.
        public var pending = false
        /// Why the last demanded read failed.
        public var failure: HistoryFailure?
        /// The last failure stops paging until `retryNow`.
        public var permanent = false
    }

    public private(set) var state = State()

    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private let pageKey: @MainActor () -> HistoryPageKey
    @ObservationIgnored private let loadPage: @MainActor () async throws -> Void
    @ObservationIgnored private var activeConsumers: [String: Int] = [:]
    @ObservationIgnored private var consumers: [String] = []
    @ObservationIgnored private var failures = 0
    @ObservationIgnored private var retry: Task<Void, Never>?
    @ObservationIgnored private var inFlight: Task<Void, any Error>?
    @ObservationIgnored private var closed = false

    public init(
        clock: any SessionClock,
        pageKey: @escaping @MainActor () -> HistoryPageKey,
        loadPage: @escaping @MainActor () async throws -> Void
    ) {
        self.clock = clock
        self.pageKey = pageKey
        self.loadPage = loadPage
    }

    /// Marks `consumer` as able to read now (a visible transcript, say).
    /// Only a consumer with both demand and an active reader runs retries.
    /// Calling the returned function ends this activation; later calls do
    /// nothing.
    public func activate(_ consumer: String) -> @MainActor () -> Void {
        activeConsumers[consumer, default: 0] += 1
        schedule()
        var released = false
        return { [weak self] in
            guard let self, !released else { return }
            released = true
            let remaining = (self.activeConsumers[consumer] ?? 1) - 1
            self.activeConsumers[consumer] = remaining > 0 ? remaining : nil
            if self.eligibleConsumer == nil { self.cancelRetry() }
        }
    }

    /// Asks for the next older page on behalf of `consumer`. Joins a read in
    /// flight. The returned task ends when that read settles, or at once when
    /// nothing is read now.
    @discardableResult
    public func request(_ consumer: String = "reader") -> Task<Void, any Error> {
        if closed { return Task {} }
        addConsumer(consumer)
        if let inFlight {
            if !state.pending { state.pending = true }
            return inFlight
        }
        if state.permanent || retry != nil { return Task {} }
        if eligibleConsumer == nil {
            if !state.pending { state.pending = true }
            return Task {}
        }
        let task = Task { try await self.read() }
        inFlight = task
        state = State(loading: true, pending: true)
        return task
    }

    /// Withdraws `consumer`'s demand. A page already on the wire can still
    /// merge; its failure cannot restart demand.
    public func cancel(_ consumer: String = "reader") {
        consumers.removeAll { $0 == consumer }
        if eligibleConsumer == nil { cancelRetry() }
        if !consumers.isEmpty { return }
        cancelRetry()
        failures = 0
        if state.pending || state.failure != nil || state.permanent {
            state.pending = false
            state.failure = nil
            state.permanent = false
        }
    }

    /// Ends paging for good, for a source that is gone: every consumer's
    /// demand is withdrawn, the retry timer stops, and nothing is read or
    /// retried from now on, whoever still holds an activation.
    func close() {
        closed = true
        consumers.removeAll()
        cancelRetry()
        failures = 0
        if state.pending || state.failure != nil || state.permanent {
            state.pending = false
            state.failure = nil
            state.permanent = false
        }
    }

    /// Reads now, forgetting the backoff and any permanent stop.
    @discardableResult
    public func retryNow(_ consumer: String = "reader") -> Task<Void, any Error> {
        if closed { return Task {} }
        addConsumer(consumer)
        if inFlight != nil { return request(consumer) }
        cancelRetry()
        failures = 0
        state.permanent = false
        return request(consumer)
    }

    private func addConsumer(_ consumer: String) {
        if !consumers.contains(consumer) { consumers.append(consumer) }
    }

    private func read() async throws {
        var settled: State
        var thrown: (any Error)?
        do {
            let page = pageKey()
            if case .cursor = page { try await loadPage() }
            let next = pageKey()
            let advanced: Bool
            switch (page, next) {
            case (.unavailable, _), (_, .unavailable): advanced = false
            case (.cursor, _): advanced = next != page
            case (.end, _): advanced = true
            }
            if advanced {
                failures = 0
                consumers.removeAll()
                settled = State()
            } else {
                // An unavailable or unmoved page leaves demand unresolved, but
                // only a rejected read is a failure to show.
                failures += 1
                settled = State(pending: !consumers.isEmpty)
            }
        } catch {
            failures += 1
            let demanded = !consumers.isEmpty
            let permanent = demanded && Self.isPermanent(error)
            if !demanded { failures = 0 }
            settled = State(
                pending: demanded && !permanent,
                failure: demanded ? HistoryFailure(errorInfo: (error as? WireCallError)?.evenerErrorInfo) : nil,
                permanent: permanent
            )
            thrown = error
        }
        // Release the read and arm pacing before publishing, so the next
        // demand either reads the next cursor or respects backoff.
        inFlight = nil
        state = settled
        schedule()
        if let thrown { throw thrown }
    }

    /// An upgrade-required hub or a deleted session never pages again.
    private static func isPermanent(_ error: any Error) -> Bool {
        guard let wireError = error as? WireCallError else { return false }
        return wireError.evenerErrorInfo == ErrorInfo.upgradeRequired.rawValue
            || wireError.mutationOutcome == .targetDeleted
    }

    private func cancelRetry() {
        retry?.cancel()
        retry = nil
    }

    /// Paces the next attempt: limits the request rate, never the number or
    /// duration of attempts.
    private func schedule() {
        guard eligibleConsumer != nil, state.pending, inFlight == nil, retry == nil else { return }
        let delay = RetryBackoff.delay(afterFailures: failures)
        retry = Task { [clock] in
            do {
                try await clock.sleep(for: delay)
            } catch {
                return
            }
            self.retry = nil
            if let consumer = self.eligibleConsumer { self.request(consumer) }
        }
    }

    private var eligibleConsumer: String? {
        consumers.first { (activeConsumers[$0] ?? 0) > 0 }
    }
}

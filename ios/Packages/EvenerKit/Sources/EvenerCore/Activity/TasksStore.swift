import AppWire
import AppWireTypes
import Foundation
import Observation

/// One session's task list, the agent's plan. Port of
/// appwire-client/typescript/taskPanelState.ts for one ref.
///
/// While observed, reads the list on every `evener/task/updated` or
/// `evener/thread/resync` for this session's ref and thread, and after a
/// reconnect. A failed read retries by itself with capped
/// backoff. Overlapping refreshes coalesce: one read at a time, and a
/// refresh asked for during a read makes the read's answer stale and reads
/// once more.
///
/// The store follows one thread: `threadId` filters the notifications that
/// reread it, as the reference's watch does. A session that restarts under a
/// new thread id (its `WireThread.id` changes for the same ref) sends its
/// task updates under that id, which this store ignores. The owner must then
/// retire this store and provide a new one for the new thread id.
@MainActor
@Observable
public final class TasksStore {
    public let ref: String
    public let threadId: String

    /// Nil until a list has loaded; empty is a confirmed-empty list. A failure
    /// keeps the last list rather than blanking it.
    public private(set) var tasks: [WireTask]?
    /// The source cannot answer `evener/tasks/list` at all.
    public private(set) var unsupported = false
    public private(set) var failure: ActivityFailure?
    public private(set) var loading = false

    @ObservationIgnored private let hub: any ActivityHub
    @ObservationIgnored private let clock: any SessionClock
    @ObservationIgnored private var run: Task<Void, Never>?
    @ObservationIgnored private var dirty = false
    @ObservationIgnored private var listener: Task<Void, Never>?
    @ObservationIgnored private var connectedGeneration: Int?
    /// Whether the connection was ready when `start()` subscribed: a store
    /// started offline reads again on its first connection.
    @ObservationIgnored private var connectedAtStart = false
    @ObservationIgnored private var failures = 0
    @ObservationIgnored private var retry: Task<Void, Never>?
    @ObservationIgnored private var observers = 0
    @ObservationIgnored private var disposed = false

    public init(hub: any ActivityHub, ref: String, threadId: String, clock: any SessionClock) {
        self.hub = hub
        self.ref = ref
        self.threadId = threadId
        self.clock = clock
    }

    /// The task list and task detail share a live read until their last view leaves.
    public func observe() -> ActivityObservation {
        guard !disposed else { return ActivityObservation {} }
        observers += 1
        if observers == 1 { startWatching() }
        return ActivityObservation { [weak self] in
            guard let self, !self.disposed else { return }
            self.observers -= 1
            if self.observers == 0 { self.stopWatching() }
        }
    }

    private func startWatching() {
        connectedAtStart = hub.isConnected
        let events = hub.activityEvents()
        listener = Task { [weak self] in
            for await event in events {
                guard let self, !Task.isCancelled else { return }
                self.handle(event)
            }
        }
        refresh()
    }

    private func stopWatching() {
        listener?.cancel()
        listener = nil
        connectedGeneration = nil
        cancelRetry()
    }

    /// The owning session closed or moved to another thread.
    public func dispose() {
        disposed = true
        loading = false
        stopWatching()
    }

    /// Reads the list, joining a read in flight by making it read again.
    /// Returns when the list on screen is as new as this request.
    @discardableResult
    public func refresh() -> Task<Void, Never> {
        if disposed { return run ?? Task {} }
        cancelRetry()
        if let run {
            dirty = true
            return run
        }
        let task = Task { [weak self] in
            guard let self else { return }
            await self.readUntilClean()
            self.run = nil
            self.scheduleRetry()
        }
        run = task
        return task
    }

    private func readUntilClean() async {
        guard !disposed else { return }
        repeat {
            dirty = false
            loading = true
            unsupported = false
            failure = nil
            let outcome: Result<TaskListResponse, any Error>
            do {
                outcome = .success(try await hub.call(.evenerTasksList, TaskListParams(ref: ref)))
            } catch {
                outcome = .failure(error)
            }
            guard !disposed else { return }
            // A newer request made this answer stale: read again instead.
            if dirty { continue }
            loading = false
            switch outcome {
            case .success(let response):
                // An old daemon with no task store answers null.
                if let data = response.data {
                    tasks = data
                } else {
                    tasks = nil
                    unsupported = true
                }
            case .failure(let error):
                if let wire = error as? WireCallError, wire.hasInfo(.actionUnavailable) {
                    tasks = nil
                    unsupported = true
                } else {
                    failure = ActivityFailure(error)
                }
            }
        } while dirty
        failures = failure == nil ? 0 : failures + 1
    }

    /// A failed read tries again with capped backoff while the store is
    /// started; unsupported is an answer, not a failure.
    private func scheduleRetry() {
        guard listener != nil, failure != nil else { return }
        let delay = RetryBackoff.delay(afterFailures: failures)
        retry = Task { [weak self, clock] in
            do {
                try await clock.sleep(for: delay)
            } catch {
                return
            }
            guard let self, !Task.isCancelled else { return }
            self.retry = nil
            self.refresh()
        }
    }

    private func cancelRetry() {
        retry?.cancel()
        retry = nil
    }

    private func handle(_ event: ActivityHubEvent) {
        switch event {
        case .connected(let generation):
            let known = connectedGeneration
            connectedGeneration = generation
            let reconnected = known.map { generation > $0 } ?? !connectedAtStart
            if reconnected { refresh() }
        case .missed:
            refresh()
        case .notification(.taskUpdated(let params)):
            if params.ref == ref, params.threadId == threadId { refresh() }
        case .notification(.resync(let params)):
            if params.ref == ref, params.threadId == threadId { refresh() }
        case .notification:
            break
        }
    }
}

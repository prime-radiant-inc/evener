import AppWire
import AppWireTypes
import Observation
import os

/// What the connection tells thread sync, in order.
public enum ThreadSyncEvent: Sendable {
    /// A connection generation is ready.
    case connected(generation: Int)
    case notification(ThreadNotification)
    /// Notifications were dropped before they were read.
    case missed
}

/// One hub's thread stores, shared by ref: opening a session twice (its
/// conversation and a Needs-you card, say) shares one store and one
/// subscription. Feeds every store and the subscription registry from one
/// source, so they see frames in the same order, and that order is the
/// hub's: `receive(_:)` runs for each event in turn, and the reads the stores
/// and the registry make are applied in turn with it.
@MainActor
public final class ThreadStores {
    /// The connection's shared subscriptions, for any other owner that needs
    /// a session's notifications (session activity, say).
    public let subscriptions: ThreadSubscriptionRegistry

    private let wire: any ThreadWire
    private let clock: any SessionClock
    private let diagnose: @MainActor (ThreadSyncDiagnostic) -> Void
    private var entries: [String: Entry] = [:]
    private var openings: [String: Int] = [:]
    private var lastGeneration: Int?
    private var stopListening: (@MainActor () -> Void)?

    private final class Entry {
        let store: ThreadStore
        var holders = 0

        init(store: ThreadStore) {
            self.store = store
        }
    }

    private static let logger = Logger(subsystem: "com.primeradiant.evener.ios", category: "ThreadSync")

    /// Stores over `wire`, fed through `receive(_:)`.
    public init(
        wire: any ThreadWire,
        clock: any SessionClock,
        diagnose: @escaping @MainActor (ThreadSyncDiagnostic) -> Void = ThreadStores.log
    ) {
        self.wire = wire
        self.clock = clock
        self.diagnose = diagnose
        subscriptions = ThreadSubscriptionRegistry(wire: wire)
    }

    /// Stores over `session`, hearing everything it hears, in the hub's
    /// order, until `close()`.
    public convenience init(session: HubSession) {
        self.init(wire: session, clock: session.clock)
        stopListening = session.listen { [weak self] event in
            guard let self else { return }
            switch event {
            case .connected(let generation):
                self.receive(.connected(generation: generation))
            case .notification(let notification):
                if let decoded = ThreadNotification(notification) { self.receive(.notification(decoded)) }
            case .missed:
                self.receive(.missed)
            }
        }
    }

    public static func log(_ diagnostic: ThreadSyncDiagnostic) {
        switch diagnostic {
        case .readWithoutSnapshot(let ref):
            logger.notice("read without a snapshot replaced thread \(ref, privacy: .private) wholesale")
        case .pageWithoutSnapshot(let ref):
            logger.notice("older page without a snapshot was not merged into thread \(ref, privacy: .private)")
        }
    }

    /// Opens `ref`'s store, sharing the one already open. Release the handle
    /// when done; the last release closes the store and unsubscribes.
    public func open(_ ref: String) -> ThreadStoreHandle {
        open(ref, checkpoint: nil)
    }

    func open(_ ref: String, checkpoint: Task<ConversationCheckpoint?, Never>?) -> ThreadStoreHandle {
        openings[ref, default: 0] += 1
        let entry: Entry
        if let held = entries[ref] {
            entry = held
        } else {
            let store = ThreadStore(
                ref: ref,
                wire: wire,
                history: subscriptions.history,
                lease: subscriptions.lease(ref),
                clock: clock,
                checkpoint: checkpoint,
                diagnose: diagnose
            )
            entry = Entry(store: store)
            entries[ref] = entry
            store.start()
        }
        entry.holders += 1
        return ThreadStoreHandle(store: entry.store) { [weak self] in self?.release(ref) }
    }

    /// A store of its own for `ref`, for an owner that keeps no live view: it
    /// reads once, folded by the same code as a shared store's, and hears no
    /// notification. It holds a share of `ref`'s lease only until it is
    /// closed. A hub subscribes a connection that reads a session with a live
    /// relay, asked or not, so the share is what releases that subscription
    /// when no view holds one. Start it, and close it when its read lands.
    func detachedStore(_ ref: String, checkpoint: Task<ConversationCheckpoint?, Never>?) -> ThreadStore {
        ThreadStore(
            ref: ref,
            wire: wire,
            history: subscriptions.history,
            lease: subscriptions.lease(ref),
            clock: clock,
            checkpoint: checkpoint,
            diagnose: diagnose
        )
    }

    /// How many times `ref` has been opened. A change across a detached
    /// store's read means a view held the session meanwhile and may have saved a
    /// newer copy than that read's.
    func openings(of ref: String) -> Int {
        openings[ref] ?? 0
    }

    /// The open store for `ref`, if any.
    public func store(for ref: String) -> ThreadStore? {
        entries[ref]?.store
    }

    private func release(_ ref: String) {
        guard let entry = entries[ref] else { return }
        entry.holders -= 1
        if entry.holders > 0 { return }
        entries[ref] = nil
        entry.store.close()
    }

    /// Feeds one connection event to the subscriptions, then the stores.
    public func receive(_ event: ThreadSyncEvent) {
        switch event {
        case .connected(let generation):
            let previous = lastGeneration
            lastGeneration = generation
            subscriptions.connectionReady(generation: generation)
            for entry in Array(entries.values) {
                if let previous, previous != generation {
                    entry.store.connectionChanged()
                } else {
                    entry.store.connectionAvailable()
                }
            }
        case .missed:
            subscriptions.notificationsMissed()
            for entry in Array(entries.values) { entry.store.connectionChanged() }
        case .notification(let notification):
            subscriptions.admit(notification)
            let routing = notification.routing
            if !routing.ref.isEmpty {
                entries[routing.ref]?.store.receive(notification)
                return
            }
            for entry in Array(entries.values)
            where notification.targets(ref: entry.store.ref, threadId: entry.store.model?.threadId ?? "") {
                entry.store.receive(notification)
            }
        }
    }

    /// Stops following the session and closes every store.
    public func close() {
        stopListening?()
        stopListening = nil
        for entry in entries.values { entry.store.close() }
        entries.removeAll()
    }
}

/// One holder's share of a thread store. `release()` gives it up; later
/// calls do nothing. Dropping the handle gives it up too, so keep the handle
/// for as long as the store is in use: a store whose last handle is gone is
/// closed and reads nothing more.
@MainActor
public final class ThreadStoreHandle {
    public let store: ThreadStore
    private var onRelease: (@MainActor () -> Void)?

    init(store: ThreadStore, onRelease: @escaping @MainActor () -> Void) {
        self.store = store
        self.onRelease = onRelease
    }

    isolated deinit {
        onRelease?()
    }

    public func release() {
        let release = onRelease
        onRelease = nil
        release?()
    }
}

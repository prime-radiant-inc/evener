import AppWireTypes
import Foundation
import Synchronization

/// What one listener hears from a connection, in order.
public enum ConnectionEvent: Sendable {
    /// A handshake completed and this generation of the connection is ready.
    /// Subscriptions do not survive a reconnect and nothing is replayed, so a
    /// listener rereads what it shows and subscribes again.
    case connected(generation: Int)
    /// A notification the hub pushed.
    case notification(HubNotification)
    /// This listener fell behind and notifications it had not read yet were
    /// discarded. Treat it like a reconnect: reread what you show.
    case missed
}

/// One notification frame, kept as bytes until a listener asks for its params.
public struct HubNotification: Sendable {
    public let method: String
    /// The connection generation the notification arrived on.
    public let generation: Int
    let frame: WireFrame

    /// Decodes the params when this is `notification`; nil when it is some
    /// other notification. Throws when the params do not decode as `P`.
    public func params<P>(as notification: WireNotification<P>) throws -> P? {
        guard notification.name == method else { return nil }
        return try frame.decode(P.self, from: .params)
    }
}

/// The listeners one source of connection events fans out to. Each reads its
/// own stream at its own pace from a bounded mailbox (see
/// `NotificationMailbox`), so a slow listener costs the others nothing.
public struct ConnectionListeners: Sendable {
    private struct Entry: Sendable {
        weak var mailbox: NotificationMailbox?
    }

    private var entries: [Entry] = []
    private var finished = false

    public init() {}

    /// A new stream for one listener, which first hears `first` when given
    /// one. The stream ends at once when `finish()` was already called.
    public mutating func join(
        first: ConnectionEvent? = nil,
        bufferLimit: Int = 4096,
        byteLimit: Int = 16 << 20
    ) -> AsyncStream<ConnectionEvent> {
        let mailbox = NotificationMailbox(limit: bufferLimit, byteLimit: byteLimit)
        if let first { mailbox.offer(first) }
        if finished { mailbox.finish() }
        entries.removeAll { $0.mailbox == nil || $0.mailbox!.isFinished }
        entries.append(Entry(mailbox: mailbox))
        return AsyncStream(unfolding: { await mailbox.next() }, onCancel: { mailbox.finish() })
    }

    /// Queues `event` for every listener still reading.
    public mutating func broadcast(_ event: ConnectionEvent) {
        var anyGone = false
        for entry in entries {
            guard let mailbox = entry.mailbox else {
                anyGone = true
                continue
            }
            mailbox.offer(event)
        }
        if anyGone { entries.removeAll { $0.mailbox == nil } }
    }

    /// Ends every stream after what it already holds, and every later one at
    /// once.
    public mutating func finish() {
        finished = true
        for entry in entries { entry.mailbox?.finish() }
        entries.removeAll()
    }
}

/// One listener's queue of undelivered events.
///
/// The connection never waits for a listener. Each queue is bounded by a count
/// and by the bytes of the frames it holds. When a new notification does not
/// fit, the whole backlog is discarded and replaced by one `.missed` event, the
/// newest `.connected` event the backlog held (if any), and the new
/// notification: the listener must reread anyway, and the
/// reread supersedes everything it skipped, so dropping the backlog frees its
/// memory at once instead of keeping stale frames around.
final class NotificationMailbox: Sendable {
    private struct State {
        var queue: [ConnectionEvent] = []
        var head = 0
        var bytes = 0
        var finished = false
        var waiter: CheckedContinuation<ConnectionEvent?, Never>?

        var count: Int { queue.count - head }
    }

    private let state = Mutex(State())
    private let limit: Int
    private let byteLimit: Int

    init(limit: Int, byteLimit: Int) {
        // Room for the `.missed`, `.connected`, and new event an overflow leaves.
        self.limit = max(limit, 3)
        self.byteLimit = byteLimit
    }

    var isFinished: Bool {
        state.withLock { $0.finished }
    }

    func offer(_ event: ConnectionEvent) {
        let cost: Int
        if case .notification(let notification) = event {
            cost = notification.frame.bytes.count
        } else {
            cost = 0
        }
        let waiter = state.withLock { state -> CheckedContinuation<ConnectionEvent?, Never>? in
            guard !state.finished else { return nil }
            if let waiter = state.waiter {
                state.waiter = nil
                return waiter
            }
            if state.count > 0, state.count >= limit || state.bytes + cost > byteLimit {
                // The newest generation announcement survives the discard:
                // without it the listener cannot tell its subscriptions died.
                let connected = state.queue[state.head...].last { event in
                    if case .connected = event { return true }
                    return false
                }
                state.queue = [.missed] + (connected.map { [$0] } ?? [])
                state.head = 0
                state.bytes = 0
            }
            state.queue.append(event)
            state.bytes += cost
            return nil
        }
        waiter?.resume(returning: event)
    }

    func next() async -> ConnectionEvent? {
        await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<ConnectionEvent?, Never>) in
                let ready = state.withLock { state -> (Bool, ConnectionEvent?) in
                    if state.count > 0 {
                        let event = state.queue[state.head]
                        state.head += 1
                        if case .notification(let notification) = event { state.bytes -= notification.frame.bytes.count }
                        if state.head > 64, state.head * 2 > state.queue.count {
                            state.queue.removeFirst(state.head)
                            state.head = 0
                        }
                        return (true, event)
                    }
                    if state.finished { return (true, nil) }
                    state.waiter = continuation
                    return (false, nil)
                }
                if ready.0 { continuation.resume(returning: ready.1) }
            }
        } onCancel: {
            finish()
        }
    }

    /// Ends the stream after what is already queued; later offers are dropped.
    func finish() {
        let waiter = state.withLock { state -> CheckedContinuation<ConnectionEvent?, Never>? in
            state.finished = true
            defer { state.waiter = nil }
            return state.waiter
        }
        waiter?.resume(returning: nil)
    }
}

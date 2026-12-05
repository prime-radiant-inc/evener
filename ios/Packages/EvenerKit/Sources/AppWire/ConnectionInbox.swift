import Synchronization

/// Everything one connection hears, in the order it heard it, for exactly one
/// consumer: every state change, every notification, and the outcome of every
/// call begun with `HubConnection.begin`.
///
/// This is what lets a consumer rely on the hub's order. The connection puts
/// each of these here from the one place it handles a frame, so a call's
/// answer and the notifications around it sit in this queue in the order the
/// hub sent them, and readiness sits ahead of everything its generation
/// delivers. A consumer that finishes with each event before it takes the
/// next therefore applies them in the hub's order. `HubConnection.call`
/// resumes its caller on a separate path and promises no order against
/// notifications.
///
/// The connection never waits for the consumer. Notifications are bounded by
/// a count and by the bytes of their frames; when a new one does not fit, the
/// notifications already queued are discarded and one `.missed` takes their
/// place, after every state change and answer still queued, so the consumer
/// rereads only once it has applied everything the reread supersedes. State
/// changes and answers are never discarded: there are few of them, and a
/// dropped answer would leave its caller waiting.
public final class ConnectionInbox<InitializeResult: Sendable>: Sendable {
    public enum Event: Sendable {
        /// The connection's state changed. `.ready` is the announcement of a
        /// new generation: there is no separate connected event to race it.
        case state(ConnectionState<InitializeResult>)
        /// A notification the hub pushed.
        case notification(HubNotification)
        /// Notifications that came before this point were discarded unread.
        /// Treat it like a reconnect: reread what you show.
        case missed
        /// The outcome of the call begun as `call`: its decoded result, or
        /// the error that ended it.
        case answer(call: Int, Result<any Sendable, any Error>)
    }

    private struct State {
        var queue: [Event] = []
        var head = 0
        var notifications = 0
        var bytes = 0
        var finished = false
        var waiter: CheckedContinuation<Event?, Never>?

        var isEmpty: Bool { head == queue.count }
    }

    private let state = Mutex(State())
    private let notificationLimit: Int
    private let byteLimit: Int

    /// An inbox that holds at most `notificationLimit` unread notifications
    /// and `byteLimit` bytes of their frames.
    public init(notificationLimit: Int = 4096, byteLimit: Int = 16 << 20) {
        self.notificationLimit = max(notificationLimit, 1)
        self.byteLimit = byteLimit
    }

    /// The next event, waiting for one. Nil once the connection has closed
    /// and everything it queued was taken, or when the waiting task is
    /// cancelled. For one consumer: two tasks must not wait at once.
    public func next() async -> Event? {
        await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<Event?, Never>) in
                let ready = state.withLock { state -> (Bool, Event?) in
                    if !state.isEmpty {
                        let event = state.queue[state.head]
                        state.head += 1
                        if case .notification(let notification) = event {
                            state.notifications -= 1
                            state.bytes -= notification.frame.bytes.count
                        }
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

    func offer(_ event: Event) {
        let waiter = state.withLock { state -> CheckedContinuation<Event?, Never>? in
            guard !state.finished else { return nil }
            if let waiter = state.waiter {
                state.waiter = nil
                return waiter
            }
            if case .notification(let notification) = event {
                let cost = notification.frame.bytes.count
                if state.notifications > 0,
                    state.notifications >= notificationLimit || state.bytes + cost > byteLimit
                {
                    var kept = state.queue[state.head...].filter { queued in
                        switch queued {
                        case .state, .answer: true
                        case .notification, .missed: false
                        }
                    }
                    kept.append(.missed)
                    state.queue = kept
                    state.head = 0
                    state.notifications = 0
                    state.bytes = 0
                }
                state.notifications += 1
                state.bytes += cost
            }
            state.queue.append(event)
            return nil
        }
        waiter?.resume(returning: event)
    }

    /// Ends the inbox after what is already queued; later offers are dropped.
    func finish() {
        let waiter = state.withLock { state -> CheckedContinuation<Event?, Never>? in
            state.finished = true
            defer { state.waiter = nil }
            return state.waiter
        }
        waiter?.resume(returning: nil)
    }

    var isFinished: Bool {
        state.withLock { $0.finished }
    }
}

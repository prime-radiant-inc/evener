import Foundation
import Synchronization

/// A socket whose hub side is a script: tests, SwiftUI previews, and demos
/// deliver the hub's frames one at a time and read back what the client sent.
///
/// Every wait on the hub's side gives up when its task is cancelled, so a
/// test that waits for something that never happens fails at its time limit
/// instead of hanging.
public final class ScriptedTransport: WireTransport {
    /// Answers a frame the client sent with frames from the hub. Lets a
    /// preview run a connection without anyone driving it.
    public typealias AutoReply = @Sendable (_ sentFrame: String) -> [String]

    private typealias Waiter<T> = (id: ObjectIdentifier, continuation: CheckedContinuation<T, Never>)

    private struct State {
        var inbound: [Data] = []
        var receiver: CheckedContinuation<Data, any Error>?
        var sent: [String] = []
        var readCursor = 0
        var sentWaiters: [Waiter<String?>] = []
        var closed = false
        var closeWaiters: [Waiter<Void>] = []
    }

    private let state = Mutex(State())
    private let autoReply: AutoReply?

    public init(autoReply: AutoReply? = nil) {
        self.autoReply = autoReply
    }

    // MARK: The hub's side

    /// Delivers one frame from the hub to the client. Ignored once closed.
    public func deliver(_ text: String) {
        let frame = Data(text.utf8)
        let receiver = state.withLock { state -> CheckedContinuation<Data, any Error>? in
            guard !state.closed else { return nil }
            if let receiver = state.receiver {
                state.receiver = nil
                return receiver
            }
            state.inbound.append(frame)
            return nil
        }
        receiver?.resume(returning: frame)
    }

    /// Every frame the client has sent, oldest first.
    public var sentFrames: [String] {
        state.withLock { $0.sent }
    }

    /// The next sent frame not yet returned by this method, waiting for the
    /// client to send one. Nil once the socket is closed with nothing left,
    /// or when the waiting task is cancelled.
    public func nextSent() async -> String? {
        await cancellableWait(
            cancelledValue: nil,
            register: { id, continuation in
                state.withLock { state -> String?? in
                    if state.readCursor < state.sent.count {
                        state.readCursor += 1
                        return .some(state.sent[state.readCursor - 1])
                    }
                    if state.closed { return .some(nil) }
                    state.sentWaiters.append((id, continuation))
                    return nil
                }
            },
            unregister: { [self] id in removeSentWaiter(id) }
        )
    }

    /// Drops the connection from the hub's side.
    public func dropFromHub() {
        shutDown()
    }

    public var isClosed: Bool {
        state.withLock { $0.closed }
    }

    /// Returns once the socket is closed by either side, or the waiting task
    /// is cancelled.
    public func waitUntilClosed() async {
        await cancellableWait(
            cancelledValue: (),
            register: { id, continuation in
                state.withLock { state -> Void? in
                    if state.closed { return () }
                    state.closeWaiters.append((id, continuation))
                    return nil
                }
            },
            unregister: { [self] id in removeCloseWaiter(id) }
        )
    }

    private func removeSentWaiter(_ id: ObjectIdentifier) -> CheckedContinuation<String?, Never>? {
        state.withLock { state in
            guard let index = state.sentWaiters.firstIndex(where: { $0.id == id }) else { return nil }
            return state.sentWaiters.remove(at: index).continuation
        }
    }

    private func removeCloseWaiter(_ id: ObjectIdentifier) -> CheckedContinuation<Void, Never>? {
        state.withLock { state in
            guard let index = state.closeWaiters.firstIndex(where: { $0.id == id }) else { return nil }
            return state.closeWaiters.remove(at: index).continuation
        }
    }

    // MARK: WireTransport

    public func send(_ frame: Data) async throws {
        let text = String(decoding: frame, as: UTF8.self)
        let waiter = try state.withLock { state -> CheckedContinuation<String?, Never>? in
            guard !state.closed else { throw WireTransportError.closed }
            state.sent.append(text)
            guard !state.sentWaiters.isEmpty else { return nil }
            state.readCursor += 1
            return state.sentWaiters.removeFirst().continuation
        }
        waiter?.resume(returning: text)
        for reply in autoReply?(text) ?? [] { deliver(reply) }
    }

    public func receive() async throws -> Data {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Data, any Error>) in
                let outcome = state.withLock { state -> Result<Data, any Error>? in
                    if !state.inbound.isEmpty { return .success(state.inbound.removeFirst()) }
                    if state.closed { return .failure(WireTransportError.closed) }
                    state.receiver = continuation
                    return nil
                }
                if let outcome { continuation.resume(with: outcome) }
            }
        } onCancel: {
            let receiver = state.withLock { state -> CheckedContinuation<Data, any Error>? in
                defer { state.receiver = nil }
                return state.receiver
            }
            receiver?.resume(throwing: CancellationError())
        }
    }

    public func close() async {
        shutDown()
    }

    private func shutDown() {
        let (receiver, sentWaiters, closeWaiters) = state.withLock {
            state -> (CheckedContinuation<Data, any Error>?, [Waiter<String?>], [Waiter<Void>]) in
            guard !state.closed else { return (nil, [], []) }
            state.closed = true
            state.inbound.removeAll()
            defer {
                state.receiver = nil
                state.sentWaiters.removeAll()
                state.closeWaiters.removeAll()
            }
            return (state.receiver, state.sentWaiters, state.closeWaiters)
        }
        receiver?.resume(throwing: WireTransportError.closed)
        for waiter in sentWaiters { waiter.continuation.resume(returning: nil) }
        for waiter in closeWaiters { waiter.continuation.resume() }
    }
}

/// The dialing side of a scripted hub: each dial the client makes either
/// fails with a scripted error or opens a new `ScriptedTransport`.
public final class ScriptedHub: Sendable {
    private struct State {
        var refusals: [any Error] = []
        var accepted: [ScriptedTransport] = []
        var handedOut = 0
        var connectionWaiters: [(id: ObjectIdentifier, continuation: CheckedContinuation<ScriptedTransport?, Never>)] = []
        var dialCount = 0
    }

    private let state = Mutex(State())
    private let autoReply: ScriptedTransport.AutoReply?

    public init(autoReply: ScriptedTransport.AutoReply? = nil) {
        self.autoReply = autoReply
    }

    public var dialer: WireDialer {
        { [self] in try self.dial() }
    }

    /// Makes the next dial that is not already scripted fail with `error`.
    public func refuseNextDial(with error: any Error) {
        state.withLock { $0.refusals.append(error) }
    }

    /// How many times the client has dialed.
    public var dialCount: Int {
        state.withLock { $0.dialCount }
    }

    /// Every socket a dial opened, oldest first.
    public var acceptedConnections: [ScriptedTransport] {
        state.withLock { $0.accepted }
    }

    /// The next opened socket not yet returned by this method, waiting for
    /// the client to dial. Throws `CancellationError` when the waiting task
    /// is cancelled first.
    public func nextConnection() async throws -> ScriptedTransport {
        let socket = await cancellableWait(
            cancelledValue: nil,
            register: { id, continuation in
                state.withLock { state -> ScriptedTransport?? in
                    guard state.handedOut < state.accepted.count else {
                        state.connectionWaiters.append((id, continuation))
                        return nil
                    }
                    state.handedOut += 1
                    return .some(state.accepted[state.handedOut - 1])
                }
            },
            unregister: { [self] id in
                state.withLock { state in
                    guard let index = state.connectionWaiters.firstIndex(where: { $0.id == id }) else { return nil }
                    return state.connectionWaiters.remove(at: index).continuation
                }
            }
        )
        guard let socket else { throw CancellationError() }
        return socket
    }

    private func dial() throws -> any WireTransport {
        let socket = ScriptedTransport(autoReply: autoReply)
        let waiter = try state.withLock { state -> CheckedContinuation<ScriptedTransport?, Never>? in
            state.dialCount += 1
            if !state.refusals.isEmpty { throw state.refusals.removeFirst() }
            state.accepted.append(socket)
            guard !state.connectionWaiters.isEmpty else { return nil }
            state.handedOut += 1
            return state.connectionWaiters.removeFirst().continuation
        }
        waiter?.resume(returning: socket)
        return socket
    }
}

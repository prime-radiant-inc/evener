import AppWire
import Foundation
import Synchronization

/// One connection to the demo hub, as the app's side of a socket.
///
/// A frame is held only until the other side takes it, so a demo left
/// running for hours holds no more than what is in flight.
final class DemoSocket: WireTransport {
    private struct State {
        /// Frames from the hub the client has not received yet.
        var toClient: [Data] = []
        var receiver: CheckedContinuation<Data, any Error>?
        /// Frames from the client the hub has not read yet.
        var toHub: [String] = []
        var reader: CheckedContinuation<String?, Never>?
        var closed = false
    }

    private let state = Mutex(State())

    // MARK: The hub's side

    /// Delivers one frame from the hub to the client. Ignored once closed.
    func deliver(_ text: String) {
        let frame = Data(text.utf8)
        let receiver = state.withLock { state -> CheckedContinuation<Data, any Error>? in
            guard !state.closed else { return nil }
            if let receiver = state.receiver {
                state.receiver = nil
                return receiver
            }
            state.toClient.append(frame)
            return nil
        }
        receiver?.resume(returning: frame)
    }

    /// The next frame the client sent, or nil once the socket is closed with
    /// nothing left to read. One task reads at a time: the hub's.
    func nextSent() async -> String? {
        await withCheckedContinuation { (continuation: CheckedContinuation<String?, Never>) in
            let immediate = state.withLock { state -> String?? in
                if !state.toHub.isEmpty { return .some(state.toHub.removeFirst()) }
                if state.closed { return .some(nil) }
                state.reader = continuation
                return nil
            }
            if let immediate { continuation.resume(returning: immediate) }
        }
    }

    // MARK: WireTransport

    func send(_ frame: Data) async throws {
        let text = String(decoding: frame, as: UTF8.self)
        let reader = try state.withLock { state -> CheckedContinuation<String?, Never>? in
            guard !state.closed else { throw WireTransportError.closed }
            if let reader = state.reader {
                state.reader = nil
                return reader
            }
            state.toHub.append(text)
            return nil
        }
        reader?.resume(returning: text)
    }

    func receive() async throws -> Data {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Data, any Error>) in
                let outcome = state.withLock { state -> Result<Data, any Error>? in
                    if !state.toClient.isEmpty { return .success(state.toClient.removeFirst()) }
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

    func close() async {
        let (receiver, reader) = state.withLock {
            state -> (CheckedContinuation<Data, any Error>?, CheckedContinuation<String?, Never>?) in
            guard !state.closed else { return (nil, nil) }
            state.closed = true
            state.toClient.removeAll()
            defer {
                state.receiver = nil
                state.reader = nil
            }
            return (state.receiver, state.reader)
        }
        receiver?.resume(throwing: WireTransportError.closed)
        reader?.resume(returning: nil)
    }

    /// How many frames wait to be taken, in both directions.
    var heldFrameCount: Int {
        state.withLock { $0.toClient.count + $0.toHub.count }
    }
}

import AppWire
import Foundation
import Synchronization

/// A socket that answers initialize and then reports itself gone on the very
/// next read, so the drop races the handshake answer to the connection.
final class AnswerThenDropTransport: WireTransport {
    private struct State {
        var inbound: [Data] = []
        var dropped = false
        var receiver: CheckedContinuation<Data, any Error>?
    }

    private let state = Mutex(State())

    func send(_ frame: Data) async throws {
        guard let sent = try? SentFrame(String(decoding: frame, as: UTF8.self)), sent.method == "initialize",
            let id = sent.id
        else { return }
        let answer = Data(#"{"id":\#(id),"result":\#(ConnectionHarness.initializeResult())}"#.utf8)
        let receiver = state.withLock { state -> CheckedContinuation<Data, any Error>? in
            state.dropped = true
            if let receiver = state.receiver {
                state.receiver = nil
                return receiver
            }
            state.inbound.append(answer)
            return nil
        }
        receiver?.resume(returning: answer)
    }

    func receive() async throws -> Data {
        try await withCheckedThrowingContinuation { continuation in
            let outcome = state.withLock { state -> Result<Data, any Error>? in
                if !state.inbound.isEmpty { return .success(state.inbound.removeFirst()) }
                if state.dropped { return .failure(WireTransportError.closed) }
                state.receiver = continuation
                return nil
            }
            if let outcome { continuation.resume(with: outcome) }
        }
    }

    func close() async {}
}

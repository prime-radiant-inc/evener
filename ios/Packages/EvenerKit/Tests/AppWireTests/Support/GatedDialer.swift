@testable import AppWire
import Synchronization

/// A dialer whose dials stay unopened until the test opens them, like a hub
/// that accepts TCP and never answers the WebSocket upgrade. An opened dial
/// goes on to `opening`; a dial whose task is cancelled first throws
/// `CancellationError` and is reported on `cancellations`.
final class GatedDialer: Sendable {
    private struct State {
        var waiters: [(id: ObjectIdentifier, continuation: CheckedContinuation<Bool, Never>)] = []
        var opensGranted = 0
    }

    private let state = Mutex(State())
    private let opening: WireDialer
    /// One element for each dial abandoned by cancellation.
    let cancellations: AsyncStream<Void>
    private let cancelled: AsyncStream<Void>.Continuation

    init(opening: @escaping WireDialer) {
        self.opening = opening
        (cancellations, cancelled) = AsyncStream.makeStream(of: Void.self)
    }

    var dialer: WireDialer {
        { [self] in try await self.dial() }
    }

    /// Opens the oldest dial still waiting, or the next dial to arrive.
    func openNextDial() {
        let waiter = state.withLock { state -> CheckedContinuation<Bool, Never>? in
            guard !state.waiters.isEmpty else {
                state.opensGranted += 1
                return nil
            }
            return state.waiters.removeFirst().continuation
        }
        waiter?.resume(returning: true)
    }

    private func dial() async throws -> any WireTransport {
        let opened = await cancellableWait(
            cancelledValue: false,
            register: { id, continuation in
                state.withLock { state -> Bool? in
                    if state.opensGranted > 0 {
                        state.opensGranted -= 1
                        return true
                    }
                    state.waiters.append((id, continuation))
                    return nil
                }
            },
            unregister: { [self] id in
                state.withLock { state in
                    guard let index = state.waiters.firstIndex(where: { $0.id == id }) else { return nil }
                    return state.waiters.remove(at: index).continuation
                }
            }
        )
        guard opened else {
            cancelled.yield()
            throw CancellationError()
        }
        return try await opening()
    }
}

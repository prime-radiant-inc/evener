import AppWire
import Foundation

/// Time for a hub session and its stores: a monotonic timeline to sleep on and
/// measure intervals with (`ConnectionClock`), and the wall-clock instant for
/// comparing with instants the hub sends. Injected so tests move time by hand.
public protocol SessionClock: ConnectionClock {
    /// The current wall-clock instant.
    func wallTime() -> Date
}

extension SessionClock {
    /// Returns once `duration` has passed on this clock. Throws
    /// `CancellationError` when the sleeping task is cancelled.
    public func sleep(for duration: Duration) async throws {
        try await sleep(until: now() + duration)
    }
}

/// The device's clocks.
public struct SystemSessionClock: SessionClock {
    private let monotonic = ContinuousConnectionClock()

    public init() {}

    public func now() -> Duration {
        monotonic.now()
    }

    public func sleep(until deadline: Duration) async throws {
        try await monotonic.sleep(until: deadline)
    }

    public func wallTime() -> Date {
        Date()
    }
}

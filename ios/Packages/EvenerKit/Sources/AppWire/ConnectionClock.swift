/// The time source for keepalive, call deadlines, and reconnect backoff.
/// Injected so tests can move time by hand.
public protocol ConnectionClock: Sendable {
    /// Time elapsed since a fixed, arbitrary origin. Never goes backward.
    func now() -> Duration

    /// Returns at or after `deadline` on this clock's timeline. Throws
    /// `CancellationError` when the sleeping task is cancelled.
    func sleep(until deadline: Duration) async throws
}

/// Real time, counted from when the clock was made. Keeps counting while the
/// device sleeps, so a deadline that passed in the background has passed.
public struct ContinuousConnectionClock: ConnectionClock {
    private let origin = ContinuousClock.now

    public init() {}

    public func now() -> Duration {
        ContinuousClock.now - origin
    }

    public func sleep(until deadline: Duration) async throws {
        try await ContinuousClock().sleep(until: origin + deadline)
    }
}

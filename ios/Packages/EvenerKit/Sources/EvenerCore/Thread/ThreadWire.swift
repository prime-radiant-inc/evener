import AppWire
import AppWireTypes

/// The calls thread sync makes on one hub connection. `HubSession` is the
/// production one; tests script their own.
@MainActor
public protocol ThreadWire: AnyObject {
    /// Whether the connection is ready, so calls go straight out.
    var isConnectionReady: Bool { get }
    var offersHistoryOutlines: Bool { get }
    /// Sends `method` and returns its decoded result, throwing the hub's
    /// error or the connection's.
    func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R
    /// Sends `method` and, when the hub answers, runs `apply` with the result
    /// in the hub's order against the notifications this wire's owner feeds
    /// thread sync: after every one the hub sent before the answer, before
    /// any it sent after. Then returns the same result. `apply` does not run
    /// when the call fails.
    func request<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R
}

extension HubSession: ThreadWire {
    public var offersHistoryOutlines: Bool { features.historyOutlineV1 }

    public var isConnectionReady: Bool {
        if case .ready = connectionState { return true }
        return false
    }

    public func request<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        try await call(method, params)
    }

    public func request<P, R>(
        _ method: WireMethod<P, R>,
        _ params: P,
        apply: @escaping @MainActor (R) -> Void
    ) async throws -> R {
        try await call(method, params, apply: apply)
    }
}

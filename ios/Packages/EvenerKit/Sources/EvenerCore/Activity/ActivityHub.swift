import AppWire
import AppWireTypes
import Foundation

/// What the session activity stores need from a hub: calls, and the
/// notifications they react to. `HubSession` is the production hub; tests
/// script one.
@MainActor
public protocol ActivityHub: AnyObject {
    /// Whether the connection is ready now. A store asks before it starts a
    /// read; a read asked for while not ready waits for the next `.connected`.
    var isConnected: Bool { get }
    var generation: Int { get }

    /// Sends `method` and returns its decoded result. Throws `WireCallError`
    /// when the hub refuses and `HubConnectionError` when no answer arrives.
    func call<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R

    /// A new stream, for one listener, of connection generations and the
    /// notifications the activity stores read, in arrival order.
    func activityEvents() -> AsyncStream<ActivityHubEvent>
}

/// One thing an activity store hears from its hub.
public enum ActivityHubEvent: Sendable {
    /// A connection generation became ready. Nothing from before it is
    /// replayed, so a listener rereads what it shows.
    case connected(generation: Int)
    /// The listener fell behind and notifications were discarded: reread.
    case missed
    case notification(ActivityNotification)
}

/// The notifications the activity stores react to, decoded.
public enum ActivityNotification: Sendable {
    case statusChanged(ThreadStatusChangedParams)
    case escalationRequested(SandboxEscalationRequested)
    case escalationResolved(SandboxEscalationResolved)
    case activityChanged(SessionActivityChangedParams)
    case resync(ThreadResyncParams)
    case taskUpdated(TaskUpdatedParams)

    /// The session ref the notification addresses.
    var ref: String {
        switch self {
        case .statusChanged(let params): params.ref
        case .escalationRequested(let params): params.ref
        case .escalationResolved(let params): params.ref
        case .activityChanged(let params): params.ref
        case .resync(let params): params.ref
        case .taskUpdated(let params): params.ref
        }
    }

    /// Decodes `notification` when it is one the activity stores read; nil for
    /// any other method, or params that do not decode.
    init?(_ notification: HubNotification) {
        do {
            if let params = try notification.params(as: .threadStatusChanged) {
                self = .statusChanged(params)
            } else if let params = try notification.params(as: .evenerSandboxEscalationRequested) {
                self = .escalationRequested(params)
            } else if let params = try notification.params(as: .evenerSandboxEscalationResolved) {
                self = .escalationResolved(params)
            } else if let params = try notification.params(as: .evenerThreadActivityChanged) {
                self = .activityChanged(params)
            } else if let params = try notification.params(as: .evenerThreadResync) {
                self = .resync(params)
            } else if let params = try notification.params(as: .evenerTaskUpdated) {
                self = .taskUpdated(params)
            } else {
                return nil
            }
        } catch {
            return nil
        }
    }
}

extension HubSession: ActivityHub {
    public var isConnected: Bool {
        if case .ready = connectionState { return true }
        return false
    }

    public func call<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        try await call(method, params, timeout: HubConnection<InitializeResponse>.defaultTimeout)
    }

    public func activityEvents() -> AsyncStream<ActivityHubEvent> {
        let (stream, continuation) = AsyncStream.makeStream(of: ActivityHubEvent.self)
        let forward = Task { [weak self] in
            guard let events = await self?.notifications() else {
                continuation.finish()
                return
            }
            for await event in events {
                switch event {
                case .connected(let generation):
                    continuation.yield(.connected(generation: generation))
                case .missed:
                    continuation.yield(.missed)
                case .notification(let notification):
                    if let decoded = ActivityNotification(notification) { continuation.yield(.notification(decoded)) }
                }
            }
            continuation.finish()
        }
        continuation.onTermination = { _ in forward.cancel() }
        return stream
    }
}

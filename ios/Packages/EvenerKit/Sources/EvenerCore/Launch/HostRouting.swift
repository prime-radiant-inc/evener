import AppWire
import AppWireTypes
import Foundation

/// The machines a session can start on. The hub's own machine is `local`;
/// every other host is named by its host name.
public enum LaunchHost {
    /// The manifest's id for the hub's own machine.
    public static let local = "local"

    /// Whether `host` is the hub's own machine. An empty host is too, so a
    /// caller that has not chosen one never wraps a call aimed at itself.
    public static func isLocal(_ host: String) -> Bool {
        host.isEmpty || host == local
    }
}

/// A host-scoped call could not be made.
public enum HostRoutingError: Error, Equatable, Sendable {
    /// The hub's allow-list does not forward this method to another host.
    case notForwardable(method: String)
}

extension HubSession {
    /// Calls `method` against `host`'s own machine. The hub's own machine
    /// takes the plain call. Any other host's call is wrapped in
    /// `evener/host/request`, whose result is the forwarded method's own
    /// result, decoded as `R`. The hub's allow-list is the boundary; a method
    /// it does not name is refused here before anything is sent.
    func call<P, R>(
        _ method: WireMethod<P, R>,
        onHost host: String,
        _ params: P
    ) async throws -> R {
        if LaunchHost.isLocal(host) {
            return try await call(method, params)
        }
        guard WireProtocol.hostRequestMethods.contains(method.name) else {
            throw HostRoutingError.notForwardable(method: method.name)
        }
        let forwarded = HostRequestParams(host: host, method: method.name, params: try JSONValue(encoding: params))
        return try await call(.evenerHostRequest, forwarded).decode(R.self)
    }
}

import AppWireTypes
import Foundation

/// Settings belong to the selected host. Only host inventory belongs to the hub.
@MainActor
public struct HostSettings {
    public let session: HubSession
    public let host: String

    public init(session: HubSession, host: String) {
        self.session = session
        self.host = host
    }

    public func call<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        try await session.call(method, onHost: host, params)
    }

    public func supports<P, R>(_ method: WireMethod<P, R>) -> Bool {
        LaunchHost.isLocal(host) || WireProtocol.hostRequestMethods.contains(method.name)
    }

    /// Joining or missing updates requires a fresh read. A remote host's
    /// settings notices arrive wrapped and name the host that owns them.
    public func followChanges(_ names: Set<String>, refresh: () async -> Void) async {
        for await event in await session.notifications() {
            switch event {
            case .connected, .missed:
                break
            case .notification(let notice):
                let method: String
                if LaunchHost.isLocal(host) {
                    method = notice.method
                } else {
                    guard let remote = try? notice.params(as: .evenerHostNotification), remote.host == host else { continue }
                    method = remote.method
                }
                guard names.contains(method) else { continue }
            }
            if Task.isCancelled { return }
            await refresh()
        }
    }

    public func launchLayer(project: String? = nil) async throws -> [String: JSONValue] {
        let get = WireMethod<LaunchConfigGetLayerParams, LaunchConfigLayer>.evenerLaunchGetLayer
        return try await call(WireMethod<LaunchConfigGetLayerParams, [String: JSONValue]>(get.name),
                              LaunchConfigGetLayerParams(cwd: project ?? "/", layer: project == nil ? "global" : "project"))
    }

    /// Merge into the latest layer the hub serves. Its whole-layer write
    /// offers no revision precondition for changes after this read.
    public func saveLaunchField(_ field: String, from original: JSONValue?, to value: JSONValue?, project: String? = nil) async throws {
        var layer = try await launchLayer(project: project)
        if layer[field] == value { return }
        guard layer[field] == original else { throw HostSettingsError.changed }
        layer[field] = value
        let set = WireMethod<LaunchConfigSetLayerParams, LaunchConfigResolved>.evenerLaunchSetLayer
        _ = try await call(WireMethod<JSONValue, LaunchConfigResolved>(set.name),
                           .object(["cwd": .string(project ?? "/"), "layer": .string(project == nil ? "global" : "project"),
                                    "config": .object(layer)]))
    }

    public func saveInstructions(_ text: String, original: String) async throws -> AgentsDocResponse {
        let current = try await call(.evenerSettingsAgentsDocGet, NoParams())
        if current.content == text { return current }
        guard current.content == original else { throw HostSettingsError.changed }
        return try await call(.evenerSettingsAgentsDocSet, AgentsDocSetParams(content: text))
    }

    /// Stored keys and signed-in accounts can coexist on the same endpoint.
    public enum Credential { case storedFile, account }

    public func remove(_ credential: Credential, from instance: InstanceEntry) async throws -> AuthStatusResponse {
        guard !instance.endpointFingerprint.isEmpty else { throw HostSettingsError.changed }
        switch credential {
        case .account:
            return try await call(.evenerAuthLogout, AuthLogoutParams(
                provider: instance.name, expectedEndpointFingerprint: instance.endpointFingerprint)).status
        case .storedFile:
            return try await call(.evenerAuthApiKeyClear, AuthApiKeyClearParams(
                provider: instance.name, expectedEndpointFingerprint: instance.endpointFingerprint))
        }
    }
}

public enum HostSettingsError: LocalizedError {
    case changed
    public var errorDescription: String? {
        String(localized: "Another client edited this setting. Reopen it to review the current value.")
    }
}

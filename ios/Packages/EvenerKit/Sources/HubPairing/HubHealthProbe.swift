import AppWireTypes
import Foundation

/// What a hub says about itself on GET /api/health, which needs no
/// credential. Field names from hubapi.HealthResponse.
public struct HubHealth: Sendable, Equatable {
    /// The hub's build version.
    public let version: String
    /// Changes every time the hub process starts.
    public let bootID: String
    /// The hub's mobile REST contract version (hubapi.MobileAPIVersion).
    public let mobileAPIVersion: Int
    /// The commit the hub was built from; empty for development builds.
    public let backendGitSHA: String
}

public enum HubHealthProbeError: Error, Equatable, Sendable {
    /// Nothing answered in time.
    case unreachable
    /// Something answered, but not with an Evener hub's health reply.
    case notAHub
}

/// Asks whether an address answers as an Evener hub, before it is saved.
public struct HubHealthProbe: Sendable {
    /// The health reply is a few hundred bytes. The hub documents no limit
    /// for it, so this one is generous and still bounded.
    static let responseLimit = 16 * 1024

    private let http: any HubHTTPClient

    public init(http: any HubHTTPClient) {
        self.http = http
    }

    public func probe(_ origin: HubOrigin) async throws(HubHealthProbeError) -> HubHealth {
        let response: HubHTTPResponse
        do {
            response = try await http.send(
                HubHTTPRequest(method: .get, url: origin.url(path: "/api/health")), responseLimit: Self.responseLimit)
        } catch .responseTooLarge {
            throw .notAHub
        } catch {
            throw .unreachable
        }
        // Lenient like Go's decoder: missing fields read as empty, unknown
        // fields are ignored. A version is what marks the reply as a hub's.
        guard response.status == 200,
              let body = try? JSONDecoder().decode(HealthResponse.self, from: response.body),
              !body.version.isEmpty
        else { throw .notAHub }
        return HubHealth(
            version: body.version,
            bootID: body.bootId,
            mobileAPIVersion: body.mobileApiVersion,
            backendGitSHA: body.backendGitSha)
    }
}

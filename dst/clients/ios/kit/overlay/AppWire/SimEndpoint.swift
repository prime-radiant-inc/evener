import Foundation

extension URLSessionWireTransport {
    /// The address the app dials for a hub, for a host that carries the
    /// frames itself.
    public static func dialedEndpoint(forOrigin origin: URL) throws -> URL {
        try endpoint(forOrigin: origin)
    }
}

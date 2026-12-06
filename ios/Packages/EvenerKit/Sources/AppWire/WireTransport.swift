import Foundation

/// One open socket to a hub. Each frame is the UTF-8 text of one WebSocket
/// text message holding one JSON object.
public protocol WireTransport: Sendable {
    /// Sends one text frame. Throws once the socket is gone.
    func send(_ frame: Data) async throws

    /// Waits for the next text frame. Throws once the socket is gone, which
    /// is how a drop is reported.
    func receive() async throws -> Data

    /// Closes the socket. Safe to call more than once.
    func close() async
}

/// Opens a new socket to the hub, authenticated and ready for the AppWire
/// handshake. Throws `WireTransportError.unauthorized` when the hub refuses
/// the credentials; any other error is a failure worth retrying.
public typealias WireDialer = @Sendable () async throws -> any WireTransport

public enum WireTransportError: Error, Equatable, Sendable {
    /// The hub answered the WebSocket upgrade with HTTP 401.
    case unauthorized
    /// The socket is closed.
    case closed
}

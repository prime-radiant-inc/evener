import Foundation
import Network
import Synchronization

/// A loopback TCP server that accepts connections and never writes a byte,
/// like a hub that accepts TCP and never answers the WebSocket upgrade.
final class SilentTCPServer: Sendable {
    private let listener: NWListener
    private let queue = DispatchQueue(label: "SilentTCPServer")
    private let accepted = Mutex<[NWConnection]>([])
    /// One element for each connection accepted.
    let connections: AsyncStream<Void>
    private let connectionArrived: AsyncStream<Void>.Continuation

    init() throws {
        // Loopback only: nothing off this machine can reach it.
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: .ipv4(.loopback), port: .any)
        listener = try NWListener(using: parameters)
        (connections, connectionArrived) = AsyncStream.makeStream(of: Void.self)
    }

    /// Starts listening on loopback and returns the port.
    func start() async throws -> UInt16 {
        listener.newConnectionHandler = { [self] connection in
            accepted.withLock { $0.append(connection) }
            connection.start(queue: queue)
            connectionArrived.yield()
        }
        let (ready, readyContinuation) = AsyncStream.makeStream(of: Result<UInt16, any Error>.self)
        listener.stateUpdateHandler = { [listener] state in
            switch state {
            case .ready: readyContinuation.yield(.success(listener.port?.rawValue ?? 0))
            case .failed(let error): readyContinuation.yield(.failure(error))
            default: break
            }
        }
        listener.start(queue: queue)
        for await outcome in ready { return try outcome.get() }
        throw CancellationError()
    }

    func stop() {
        listener.cancel()
        for connection in accepted.withLock({ $0 }) { connection.cancel() }
        connectionArrived.finish()
    }
}

import Foundation
import Synchronization

/// A socket to a hub over `URLSessionWebSocketTask`.
///
/// The upgrade carries `Authorization: Bearer <token>` and no `Origin`
/// header, no subprotocol, and no compression. The session is ephemeral, so
/// no cookie from any other hub or page can ride along. URLSession answers the
/// hub's WebSocket pings on its own.
public final class URLSessionWireTransport: WireTransport {
    private let session: URLSession
    private let task: URLSessionWebSocketTask

    /// The protocol's per-message read limit (docs/appwire-protocol.md):
    /// large image inputs and transcript replays share the socket.
    static let maximumMessageSize = 128 << 20

    public struct InvalidOrigin: Error, Equatable, Sendable {
        public let origin: URL
    }

    /// A dialer for the hub at `origin` (`http://host:port` or
    /// `https://host`), authenticating with `token`.
    public static func dialer(origin: URL, token: String) throws -> WireDialer {
        let endpoint = try endpoint(forOrigin: origin)
        return { try await URLSessionWireTransport.open(endpoint: endpoint, token: token) }
    }

    /// `<origin>/rpc`, with http mapped to ws and https to wss.
    static func endpoint(forOrigin origin: URL) throws -> URL {
        guard var components = URLComponents(url: origin, resolvingAgainstBaseURL: false),
            let host = components.host, !host.isEmpty
        else { throw InvalidOrigin(origin: origin) }
        switch components.scheme?.lowercased() {
        case "http": components.scheme = "ws"
        case "https": components.scheme = "wss"
        default: throw InvalidOrigin(origin: origin)
        }
        components.host = host.lowercased()
        components.path = "/rpc"
        components.query = nil
        components.fragment = nil
        components.user = nil
        components.password = nil
        guard let url = components.url else { throw InvalidOrigin(origin: origin) }
        return url
    }

    private init(session: URLSession, task: URLSessionWebSocketTask) {
        self.session = session
        self.task = task
    }

    static func open(endpoint: URL, token: String) async throws -> URLSessionWireTransport {
        let watcher = OpenWatcher()
        let session = URLSession(configuration: .ephemeral, delegate: watcher, delegateQueue: nil)
        var request = URLRequest(url: endpoint)
        request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        let task = session.webSocketTask(with: request)
        task.maximumMessageSize = maximumMessageSize
        let transport = URLSessionWireTransport(session: session, task: task)
        do {
            try await withTaskCancellationHandler {
                try await watcher.waitForOpen { task.resume() }
            } onCancel: {
                task.cancel()
            }
        } catch {
            await transport.close()
            if (task.response as? HTTPURLResponse)?.statusCode == 401 {
                throw WireTransportError.unauthorized
            }
            throw error
        }
        return transport
    }

    public func send(_ frame: Data) async throws {
        try await task.send(.string(String(decoding: frame, as: UTF8.self)))
    }

    public func receive() async throws -> Data {
        while true {
            switch try await task.receive() {
            case .string(let text):
                return Data(text.utf8)
            case .data:
                // AppWire sends only text frames.
                continue
            @unknown default:
                continue
            }
        }
    }

    public func close() async {
        task.cancel(with: .normalClosure, reason: nil)
        session.invalidateAndCancel()
    }
}

/// Reports whether the WebSocket upgrade succeeded. URLSession calls it on
/// its own queue, possibly before anyone is waiting, so the outcome is kept
/// until it is read.
private final class OpenWatcher: NSObject, URLSessionWebSocketDelegate, Sendable {
    private struct State {
        var outcome: Result<Void, any Error>?
        var waiter: CheckedContinuation<Void, any Error>?
    }

    private let state = Mutex(State())

    func waitForOpen(starting start: () -> Void) async throws {
        try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
            let outcome = state.withLock { state -> Result<Void, any Error>? in
                if let outcome = state.outcome { return outcome }
                state.waiter = continuation
                return nil
            }
            if let outcome {
                continuation.resume(with: outcome)
            } else {
                start()
            }
        }
    }

    private func settle(_ outcome: Result<Void, any Error>) {
        let waiter = state.withLock { state -> CheckedContinuation<Void, any Error>? in
            guard state.outcome == nil else { return nil }
            state.outcome = outcome
            defer { state.waiter = nil }
            return state.waiter
        }
        waiter?.resume(with: outcome)
    }

    func urlSession(
        _ session: URLSession, webSocketTask: URLSessionWebSocketTask, didOpenWithProtocol protocol: String?
    ) {
        settle(.success(()))
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: (any Error)?) {
        settle(.failure(error ?? WireTransportError.closed))
    }
}

import Foundation
import FoundationNetworking

// Corelibs Foundation has no default for this optional callback. The
// simulator replaces URLSessionWireTransport; it only has to compile.
extension URLSessionWebSocketDelegate {
    func urlSession(
        _ session: URLSession, webSocketTask: URLSessionWebSocketTask,
        didCloseWith closeCode: URLSessionWebSocketTask.CloseCode, reason: Data?
    ) {}
}

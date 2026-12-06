import Foundation
import Testing

@testable import AppWire

@Suite struct URLSessionWireTransportTests {
    @Test(arguments: [
        ("http://127.0.0.1:9180", "ws://127.0.0.1:9180/rpc"),
        ("https://hub.example.ts.net", "wss://hub.example.ts.net/rpc"),
        ("https://hub.example.ts.net:8443/", "wss://hub.example.ts.net:8443/rpc"),
        ("HTTP://Hub.local:1", "ws://hub.local:1/rpc"),
    ])
    func theEndpointIsTheOriginsRPCPathOverWebSocket(origin: String, endpoint: String) throws {
        #expect(try URLSessionWireTransport.endpoint(forOrigin: URL(string: origin)!).absoluteString == endpoint)
    }

    @Test(arguments: ["ftp://hub.local", "ws://hub.local", "file:///tmp/x", "http://"])
    func anOriginThatIsNotAnHTTPHostIsRefused(origin: String) {
        #expect(throws: URLSessionWireTransport.InvalidOrigin.self) {
            try URLSessionWireTransport.endpoint(forOrigin: URL(string: origin)!)
        }
    }

    /// The connection's attempt bound retires a stuck dial by cancelling its
    /// task, so a cancelled dial must give up at once rather than wait out
    /// URLSession's own request timeout.
    @Test(.timeLimit(.minutes(1)))
    func cancellingADialStuckInTheUpgradeEndsItAtOnce() async throws {
        let server = try SilentTCPServer()
        defer { server.stop() }
        let port = try await server.start()
        let endpoint = try #require(URL(string: "ws://127.0.0.1:\(port)/rpc"))

        let dial = Task { try await URLSessionWireTransport.open(endpoint: endpoint, token: "test-token") }
        for await _ in server.connections { break }
        let start = ContinuousClock.now
        dial.cancel()
        await #expect(throws: (any Error).self) { try await dial.value }
        #expect(ContinuousClock.now - start < .seconds(5))
    }

    @Test(.timeLimit(.minutes(1)))
    func aDialCancelledBeforeItStartsEndsAtOnce() async throws {
        let server = try SilentTCPServer()
        defer { server.stop() }
        let port = try await server.start()
        let endpoint = try #require(URL(string: "ws://127.0.0.1:\(port)/rpc"))

        let start = ContinuousClock.now
        let dial = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return try await URLSessionWireTransport.open(endpoint: endpoint, token: "test-token")
        }
        await #expect(throws: (any Error).self) { try await dial.value }
        #expect(ContinuousClock.now - start < .seconds(5))
    }
}

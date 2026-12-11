import AppWireTypes
import Foundation
import Testing

@testable import AppWire

/// Runs against a real hub. Skipped unless EVENER_LIVE_TESTS=1, with the hub
/// in EVENER_LIVE_HUB_ORIGIN (for example http://127.0.0.1:9180) and its
/// token in EVENER_LIVE_HUB_TOKEN. Use a disposable hub; see "A Disposable
/// Hub Needs Its Own HOME" in docs/developing-evener/testing.md.
@Suite(
    .enabled(if: ProcessInfo.processInfo.environment["EVENER_LIVE_TESTS"] == "1"),
    .timeLimit(.minutes(1))
)
struct LiveHubTests {
    private struct Recorded {
        let initialize: SentFrame
        let list: SentFrame
    }

    /// The recorded handshake frames: the same initialize params and first
    /// read the integration guide documents.
    private func recorded() throws -> Recorded {
        let fixture = URL(filePath: #filePath)
            .deletingLastPathComponent()
            .appending(path: "../../../../../docs/examples/integrations/handshake.jsonl")
            .standardized
        let lines = try String(contentsOf: fixture, encoding: .utf8).split(separator: "\n").map { try SentFrame(String($0)) }
        return Recorded(initialize: lines[0], list: lines[2])
    }

    private func connection(token: String) throws -> HubConnection<TestInitializeResult> {
        let environment = ProcessInfo.processInfo.environment
        let origin = try #require(environment["EVENER_LIVE_HUB_ORIGIN"].flatMap(URL.init(string:)))
        let initialize = try recorded().initialize
        return HubConnection(
            handshake: try Handshake(
                method: WireMethod<JSONValue, TestInitializeResult>(try #require(initialize.method)),
                params: try #require(initialize.params),
                protocolVersion: try #require(initialize.params?["protocolVersion"]?.stringValue)
            ),
            dial: try URLSessionWireTransport.dialer(origin: origin, token: token)
        )
    }

    @Test func handshakesAndReadsTheSessionList() async throws {
        let token = try #require(ProcessInfo.processInfo.environment["EVENER_LIVE_HUB_TOKEN"])
        let connection = try connection(token: token)
        await connection.resume()
        let list = try recorded().list
        let result = try await connection.call(
            WireMethod<JSONValue, JSONValue>(try #require(list.method)), try #require(list.params))
        guard case .object = result else {
            Issue.record("the session list result should be an object")
            return
        }
        guard case .ready(_, 1) = await connection.state else {
            Issue.record("expected the first generation to be ready")
            return
        }
        #expect(try await connection.call(WireMethod<NoParams, NoParams>("ping"), NoParams()) == NoParams())
        await connection.close()
    }

    @Test func aWrongTokenIsUnauthorized() async throws {
        let connection = try connection(token: "not-the-token")
        await connection.resume()
        for await state in await connection.states() {
            if case .unauthorized = state { break }
            if case .waitingToRetry = state {
                Issue.record("a refused token must be terminal, not retried")
                break
            }
        }
        await connection.close()
    }
}

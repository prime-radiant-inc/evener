import AppWire
import AppWireTypes
import Foundation
import Testing

/// The initialize result a test hub answers with. The runtime only reads the
/// protocol version; the rest proves the caller gets the hub's value back.
struct TestInitializeResult: HandshakeResult, Equatable {
    let protocolVersion: String
    let sourceId: String
}

struct TestInitializeParams: Encodable, Sendable {
    let protocolVersion: String
}

let testProtocolVersion = "test-protocol-v1"
let testInitialize = WireMethod<TestInitializeParams, TestInitializeResult>("initialize")
let echo = WireMethod<JSONValue, JSONValue>("test/echo")

/// One request frame the client sent, decoded for assertions.
struct SentFrame {
    let object: [String: JSONValue]

    init(_ text: String) throws {
        guard case .object(let members) = try JSONDecoder().decode(JSONValue.self, from: Data(text.utf8)) else {
            throw HarnessError.notAnObject(text)
        }
        object = members
    }

    var id: Int64? { object["id"]?.intValue }
    var method: String? { object["method"]?.stringValue }
    var params: JSONValue? { object["params"] }
}

enum HarnessError: Error {
    case notAnObject(String)
    case socketClosed
}

extension ScriptedTransport {
    func nextFrame() async throws -> SentFrame {
        guard let text = await nextSent() else { throw HarnessError.socketClosed }
        return try SentFrame(text)
    }

    func reply(to frame: SentFrame, result: String) {
        deliver(#"{"id":\#(frame.id!),"result":\#(result)}"#)
    }

    func notify(_ method: String, _ params: String) {
        deliver(#"{"method":"\#(method)","params":\#(params)}"#)
    }
}

struct ConnectionHarness {
    let connection: HubConnection<TestInitializeResult>
    let hub: ScriptedHub
    let clock = ManualClock()

    /// `dial` defaults to `hub`'s own dialer.
    init(
        random: Double = 0,
        hub: ScriptedHub = ScriptedHub(),
        dial: WireDialer? = nil,
        inbox: ConnectionInbox<TestInitializeResult>? = nil
    ) throws {
        self.hub = hub
        let clock = clock
        connection = HubConnection(
            handshake: try Handshake(
                method: testInitialize,
                params: TestInitializeParams(protocolVersion: testProtocolVersion),
                protocolVersion: testProtocolVersion
            ),
            dial: dial ?? hub.dialer,
            clock: clock,
            random: { random },
            inbox: inbox
        )
    }

    static func initializeResult(sourceId: String = "source-1", version: String = testProtocolVersion) -> String {
        #"{"serverInfo":{"name":"hub","version":"1"},"protocolVersion":"\#(version)","sourceId":"\#(sourceId)","features":{}}"#
    }

    /// Answers the handshake on `socket` and consumes the initialized
    /// notification that follows it.
    func completeHandshake(on socket: ScriptedTransport, sourceId: String = "source-1") async throws {
        let initialize = try await socket.nextFrame()
        #expect(initialize.method == "initialize")
        socket.reply(to: initialize, result: Self.initializeResult(sourceId: sourceId))
        let initialized = try await socket.nextFrame()
        #expect(initialized.method == "initialized")
        #expect(initialized.id == nil)
    }

    /// Resumes the connection and takes it through its first handshake.
    func connect() async throws -> ScriptedTransport {
        await connection.resume()
        let socket = try await hub.nextConnection()
        try await completeHandshake(on: socket)
        _ = await waitForState { $0.generation == 1 }
        return socket
    }

    @discardableResult
    func waitForState(
        _ matches: (ConnectionState<TestInitializeResult>) -> Bool
    ) async -> ConnectionState<TestInitializeResult> {
        for await state in await connection.states() where matches(state) {
            return state
        }
        Issue.record("the state stream ended before the expected state")
        return .closed
    }
}

extension ConnectionState {
    var generation: Int? {
        if case .ready(_, let generation) = self { return generation }
        return nil
    }

    var isWaitingToRetry: Bool {
        if case .waitingToRetry = self { return true }
        return false
    }
}

/// Collects events from a listener until `count` have arrived.
func collect(_ count: Int, from stream: AsyncStream<ConnectionEvent>) async -> [ConnectionEvent] {
    var events: [ConnectionEvent] = []
    for await event in stream {
        events.append(event)
        if events.count == count { break }
    }
    return events
}

extension Task where Failure == any Error {
    /// The task's value. A call task does not inherit the test's
    /// cancellation, so this passes it on: when a test hits its time limit,
    /// the call it waits on is cancelled instead of hanging the run.
    var outcome: Success {
        get async throws {
            try await withTaskCancellationHandler { try await value } onCancel: { cancel() }
        }
    }
}

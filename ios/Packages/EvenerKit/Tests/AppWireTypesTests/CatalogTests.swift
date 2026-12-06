import AppWireTypes
import Foundation
import Testing

/// Stands in for a connection's call: the handle fixes the params and result
/// types, so passing the wrong params cannot compile.
private func call<Params: Encodable & Sendable, Result: Decodable & Sendable>(
    _ method: WireMethod<Params, Result>, _ params: Params
) -> (name: String, result: Result.Type) {
    (method.name, Result.self)
}

private func subscribe<Params: Decodable & Sendable>(_ notification: WireNotification<Params>) -> Params.Type {
    Params.self
}

@Suite struct CatalogTests {
    @Test func callSitesNameMethodsByImplicitMember() {
        let read = call(.threadRead, ThreadReadParams(ref: "ref"))
        #expect(read.result == ThreadReadResponse.self)
        #expect(read.name == WireMethod<ThreadReadParams, ThreadReadResponse>.threadRead.name)

        let ping = call(.ping, NoParams())
        #expect(ping.result == EmptyResponse.self)
    }

    @Test func notificationsCarryTheirParamsType() {
        #expect(subscribe(.threadStatusChanged) == ThreadStatusChangedParams.self)
        #expect(subscribe(.evenerMarketplaceUpdated) == NoParams.self)
    }

    /// A payload-free notification or result decodes whether the hub sends
    /// an empty object or null, as Go's EmptyParams does, and still sends {}.
    @Test func noParamsDecodesNullAndEncodesAnEmptyObject() throws {
        _ = try decodeWire(NoParams.self, from: Data("null".utf8))
        _ = try decodeWire(NoParams.self, from: Data(#"{"unknown":1}"#.utf8))
        #expect(try decodeWire(JSONValue.self, from: try encodeWire(NoParams())) == .object([:]))
        #expect(throws: (any Error).self) { try decodeWire(NoParams.self, from: Data("1".utf8)) }
    }

    /// Methods with a union result decode each arm by its discriminators, and
    /// keep an arm this client has never seen.
    @Test func unionResultKeepsAnUnknownArm() throws {
        let json = try encodeWire(JSONValue.object(["outcome": "an-outcome-from-a-newer-hub", "extra": 1]))
        let result = try decodeWire(EvenerHostPlanResult.self, from: json)
        guard case .unknown(let raw) = result else {
            Issue.record("an unknown outcome decoded as a known arm")
            return
        }
        #expect(try decodeWire(JSONValue.self, from: try encodeWire(result)) == raw)
    }

    /// An enum value this client has never seen decodes and encodes unchanged.
    @Test func openEnumKeepsAnUnknownValue() throws {
        let json = try encodeWire(JSONValue.string("a-state-from-a-newer-hub"))
        let state = try decodeWire(SessionState.self, from: json)
        #expect(!SessionState.allKnown.contains(state))
        #expect(try encodeWire(state) == json)
    }

    @Test func errorInfoValuesAreDistinct() {
        #expect(Set(ErrorInfo.allKnown).count == ErrorInfo.allKnown.count)
        #expect(ErrorInfo.allKnown.contains(.invalidParams))
    }

    /// A Go type named like a system type is renamed, so a file importing
    /// AppWireTypes still means Swift's Task and Foundation's Thread.
    @Test func systemTypeNamesStayTheSystemTypes() async {
        let task = Task { 1 }
        #expect(await task.value == 1)
        let thread: Thread = Thread()
        #expect(!thread.isExecuting)
        #expect(WireThread().id.isEmpty)
    }
}

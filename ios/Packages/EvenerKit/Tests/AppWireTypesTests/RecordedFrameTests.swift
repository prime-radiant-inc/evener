import AppWireTypes
import Foundation
import Testing

/// One frame from a recorded fixture, with where it came from.
struct RecordedFrame: Sendable, CustomTestStringConvertible {
    var file: String
    var line: Int
    var frame: JSONValue

    var testDescription: String { "\(file):\(line)" }
}

private func frames(inJSONLines relativePath: String) -> [RecordedFrame] {
    let url = repositoryRoot().appendingPathComponent(relativePath)
    guard let text = try? String(contentsOf: url, encoding: .utf8) else {
        return [RecordedFrame(file: relativePath, line: 0, frame: .null)]
    }
    var out: [RecordedFrame] = []
    for (index, line) in text.split(separator: "\n", omittingEmptySubsequences: false).enumerated() {
        guard !line.trimmingCharacters(in: .whitespaces).isEmpty else { continue }
        let frame = (try? decodeWire(JSONValue.self, from: Data(line.utf8))) ?? .null
        out.append(RecordedFrame(file: relativePath, line: index + 1, frame: frame))
    }
    return out
}

private func files(in relativeDirectory: String, suffix: String) -> [String] {
    let directory = repositoryRoot().appendingPathComponent(relativeDirectory)
    let names = (try? FileManager.default.contentsOfDirectory(atPath: directory.path)) ?? []
    return names.filter { $0.hasSuffix(suffix) }.sorted().map { "\(relativeDirectory)/\($0)" }
}

/// The frames of the TypeScript client's recorded fixtures and the
/// integration guide's handshake.
let recordedFrames: [RecordedFrame] =
    (files(in: "appwire-client/typescript/fixtures", suffix: ".jsonl")
        + ["docs/examples/integrations/handshake.jsonl"]).flatMap(frames(inJSONLines:))

/// The recorded thread snapshots under appwire/testdata.
let recordedThreads: [String] = files(in: "appwire/testdata", suffix: "-thread.json")

@Suite struct RecordedFrameTests {
    @Test func fixturesArePresent() {
        #expect(recordedFrames.count > 30)
        #expect(recordedThreads.count >= 3)
    }

    /// Each frame's params or result decodes with the catalog's generated type
    /// for its method or notification, and every member the frame carries
    /// survives the trip, so a field the generated type names wrongly fails
    /// here instead of decoding silently as zero. A frame naming a method the
    /// catalog does not declare fails here by name.
    @Test(arguments: recordedFrames)
    func frameDecodesWithItsCatalogType(_ recorded: RecordedFrame) throws {
        let frame = recorded.frame
        guard case .object = frame else {
            Issue.record("\(recorded.testDescription) is not a JSON object")
            return
        }
        if let hydrate = frame["hydrate"] {
            // The TypeScript reducer fixtures open with a thread/read result.
            let decoded = try #require(
                try decodeResponseResult(method: WireMethod.threadRead.name, json: try encodeWire(hydrate)))
            #expect(membersLost(recorded: hydrate, swift: decoded) == [])
            return
        }
        let method = try #require(frame["method"]?.stringValue, "\(recorded.testDescription) has no method")
        let params = frame["params"] ?? .object([:])
        let decoded: JSONValue
        if frame["id"] != nil {
            decoded = try #require(
                try decodeRequestParams(method: method, json: try encodeWire(params)),
                "request method \(method) is not in the catalog")
        } else {
            decoded = try #require(
                try decodeNotificationParams(method: method, json: try encodeWire(params)),
                "notification \(method) is not in the catalog")
        }
        #expect(membersLost(recorded: params, swift: decoded) == [])
    }

    /// Each snapshot decodes as the generated Thread type and every member it
    /// carries survives the trip, so a snapshot holding a member Go's Thread
    /// does not have fails here.
    @Test(arguments: recordedThreads)
    func threadSnapshotDecodes(_ relativePath: String) throws {
        let data = try Data(contentsOf: repositoryRoot().appendingPathComponent(relativePath))
        let decoded = try decodeThreadSnapshot(json: data)
        let lost = membersLost(recorded: try decodeWire(JSONValue.self, from: data), swift: decoded)
        #expect(lost == [])
    }

    @Test func initializeResultDecodes() throws {
        let data = try Data(
            contentsOf: repositoryRoot().appendingPathComponent("docs/examples/integrations/initialize-result.json"))
        let decoded = try #require(try decodeResponseResult(method: WireMethod.initialize.name, json: data))
        #expect(membersLost(recorded: try decodeWire(JSONValue.self, from: data), swift: decoded) == [])
        let result = try decodeWire(InitializeResponse.self, from: data)
        #expect(result.protocolVersion == WireProtocol.version)
    }
}

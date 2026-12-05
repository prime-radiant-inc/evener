import AppWireTypes
import Foundation
import Testing

/// One Go-encoded value from the corpus internal/appwireswift writes.
struct ConformanceCase: Decodable, Sendable, CustomTestStringConvertible {
    var type: String
    var variant: String
    var arm: String?
    var json: JSONValue

    var testDescription: String { "\(type) \(variant)" }

    var data: Data {
        get throws { try encodeWire(json) }
    }
}

private struct Corpus: Decodable {
    var cases: [ConformanceCase]
}

let conformanceCases: [ConformanceCase] = {
    guard let url = Bundle.module.url(forResource: "conformance", withExtension: "json", subdirectory: "Fixtures"),
        let data = try? Data(contentsOf: url),
        let corpus = try? JSONDecoder().decode(Corpus.self, from: data)
    else {
        return []
    }
    return corpus.cases
}()

/// The Go zero value's JSON for each generated struct.
let goZeroJSON: [String: JSONValue] = {
    var zeros: [String: JSONValue] = [:]
    for testCase in conformanceCases where testCase.variant == "zero" {
        zeros[testCase.type] = testCase.json
    }
    return zeros
}()

/// The corpus's full values of generated structs.
let fullStructCases: [ConformanceCase] = conformanceCases.filter { $0.variant == "full" }

@Suite struct ConformanceTests {
    @Test func sparseQueueSelectionsKeepEachEntryAtItsWireIndex() throws {
        let fixture = try #require(conformanceCases.first { $0.type == "QueueState" && $0.variant == "queue with sparse selections" })
        let queue = try decodeWire(QueueState.self, from: fixture.data)
        #expect(queue.ids == ["plain", "skill", "command"])
        #expect(queue.skillNames == [[], ["review"], []])
        #expect(queue.commandNames == [[], [], ["pkg:check"]])
        #expect(queue.mentions == [[], [InputMention(kind: "skill", name: "review", offset: 2)], []])
    }

    @Test func corpusIsPresent() {
        #expect(conformanceCases.count > 1000)
        #expect(!fullStructCases.isEmpty)
    }

    /// Every Go-encoded value decodes into its generated Swift type and
    /// encodes back to what Go wrote.
    @Test(arguments: conformanceCases)
    func roundTripsGoEncoding(_ testCase: ConformanceCase) throws {
        let result = try #require(
            try conformanceRoundTrip(typeName: testCase.type, json: testCase.data),
            "no Swift type is generated for \(testCase.type)")
        let swiftJSON = try decodeWire(JSONValue.self, from: result.json)
        let difference = jsonDifference(go: testCase.json, swift: swiftJSON)
        #expect(difference == nil, "\(difference ?? "")")
        if let arm = testCase.arm {
            #expect(result.arm == arm)
        }
    }

    /// A missing member decodes as its zero value, so an empty object reads as
    /// the type's zero value and encodes as Go's zero value does.
    @Test(arguments: fullStructCases)
    func emptyObjectDecodesAsZero(_ testCase: ConformanceCase) throws {
        let zero = try #require(goZeroJSON[testCase.type])
        let result = try #require(try conformanceRoundTrip(typeName: testCase.type, json: try encodeWire(JSONValue.object([:]))))
        let difference = jsonDifference(go: zero, swift: try decodeWire(JSONValue.self, from: result.json))
        #expect(difference == nil, "\(difference ?? "")")
    }

    /// A null member decodes as its zero value, as encoding/json leaves the Go
    /// field zero.
    @Test(arguments: fullStructCases)
    func nullMembersDecodeAsZero(_ testCase: ConformanceCase) throws {
        guard case .object(let members) = testCase.json else {
            Issue.record("a full struct value is not an object")
            return
        }
        let nulled = JSONValue.object(members.mapValues { _ in JSONValue.null })
        let zero = try #require(goZeroJSON[testCase.type])
        let result = try #require(try conformanceRoundTrip(typeName: testCase.type, json: try encodeWire(nulled)))
        let difference = jsonDifference(go: zero, swift: try decodeWire(JSONValue.self, from: result.json))
        #expect(difference == nil, "\(difference ?? "")")
    }

    /// A member this client does not know is ignored.
    @Test(arguments: fullStructCases)
    func unknownMembersAreIgnored(_ testCase: ConformanceCase) throws {
        guard case .object(var members) = testCase.json else {
            Issue.record("a full struct value is not an object")
            return
        }
        members["a-member-this-client-has-never-seen"] = ["nested": [1, "two", nil]]
        let result = try #require(try conformanceRoundTrip(typeName: testCase.type, json: try encodeWire(JSONValue.object(members))))
        let difference = jsonDifference(go: testCase.json, swift: try decodeWire(JSONValue.self, from: result.json))
        #expect(difference == nil, "\(difference ?? "")")
    }

    /// A member of the wrong JSON type throws, as encoding/json reports it. In
    /// a full value every top-level number or boolean belongs to a typed
    /// field (untyped JSON fields hold objects there), so replacing one with
    /// a string must fail to decode.
    @Test(arguments: fullStructCases)
    func mistypedMembersThrow(_ testCase: ConformanceCase) throws {
        guard case .object(let members) = testCase.json else {
            Issue.record("a full struct value is not an object")
            return
        }
        for (key, value) in members {
            switch value {
            case .int, .double, .bool:
                var mistyped = members
                mistyped[key] = "a string where Go wants a number or a boolean"
                let json = try encodeWire(JSONValue.object(mistyped))
                #expect(throws: (any Error).self, "\(key)") {
                    _ = try conformanceRoundTrip(typeName: testCase.type, json: json)
                }
            default:
                continue
            }
        }
    }
}

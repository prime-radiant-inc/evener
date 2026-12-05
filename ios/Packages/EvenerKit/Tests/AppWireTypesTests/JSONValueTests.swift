import Foundation
import Testing
@testable import AppWireTypes

@Suite struct JSONValueTests {
    private func decode(_ json: String) throws -> JSONValue {
        try JSONDecoder().decode(JSONValue.self, from: Data(json.utf8))
    }

    @Test func decodesEveryJSONKind() throws {
        let value = try decode(#"{"n":null,"b":true,"i":7,"d":1.5,"s":"x","a":[1,"two"],"o":{"k":false}}"#)
        #expect(value["n"] == .null)
        #expect(value["b"] == .bool(true))
        #expect(value["i"] == .int(7))
        #expect(value["d"] == .double(1.5))
        #expect(value["s"] == .string("x"))
        #expect(value["a"] == .array([.int(1), .string("two")]))
        #expect(value["o"]?["k"] == .bool(false))
        #expect(value["missing"] == nil)
    }

    @Test func keepsBooleansAndNumbersApart() throws {
        #expect(try decode("true") == .bool(true))
        #expect(try decode("1") == .int(1))
        #expect(try decode("0") == .int(0))
    }

    @Test func keepsIntegersBeyondDoublePrecision() throws {
        // 2^53 + 1 cannot be represented as a Double.
        let value = try decode("9007199254740993")
        #expect(value == .int(9_007_199_254_740_993))
        let encoded = try JSONEncoder().encode(value)
        #expect(String(decoding: encoded, as: UTF8.self) == "9007199254740993")
    }

    @Test func roundTripsThroughEncoding() throws {
        let original = try decode(#"{"a":[1,2.25,{"b":null}],"c":"d","e":false}"#)
        let reencoded = try JSONEncoder().encode(original)
        #expect(try JSONDecoder().decode(JSONValue.self, from: reencoded) == original)
    }

    @Test func decodesIntoATypedValue() throws {
        struct Point: Codable, Equatable { var x: Int; var label: String }
        let value = try decode(#"{"x":3,"label":"p","extra":true}"#)
        #expect(try value.decode(Point.self) == Point(x: 3, label: "p"))
    }

    @Test func buildsFromAnEncodableValue() throws {
        struct Point: Codable { var x: Int; var label: String }
        let value = try JSONValue(encoding: Point(x: 3, label: "p"))
        #expect(value == .object(["x": .int(3), "label": .string("p")]))
    }

    @Test func indexesArrays() throws {
        let value = try decode("[10,20]")
        #expect(value[1] == .int(20))
        #expect(value[2] == nil)
        #expect(value["key"] == nil)
    }
}

@Suite struct WireMethodTests {
    struct Ask: Codable, Sendable { var question: String }
    struct Answer: Codable, Sendable { var text: String }

    @Test func carriesItsWireName() {
        let method = WireMethod<Ask, Answer>("example/ask")
        #expect(method.name == "example/ask")
        let notification = WireNotification<Answer>("example/answered")
        #expect(notification.name == "example/answered")
    }

    @Test func emptyParamsEncodeAsAnEmptyObject() throws {
        let encoded = try JSONEncoder().encode(NoParams())
        #expect(String(decoding: encoded, as: UTF8.self) == "{}")
    }
}

import AppWireTypes
import Foundation

/// A corpus value after its trip through Swift: the JSON Swift wrote, and for
/// a union the arm it decoded as.
struct ConformanceResult {
    var json: Data
    var arm: String?
}

struct WireTestFailure: Error, CustomStringConvertible {
    var description: String
}

func decodeWire<T: Decodable>(_ type: T.Type, from json: Data) throws -> T {
    try JSONDecoder().decode(type, from: json)
}

func encodeWire<T: Encodable>(_ value: T) throws -> Data {
    try JSONEncoder().encode(value)
}

func reencode<T: Codable>(_ type: T.Type, from json: Data) throws -> ConformanceResult {
    ConformanceResult(json: try encodeWire(try decodeWire(type, from: json)), arm: nil)
}

/// Decodes `json` as `type` and returns what Swift writes back for it.
func reencodedJSON<T: Codable>(_ type: T.Type, from json: Data) throws -> JSONValue {
    try decodeWire(JSONValue.self, from: try encodeWire(try decodeWire(type, from: json)))
}

/// Decodes params through a method handle, after checking the handle names the
/// method the frame names, and returns them re-encoded.
func decodeParams<Params: Codable & Sendable, Result: Decodable & Sendable>(
    _ method: WireMethod<Params, Result>, named name: String, from json: Data
) throws -> JSONValue {
    guard method.name == name else {
        throw WireTestFailure(description: "handle for \(name) names \(method.name)")
    }
    return try reencodedJSON(Params.self, from: json)
}

func decodeResult<Params: Encodable & Sendable, Result: Codable & Sendable>(
    _ method: WireMethod<Params, Result>, named name: String, from json: Data
) throws -> JSONValue {
    guard method.name == name else {
        throw WireTestFailure(description: "handle for \(name) names \(method.name)")
    }
    return try reencodedJSON(Result.self, from: json)
}

func decodeParams<Params: Codable & Sendable>(
    _ notification: WireNotification<Params>, named name: String, from json: Data
) throws -> JSONValue {
    guard notification.name == name else {
        throw WireTestFailure(description: "handle for \(name) names \(notification.name)")
    }
    return try reencodedJSON(Params.self, from: json)
}

/// The members of a recorded value that a decode and re-encode lost or
/// changed. A member whose value is JSON's or Go's zero may be absent from
/// Swift's output, as omitempty leaves it out; any other member that went
/// missing names a field the generated type does not read.
func membersLost(recorded: JSONValue, swift: JSONValue, path: String = "$") -> [String] {
    switch (recorded, swift) {
    case (.object(let a), .object(let b)):
        return a.keys.sorted().flatMap { key -> [String] in
            guard let other = b[key] else {
                return isZeroJSON(a[key]!) ? [] : ["\(path).\(key) is lost"]
            }
            return membersLost(recorded: a[key]!, swift: other, path: "\(path).\(key)")
        }
    case (.array(let a), .array(let b)) where a.count == b.count:
        return a.indices.flatMap { membersLost(recorded: a[$0], swift: b[$0], path: "\(path)[\($0)]") }
    default:
        if isZeroJSON(recorded) && isZeroJSON(swift) {
            return []
        }
        return jsonDifference(go: recorded, swift: swift, path: path).map { [$0] } ?? []
    }
}

private func isZeroJSON(_ value: JSONValue) -> Bool {
    switch value {
    case .null: return true
    case .bool(let b): return !b
    case .int(let n): return n == 0
    case .double(let n): return n == 0
    case .string(let s): return s.isEmpty
    case .array(let elements): return elements.isEmpty
    case .object(let members): return members.isEmpty
    }
}

/// Describes how Swift's JSON differs from Go's, or returns nil when they
/// agree: the same members, numerically equal numbers, and equal everything
/// else. Go writes a nil slice or map as null where Swift, which has one
/// empty value, writes [] or {}; any Go decoder reads those identically, so a
/// Go null matches an empty Swift array or object and nothing else.
func jsonDifference(go goValue: JSONValue, swift swiftValue: JSONValue, path: String = "$") -> String? {
    switch (goValue, swiftValue) {
    case (.null, .array(let elements)) where elements.isEmpty:
        return nil
    case (.null, .object(let members)) where members.isEmpty:
        return nil
    case (.int(let a), .int(let b)):
        return a == b ? nil : "\(path): Go \(a), Swift \(b)"
    case (.int(let a), .double(let b)), (.double(let b), .int(let a)):
        return Double(a) == b ? nil : "\(path): \(a) and \(b) differ"
    case (.array(let a), .array(let b)):
        guard a.count == b.count else {
            return "\(path): Go has \(a.count) elements, Swift \(b.count)"
        }
        for index in a.indices {
            if let difference = jsonDifference(go: a[index], swift: b[index], path: "\(path)[\(index)]") {
                return difference
            }
        }
        return nil
    case (.object(let a), .object(let b)):
        let goKeys = Set(a.keys)
        let swiftKeys = Set(b.keys)
        guard goKeys == swiftKeys else {
            return "\(path): only Go has \(goKeys.subtracting(swiftKeys).sorted()), only Swift has \(swiftKeys.subtracting(goKeys).sorted())"
        }
        for key in goKeys.sorted() {
            if let difference = jsonDifference(go: a[key]!, swift: b[key]!, path: "\(path).\(key)") {
                return difference
            }
        }
        return nil
    default:
        return goValue == swiftValue ? nil : "\(path): Go \(goValue), Swift \(swiftValue)"
    }
}

/// The repository root, found from this file's own path so tests read the
/// recorded fixtures where they live instead of copies.
func repositoryRoot(filePath: String = #filePath) -> URL {
    var url = URL(fileURLWithPath: filePath)
    while url.path != "/" {
        url.deleteLastPathComponent()
        if FileManager.default.fileExists(atPath: url.appendingPathComponent("go.mod").path),
            FileManager.default.fileExists(atPath: url.appendingPathComponent("appwire").path)
        {
            return url
        }
    }
    fatalError("no repository root above \(filePath)")
}

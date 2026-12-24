import AppWireTypes
import Foundation

// Defensive readers over untyped JSON: tool arguments, tool output, and an
// item's raw producer state. Ported from toolCallText.ts (parseArgs, str,
// parseJSONObject). Every reader degrades to "absent" rather than throwing,
// because none of this JSON has a shape the client controls.

/// The largest integer a JavaScript client reads exactly. The hub sends no
/// navigation count past it, and the client reads any other count past it as
/// unknown or clamps it here.
let maxWireCount = 9_007_199_254_740_991

extension JSONValue {
    /// The members when this is an object.
    var objectMembers: [String: JSONValue]? {
        guard case .object(let members) = self else { return nil }
        return members
    }

    /// The elements when this is an array.
    var arrayElements: [JSONValue]? {
        guard case .array(let elements) = self else { return nil }
        return elements
    }

    /// Any JSON number as a Double.
    var numberValue: Double? {
        switch self {
        case .int(let value): Double(value)
        case .double(let value): value
        default: nil
        }
    }

    /// A JSON number that is a whole value, as an Int.
    var wholeNumberValue: Int? {
        switch self {
        case .int(let value): Int(exactly: value)
        case .double(let value): value.rounded() == value ? Int(exactly: value) : nil
        default: nil
        }
    }
}

/// Parsed JSON object members: absent text, malformed JSON, or a value that
/// is not an object all read as an empty object.
func parseArguments(_ json: String?) -> [String: JSONValue] {
    parseJSONObject(json) ?? [:]
}

/// The members of `text` when the whole of it is a JSON object; nil for any
/// other text.
func parseJSONObject(_ text: String?) -> [String: JSONValue]? {
    guard let text, let data = text.data(using: .utf8),
        let value = try? JSONDecoder().decode(JSONValue.self, from: data)
    else { return nil }
    return value.objectMembers
}

extension Dictionary where Key == String, Value == JSONValue {
    /// The string member named `key`; nil when missing or not a string.
    func string(_ key: String) -> String? {
        self[key]?.stringValue
    }
}

/// The wire presentation budget counts UTF-16 units. Keep a surrogate pair whole at the cut.
func clip(_ text: String, _ max: Int) -> String {
    let units = text.utf16
    guard let end = units.index(units.startIndex, offsetBy: max, limitedBy: units.endIndex),
        end != units.endIndex else { return text }
    var prefix = units[..<end]
    if let last = prefix.last, (0xD800...0xDBFF).contains(last) { prefix = prefix.dropLast() }
    return String(decoding: prefix, as: UTF16.self) + "…"
}

/// Lines in `text`, not counting one trailing empty line after a final
/// newline.
func lineCount(_ text: String) -> Int {
    if text.isEmpty { return 0 }
    var lines = text.components(separatedBy: "\n")
    if lines.last == "" { lines.removeLast() }
    return lines.count
}

extension String {
    /// The text trimmed of whitespace and newlines.
    var trimmed: String { trimmingCharacters(in: .whitespacesAndNewlines) }

    /// Nil when the text is blank.
    var nonBlank: String? { trimmed.isEmpty ? nil : self }

    /// The text as one run of words: a line break, with any whitespace around
    /// it, is one space.
    public var onOneLine: String {
        // Find reads every row's words on each key, and few hold a break.
        guard contains(where: \.isNewline) else { return self }
        return replacing(#/\s*\R\s*/#, with: " ")
    }
}

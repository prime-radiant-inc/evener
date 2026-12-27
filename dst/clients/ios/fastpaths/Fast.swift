import AppWireTypes
import Foundation

/// The fast paths by name: in this module they stand before Foundation's.
public enum Fast {
    public static func decode(_ data: Data) throws -> JSONValue { try JSONDecoder().decode(JSONValue.self, from: data) }
    public static func first(_ expression: NSRegularExpression, _ text: String, _ range: NSRange) -> NSTextCheckingResult? {
        expression.firstMatch(in: text, range: range)
    }
    public static func all(_ expression: NSRegularExpression, _ text: String, _ range: NSRange) -> [NSTextCheckingResult] {
        expression.matches(in: text, range: range)
    }
    public static func replaceMatches(_ expression: NSRegularExpression, _ text: String, _ range: NSRange, _ template: String) -> String {
        expression.stringByReplacingMatches(in: text, range: range, withTemplate: template)
    }
    public static func substring(_ text: NSString, _ range: NSRange) -> String { text.substring(with: range) }
    public static func substring(_ text: NSString, from start: Int) -> String { text.substring(from: start) }
    public static func substring(_ text: NSString, to end: Int) -> String { text.substring(to: end) }
    public static func range(_ text: NSString, _ search: String, _ options: NSString.CompareOptions, _ range: NSRange) -> NSRange {
        text.range(of: search, options: options, range: range)
    }
    public static func replace(_ text: String, _ target: String, _ replacement: String) -> String {
        text.replacingOccurrences(of: target, with: replacement)
    }
    public static func split(_ text: String, _ separator: String) -> [String] { text.components(separatedBy: separator) }
    public static func trim(_ text: String, _ set: CharacterSet) -> String { text.trimmingCharacters(in: set) }
    public static func trim(_ text: Substring, _ set: CharacterSet) -> String { text.trimmingCharacters(in: set) }
    public static func hex(_ byte: UInt8) -> String { String(format: "%02x", byte) }
}

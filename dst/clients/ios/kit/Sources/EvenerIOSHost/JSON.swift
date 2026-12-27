import Foundation

/// A JSON value whose objects keep the order they were built in, so the host
/// writes the same bytes for the same answer.
enum JSON {
    case null
    case bool(Bool)
    case int(Int)
    case double(Double)
    case string(String)
    case array([JSON])
    case object([(String, JSON)])

    subscript(key: String) -> JSON? {
        guard case .object(let members) = self else { return nil }
        return members.first { $0.0 == key }?.1
    }

    var string: String? { if case .string(let value) = self { value } else { nil } }
    var array: [JSON]? { if case .array(let value) = self { value } else { nil } }
    var bool: Bool? { if case .bool(let value) = self { value } else { nil } }
    var isNull: Bool { if case .null = self { true } else { false } }

    var number: Double? {
        switch self {
        case .int(let value): Double(value)
        case .double(let value): value
        default: nil
        }
    }

    var int: Int? { number.flatMap { Int(exactly: $0.rounded()) } }

    static func optional(_ value: String?) -> JSON { value.map(JSON.string) ?? .null }
}

extension JSON: ExpressibleByStringLiteral, ExpressibleByBooleanLiteral, ExpressibleByIntegerLiteral,
    ExpressibleByDictionaryLiteral, ExpressibleByArrayLiteral
{
    init(stringLiteral value: String) { self = .string(value) }
    init(booleanLiteral value: Bool) { self = .bool(value) }
    init(integerLiteral value: Int) { self = .int(value) }
    init(dictionaryLiteral elements: (String, JSON)...) { self = .object(elements) }
    init(arrayLiteral elements: JSON...) { self = .array(elements) }
}

// MARK: Writing

extension JSON {
    func write(to out: inout [UInt8]) {
        switch self {
        case .null: out.append(contentsOf: "null".utf8)
        case .bool(let value): out.append(contentsOf: (value ? "true" : "false").utf8)
        case .int(let value): out.append(contentsOf: String(value).utf8)
        case .double(let value): out.append(contentsOf: String(value).utf8)
        case .string(let value): Self.write(value, to: &out)
        case .array(let values):
            out.append(UInt8(ascii: "["))
            for (index, value) in values.enumerated() {
                if index > 0 { out.append(UInt8(ascii: ",")) }
                value.write(to: &out)
            }
            out.append(UInt8(ascii: "]"))
        case .object(let members):
            out.append(UInt8(ascii: "{"))
            for (index, member) in members.enumerated() {
                if index > 0 { out.append(UInt8(ascii: ",")) }
                Self.write(member.0, to: &out)
                out.append(UInt8(ascii: ":"))
                member.1.write(to: &out)
            }
            out.append(UInt8(ascii: "}"))
        }
    }

    private static func write(_ text: String, to out: inout [UInt8]) {
        let hex = Array("0123456789abcdef".utf8)
        out.append(UInt8(ascii: "\""))
        for byte in text.utf8 {
            switch byte {
            case UInt8(ascii: "\""): out.append(contentsOf: [0x5c, 0x22])
            case 0x5c: out.append(contentsOf: [0x5c, 0x5c])
            case 0x0a: out.append(contentsOf: [0x5c, 0x6e])
            case 0x0d: out.append(contentsOf: [0x5c, 0x72])
            case 0x09: out.append(contentsOf: [0x5c, 0x74])
            case 0..<0x20: out.append(contentsOf: [0x5c, 0x75, 0x30, 0x30, hex[Int(byte >> 4)], hex[Int(byte & 15)]])
            default: out.append(byte)
            }
        }
        out.append(UInt8(ascii: "\""))
    }
}

// MARK: Reading

struct JSONReadError: Error {}

extension JSON {
    init(reading bytes: UnsafeBufferPointer<UInt8>) throws {
        var reader = Reader(bytes: bytes)
        self = try reader.value()
        reader.space()
        guard reader.at == bytes.count else { throw JSONReadError() }
    }

    private struct Reader {
        let bytes: UnsafeBufferPointer<UInt8>
        var at = 0

        mutating func space() {
            while at < bytes.count, bytes[at] == 0x20 || bytes[at] == 0x0a || bytes[at] == 0x0d || bytes[at] == 0x09 {
                at += 1
            }
        }

        mutating func next() throws -> UInt8 {
            guard at < bytes.count else { throw JSONReadError() }
            defer { at += 1 }
            return bytes[at]
        }

        mutating func expect(_ literal: StaticString, _ value: JSON) throws -> JSON {
            for offset in 0..<literal.utf8CodeUnitCount where try next() != literal.utf8Start[offset] {
                throw JSONReadError()
            }
            return value
        }

        mutating func value() throws -> JSON {
            space()
            guard at < bytes.count else { throw JSONReadError() }
            switch bytes[at] {
            case UInt8(ascii: "{"):
                at += 1
                var members: [(String, JSON)] = []
                space()
                if at < bytes.count, bytes[at] == UInt8(ascii: "}") { at += 1; return .object([]) }
                while true {
                    space()
                    let key = try text()
                    space()
                    guard try next() == UInt8(ascii: ":") else { throw JSONReadError() }
                    members.append((key, try value()))
                    space()
                    switch try next() {
                    case UInt8(ascii: ","): continue
                    case UInt8(ascii: "}"): return .object(members)
                    default: throw JSONReadError()
                    }
                }
            case UInt8(ascii: "["):
                at += 1
                var values: [JSON] = []
                space()
                if at < bytes.count, bytes[at] == UInt8(ascii: "]") { at += 1; return .array([]) }
                while true {
                    values.append(try value())
                    space()
                    switch try next() {
                    case UInt8(ascii: ","): continue
                    case UInt8(ascii: "]"): return .array(values)
                    default: throw JSONReadError()
                    }
                }
            case UInt8(ascii: "\""): return .string(try text())
            case UInt8(ascii: "t"): return try expect("true", .bool(true))
            case UInt8(ascii: "f"): return try expect("false", .bool(false))
            case UInt8(ascii: "n"): return try expect("null", .null)
            default: return try number()
            }
        }

        mutating func number() throws -> JSON {
            let start = at
            while at < bytes.count, "+-.eE0123456789".utf8.contains(bytes[at]) { at += 1 }
            let text = String(decoding: UnsafeBufferPointer(rebasing: bytes[start..<at]), as: UTF8.self)
            if let value = Int(text) { return .int(value) }
            guard let value = Double(text) else { throw JSONReadError() }
            return .double(value)
        }

        mutating func text() throws -> String {
            guard try next() == UInt8(ascii: "\"") else { throw JSONReadError() }
            var out: [UInt8] = []
            while true {
                let start = at
                while at < bytes.count, bytes[at] != UInt8(ascii: "\""), bytes[at] != 0x5c { at += 1 }
                let run = UnsafeBufferPointer(rebasing: bytes[start..<at])
                switch try next() {
                case UInt8(ascii: "\""):
                    if out.isEmpty { return String(decoding: run, as: UTF8.self) }
                    out.append(contentsOf: run)
                    return String(decoding: out, as: UTF8.self)
                default:
                    out.append(contentsOf: run)
                    switch try next() {
                    case UInt8(ascii: "n"): out.append(0x0a)
                    case UInt8(ascii: "t"): out.append(0x09)
                    case UInt8(ascii: "r"): out.append(0x0d)
                    case UInt8(ascii: "b"): out.append(0x08)
                    case UInt8(ascii: "f"): out.append(0x0c)
                    case UInt8(ascii: "u"):
                        var scalar = try unit()
                        if (0xd800..<0xdc00).contains(scalar), at + 1 < bytes.count,
                           bytes[at] == 0x5c, bytes[at + 1] == UInt8(ascii: "u") {
                            at += 2
                            scalar = 0x10000 + ((scalar - 0xd800) << 10) + (try unit() &- 0xdc00) & 0x3ff
                        }
                        out.append(contentsOf: String(Unicode.Scalar(scalar) ?? "\u{fffd}").utf8)
                    case let other: out.append(other)
                    }
                }
            }
        }

        mutating func unit() throws -> UInt32 {
            var value: UInt32 = 0
            for _ in 0..<4 {
                guard let digit = Character(Unicode.Scalar(try next())).hexDigitValue else { throw JSONReadError() }
                value = value << 4 | UInt32(digit)
            }
            return value
        }
    }
}

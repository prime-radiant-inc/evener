import Foundation

/// One incoming AppWire frame, split into the top-level members the runtime
/// routes on, each kept as a range of the frame's own bytes.
///
/// Splitting walks the frame once without building a JSON tree, so a typed
/// result or params value is decoded exactly once, straight from its bytes.
/// Nested values are only checked for balanced structure here; the typed
/// decode that follows is what validates them.
struct WireFrame: Sendable {
    enum Member: CaseIterable, Sendable {
        case id, method, params, result, error
    }

    /// The frame's bytes, always indexed from zero.
    let bytes: Data
    private var ranges: [Member: Range<Int>] = [:]

    /// Splits `bytes`, or returns nil unless they hold exactly one JSON object.
    init?(_ bytes: Data) {
        self.bytes = bytes.startIndex == 0 ? bytes : Data(bytes)
        var found: [Member: Range<Int>] = [:]
        let parsed = self.bytes.withUnsafeBytes { buffer -> Bool in
            var scanner = Scanner(buffer: buffer)
            return scanner.scanTopLevelObject { name, value in
                if let member = Self.member(named: name) { found[member] = value }
            }
        }
        guard parsed else { return nil }
        ranges = found
    }

    /// The raw bytes of `member`, when the frame has it.
    func raw(_ member: Member) -> Data? {
        ranges[member].map { bytes[$0] }
    }

    /// Whether the frame has `member` with a value other than `null`.
    func hasValue(_ member: Member) -> Bool {
        guard let range = ranges[member] else { return false }
        return bytes[range] != Self.null
    }

    /// The request id, when it is a JSON integer. The client only ever sends
    /// integer ids, so any other id cannot answer one of its requests.
    var integerID: Int? {
        guard let range = ranges[.id], !range.isEmpty else { return nil }
        let digits = bytes[range]
        guard digits.allSatisfy({ $0 == UInt8(ascii: "-") || (0x30...0x39).contains($0) }) else { return nil }
        return Int(String(decoding: digits, as: UTF8.self))
    }

    var method: String? {
        guard let range = ranges[.method] else { return nil }
        return try? JSONDecoder().decode(String.self, from: bytes[range])
    }

    /// Decodes `member` as `type` from the frame's bytes. An absent or null
    /// member decodes as an empty object, the way the reference client reads
    /// a missing `result` or `params`.
    func decode<T: Decodable>(_ type: T.Type, from member: Member) throws -> T {
        let source = hasValue(member) ? raw(member)! : Self.emptyObject
        return try JSONDecoder().decode(type, from: source)
    }

    private static let null = Data("null".utf8)
    private static let emptyObject = Data("{}".utf8)

    private static func member(named name: String) -> Member? {
        switch name {
        case "id": .id
        case "method": .method
        case "params": .params
        case "result": .result
        case "error": .error
        default: nil
        }
    }
}

/// A single forward pass over a JSON text that records the top-level object's
/// member values as byte ranges and skips everything below them.
private struct Scanner {
    let buffer: UnsafeRawBufferPointer
    var index = 0

    init(buffer: UnsafeRawBufferPointer) {
        self.buffer = buffer
    }

    private static let quote = UInt8(ascii: "\"")
    private static let backslash = UInt8(ascii: "\\")

    mutating func scanTopLevelObject(_ visit: (String, Range<Int>) -> Void) -> Bool {
        skipWhitespace()
        guard consume(UInt8(ascii: "{")) else { return false }
        skipWhitespace()
        if !consume(UInt8(ascii: "}")) {
            while true {
                skipWhitespace()
                guard let nameRange = scanString(), let name = decodeName(nameRange) else { return false }
                skipWhitespace()
                guard consume(UInt8(ascii: ":")) else { return false }
                skipWhitespace()
                let start = index
                guard skipValue(depth: 0) else { return false }
                visit(name, start..<index)
                skipWhitespace()
                if consume(UInt8(ascii: ",")) { continue }
                guard consume(UInt8(ascii: "}")) else { return false }
                break
            }
        }
        skipWhitespace()
        return index == buffer.count
    }

    /// Member names are almost always plain ASCII; only a name carrying an
    /// escape goes through a real string decode.
    private func decodeName(_ range: Range<Int>) -> String? {
        let inner = UnsafeRawBufferPointer(rebasing: buffer[(range.lowerBound + 1)..<(range.upperBound - 1)])
        if !inner.contains(Self.backslash) {
            return String(decoding: inner, as: UTF8.self)
        }
        return try? JSONDecoder().decode(String.self, from: Data(buffer[range]))
    }

    private mutating func skipValue(depth: Int) -> Bool {
        // Nesting this deep is not a frame the hub sends; refusing it keeps the
        // recursion bounded.
        guard depth < 512, index < buffer.count else { return false }
        switch buffer[index] {
        case Self.quote:
            return scanString() != nil
        case UInt8(ascii: "{"):
            index += 1
            skipWhitespace()
            if consume(UInt8(ascii: "}")) { return true }
            while true {
                skipWhitespace()
                guard scanString() != nil else { return false }
                skipWhitespace()
                guard consume(UInt8(ascii: ":")) else { return false }
                skipWhitespace()
                guard skipValue(depth: depth + 1) else { return false }
                skipWhitespace()
                if consume(UInt8(ascii: ",")) { continue }
                return consume(UInt8(ascii: "}"))
            }
        case UInt8(ascii: "["):
            index += 1
            skipWhitespace()
            if consume(UInt8(ascii: "]")) { return true }
            while true {
                skipWhitespace()
                guard skipValue(depth: depth + 1) else { return false }
                skipWhitespace()
                if consume(UInt8(ascii: ",")) { continue }
                return consume(UInt8(ascii: "]"))
            }
        case UInt8(ascii: "t"):
            return consumeLiteral("true")
        case UInt8(ascii: "f"):
            return consumeLiteral("false")
        case UInt8(ascii: "n"):
            return consumeLiteral("null")
        default:
            let start = index
            while index < buffer.count, Self.isNumberByte(buffer[index]) { index += 1 }
            return index > start
        }
    }

    /// Scans a string starting at its opening quote and returns its range,
    /// quotes included.
    private mutating func scanString() -> Range<Int>? {
        guard index < buffer.count, buffer[index] == Self.quote else { return nil }
        let start = index
        index += 1
        while index < buffer.count {
            switch buffer[index] {
            case Self.quote:
                index += 1
                return start..<index
            case Self.backslash:
                index += 2
            default:
                index += 1
            }
        }
        return nil
    }

    private mutating func consumeLiteral(_ literal: StaticString) -> Bool {
        let count = literal.utf8CodeUnitCount
        guard index + count <= buffer.count else { return false }
        for offset in 0..<count where buffer[index + offset] != literal.utf8Start[offset] {
            return false
        }
        index += count
        return true
    }

    private mutating func consume(_ byte: UInt8) -> Bool {
        guard index < buffer.count, buffer[index] == byte else { return false }
        index += 1
        return true
    }

    private mutating func skipWhitespace() {
        while index < buffer.count {
            switch buffer[index] {
            case UInt8(ascii: " "), UInt8(ascii: "\n"), UInt8(ascii: "\r"), UInt8(ascii: "\t"): index += 1
            default: return
            }
        }
    }

    private static func isNumberByte(_ byte: UInt8) -> Bool {
        switch byte {
        case UInt8(ascii: "0")...UInt8(ascii: "9"), UInt8(ascii: "-"), UInt8(ascii: "+"), UInt8(ascii: "."),
            UInt8(ascii: "e"), UInt8(ascii: "E"):
            true
        default:
            false
        }
    }
}

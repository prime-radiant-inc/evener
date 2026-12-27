import AppWireTypes
import Foundation

// Corelibs Foundation answers the calls below through UTF-16 bridges and
// generic coders that cost far more than on an iPhone, and the transcript asks
// them the same questions after every frame. These give the same answers:
// each is a pure function of its arguments, computed the short way or
// remembered.

/// Answers remembered by question. It forgets all of them when it is full.
private struct Remembered<Question: Hashable, Answer> {
    private var answers: [Question: Answer] = [:]
    private var weight = 0
    private let limit: Int

    init(limit: Int) { self.limit = limit }

    mutating func answer(_ question: Question, weighing cost: Int, _ compute: () throws -> Answer) rethrows -> Answer {
        if let known = answers[question] { return known }
        let answer = try compute()
        if weight + cost > limit {
            answers.removeAll(keepingCapacity: true)
            weight = 0
        }
        answers[question] = answer
        weight += cost
        return answer
    }
}

/// Bytes hashed whole: `Data` hashes only its first ones, which one tool's
/// arguments share.
private struct Bytes: Hashable {
    let data: Data

    func hash(into hasher: inout Hasher) { data.withUnsafeBytes { hasher.combine(bytes: $0) } }
}

/// Text told apart by its bytes: `String` calls canonical equivalents equal,
/// whose matches stand elsewhere.
private struct Exact: Hashable {
    let text: String

    static func == (one: Exact, other: Exact) -> Bool {
        var one = one.text, other = other.text
        return one.withUTF8 { one in
            other.withUTF8 { other in one.count == other.count && (one.isEmpty || memcmp(one.baseAddress!, other.baseAddress!, one.count) == 0) }
        }
    }

    func hash(into hasher: inout Hasher) {
        var text = text
        text.withUTF8 { hasher.combine(bytes: UnsafeRawBufferPointer($0)) }
    }
}

private struct Search: Hashable {
    let expression: ObjectIdentifier
    let text: Exact
    let range: NSRange

    init(_ expression: NSRegularExpression, _ text: String, _ range: NSRange) {
        self.expression = ObjectIdentifier(expression)
        self.text = Exact(text: text)
        self.range = range
    }
}

private struct Replacement: Hashable {
    let search: Search
    let template: Exact
}

private struct Split: Hashable {
    let text: Exact
    let separator: Exact
}

// The app runs on the host's one thread. An expression stays with its answers,
// so that its identity names nothing else.
nonisolated(unsafe) private var trees = Remembered<Bytes, JSONValue>(limit: 8 << 20)
nonisolated(unsafe) private var firsts = Remembered<Search, (NSRegularExpression, NSTextCheckingResult?)>(limit: 8 << 20)
nonisolated(unsafe) private var replacements = Remembered<Replacement, (NSRegularExpression, String)>(limit: 8 << 20)
nonisolated(unsafe) private var parts = Remembered<Split, [String]>(limit: 1 << 20)
nonisolated(unsafe) private var alls = Remembered<Search, (NSRegularExpression, [NSTextCheckingResult])>(limit: 8 << 20)

extension JSONDecoder {
    func decode(_ type: JSONValue.Type, from data: Data) throws -> JSONValue {
        try trees.answer(Bytes(data: data), weighing: data.count + 256) {
            func plain<T: Decodable>(_ type: T.Type) throws -> T { try decode(type, from: data) }
            return try plain(type)
        }
    }
}

extension NSRegularExpression {
    func firstMatch(in text: String, range: NSRange) -> NSTextCheckingResult? {
        firsts.answer(Search(self, text, range), weighing: text.utf8.count + 256) {
            (self, firstMatch(in: text, options: [], range: range))
        }.1
    }

    func matches(in text: String, range: NSRange) -> [NSTextCheckingResult] {
        alls.answer(Search(self, text, range), weighing: text.utf8.count + 256) {
            (self, matches(in: text, options: [], range: range))
        }.1
    }

    func stringByReplacingMatches(in text: String, range: NSRange, withTemplate template: String) -> String {
        replacements.answer(
            Replacement(search: Search(self, text, range), template: Exact(text: template)), weighing: text.utf8.count + 256
        ) {
            (self, stringByReplacingMatches(in: text, options: [], range: range, withTemplate: template))
        }.1
    }
}

extension NSString {
    func substring(with range: NSRange) -> String {
        let text = self as String
        let units = text.utf16
        guard range.location >= 0, range.length >= 0,
              let start = units.index(units.startIndex, offsetBy: range.location, limitedBy: units.endIndex),
              let end = units.index(start, offsetBy: range.length, limitedBy: units.endIndex),
              let from = start.samePosition(in: text.unicodeScalars), let to = end.samePosition(in: text.unicodeScalars)
        else { return foundationSubstring(range) }
        return String(text.unicodeScalars[from..<to])
    }

    func substring(from start: Int) -> String { substring(with: NSRange(location: start, length: length - start)) }

    func substring(to end: Int) -> String { substring(with: NSRange(location: 0, length: end)) }

    /// Out of bounds, or between the halves of a surrogate pair.
    private func foundationSubstring(_ range: NSRange) -> String {
        var units = [unichar](repeating: 0, count: range.length)
        getCharacters(&units, range: range)
        return String(decoding: units, as: UTF16.self)
    }

    /// Foundation's, with the search for newlines made on the bytes. No other
    /// character is equal to a newline, and nothing in the text combines with
    /// one when an ASCII character or the end follows it.
    func range(of search: String, options: CompareOptions = [], range: NSRange) -> NSRange {
        let wanted = search.utf8.count
        guard options == .backwards, range.location == 0, wanted > 0, search.utf8.allSatisfy({ $0 == 10 }) else {
            return foundationRange(search, options, range)
        }
        var text = self as String
        let units = text.utf16
        guard let bound = units.index(units.startIndex, offsetBy: range.length, limitedBy: units.endIndex),
              bound.samePosition(in: text.unicodeScalars) != nil else { return foundationRange(search, options, range) }
        let limit = text.utf8.distance(from: text.startIndex, to: bound)
        let found: Int? = text.withUTF8 { bytes in
            guard limit >= wanted, !bytes.contains(13) else { return limit < wanted ? -1 : nil }
            var last = limit, run = 0
            while last > 0 {
                last -= 1
                run = bytes[last] == 10 ? run + 1 : 0
                if run == wanted {
                    let after = last + wanted
                    return after == bytes.count || bytes[after] < 0x80 ? last : nil
                }
            }
            return -1
        }
        guard let found else { return foundationRange(search, options, range) }
        guard found >= 0 else { return NSRange(location: NSNotFound, length: 0) }
        let place = text.utf8.index(text.startIndex, offsetBy: found)
        return NSRange(location: text.utf16.distance(from: text.startIndex, to: place), length: wanted)
    }

    private func foundationRange(_ search: String, _ options: CompareOptions, _ range: NSRange) -> NSRange {
        self.range(of: search, options: options, range: range, locale: nil)
    }
}

extension String {
    /// Foundation's, but a text without the target's first byte is the answer
    /// itself. No other character is equal to these.
    func replacingOccurrences(of target: String, with replacement: String) -> String {
        if let first = target.utf8.first, first == 13 || first == 10 || first == 38 {
            var text = self
            if !text.withUTF8({ $0.contains(first) }) { return self }
        }
        return replacingOccurrences(of: target, with: replacement, options: [], range: nil)
    }

    func components(separatedBy separator: String) -> [String] {
        guard utf8.count <= 1024 else { return Substring(self).components(separatedBy: separator) }
        return parts.answer(Split(text: Exact(text: self), separator: Exact(text: separator)), weighing: utf8.count + 256) {
            Substring(self).components(separatedBy: separator)
        }
    }
}

extension StringProtocol {
    /// Foundation's, for the sets of single UTF-16 units the app trims.
    func trimmingCharacters(in set: CharacterSet) -> String {
        let scalars = unicodeScalars
        var start = scalars.startIndex, end = scalars.endIndex
        while start < end, set.contains(scalars[start]) { scalars.formIndex(after: &start) }
        while start < end {
            let last = scalars.index(before: end)
            guard set.contains(scalars[last]) else { break }
            end = last
        }
        return String(self[start..<end])
    }
}

extension String {
    init(format: String, _ byte: UInt8) {
        guard format == "%02x" else {
            self.init(format: format, arguments: [byte])
            return
        }
        let digits = Array("0123456789abcdef".utf8)
        self.init(decoding: [digits[Int(byte >> 4)], digits[Int(byte & 15)]], as: UTF8.self)
    }
}

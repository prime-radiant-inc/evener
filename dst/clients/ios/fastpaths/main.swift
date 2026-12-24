import AppWireTypes
import Fast
import Foundation

struct Random: RandomNumberGenerator {
    var state: UInt64

    mutating func next() -> UInt64 {
        state &+= 0x9e37_79b9_7f4a_7c15
        var word = state
        word = (word ^ (word >> 30)) &* 0xbf58_476d_1ce4_e5b9
        word = (word ^ (word >> 27)) &* 0x94d0_49bb_1331_11eb
        return word ^ (word >> 31)
    }
}

var random = Random(state: 7)

// Newlines beside what combines with them, spaces of every kind, equal
// characters spelled in different ways, surrogate pairs and the texts the
// patterns look for.
let pieces = [
    "\n", "\n", "\n\n", " ", "  ", "\t", "\r\n", "\r", "a", "b", "xyz", "[exit 0 · 3ms]", "[", "]", " · ", "·", "\u{387}",
    "é", "e\u{301}", "\u{301}", "\u{200d}", "👩‍👩‍👧", "😀", "\u{a0}", "\u{2028}", "\u{85}", "\u{feff}", "&lt;", "&gt;", "&amp;",
    "&quot;", "&", "&apos;", "<system-reminder>q</system-reminder>", "\0", "\u{b}", "\u{c}", "\u{1f1e9}\u{1f1ea}", "ﬁ", "K",
    "한", "\u{1100}\u{1161}",
]
let values = ["1", "-0", "1.0", "1e400", "1.5e3", "18446744073709551615", "true", "null", "\"\"", "\"a\\u0301\"", "\"\\ud83d\\ude00\"", "\"\\ud83d\"", "[]", "{}", "01", "tru"]
let expressions = [
    #"\s+$"#, #"\[([^\[\]]*)\]"#, #"\n+$"#, #"<system-reminder>[\s\S]*?</system-reminder>\s*$"#, #"^exit (-?\d+)$"#, #"&(?:apos|#39);"#,
].map { try! NSRegularExpression(pattern: $0) }
let sets: [CharacterSet] = [.whitespacesAndNewlines, .whitespaces, .newlines]

func text() -> String {
    (0..<Int.random(in: 0...14, using: &random)).map { _ in pieces.randomElement(using: &random)! }.joined()
}

func json(_ depth: Int = 0) -> String {
    switch Int.random(in: 0..<(depth < 3 ? 6 : 4), using: &random) {
    case 4: "[" + (0..<Int.random(in: 0...3, using: &random)).map { _ in json(depth + 1) }.joined(separator: ",") + "]"
    case 5: "{" + (0..<Int.random(in: 0...3, using: &random)).map { "\"k\($0 % 2)\": " + json(depth + 1) }.joined(separator: ", ") + "}"
    default: values.randomElement(using: &random)!
    }
}

var checks = 0
var differences = 0

func check<T: Equatable>(_ what: String, _ fast: T, _ foundation: T, _ question: @autoclosure () -> Any) {
    checks += 1
    guard fast != foundation else { return }
    differences += 1
    if differences <= 20 { print("\(what) of \(question()): \(fast), Foundation \(foundation)") }
}

func ranges(_ match: NSTextCheckingResult) -> [NSRange] { (0..<match.numberOfRanges).map { match.range(at: $0) } }

for _ in 0..<20000 {
    let text = text(), long = text as NSString, whole = NSRange(location: 0, length: long.length)
    for expression in expressions {
        // The first question is computed, the second remembered.
        for _ in 0..<2 {
            check("first match", Fast.first(expression, text, whole).map(ranges), expression.firstMatch(in: text, range: whole).map(ranges), text)
            check("matches", Fast.all(expression, text, whole).map(ranges), expression.matches(in: text, range: whole).map(ranges), text)
            check("replaced matches", Array(Fast.replaceMatches(expression, text, whole, "'").utf8),
                  Array(expression.stringByReplacingMatches(in: text, range: whole, withTemplate: "'").utf8), text)
        }
    }
    let start = Int.random(in: 0...long.length, using: &random)
    let part = NSRange(location: start, length: Int.random(in: 0...(long.length - start), using: &random))
    check("substring", Array(Fast.substring(long, part).utf8), Array(long.substring(with: part).utf8), (text, part))
    // Foundation's own stop the process between the halves of a pair.
    if start == long.length || !(0xDC00...0xDFFF).contains(long.character(at: start)) {
        check("end", Array(Fast.substring(long, from: start).utf8), Array(long.substring(from: start).utf8), (text, start))
        check("beginning", Array(Fast.substring(long, to: start).utf8), Array(long.substring(to: start).utf8), (text, start))
    }
    for newlines in ["\n", "\n\n"] {
        let before = NSRange(location: 0, length: start)
        check("last newline", Fast.range(long, newlines, .backwards, before), long.range(of: newlines, options: .backwards, range: before), (text, newlines, start))
    }
    for (target, replacement) in [("\r\n", "\n"), ("&lt;", "<"), ("&amp;", "&"), ("\n", "\n> "), ("\n  ", "\n"), ("-", "+")] {
        check("replacement", Array(Fast.replace(text, target, replacement).utf8), Array(text.replacingOccurrences(of: target, with: replacement).utf8), (text, target))
    }
    for separator in [" · ", "\n"] {
        check("parts", Fast.split(text, separator).map { Array($0.utf8) }, text.components(separatedBy: separator).map { Array($0.utf8) }, (text, separator))
    }
    for set in sets {
        check("trimmed", Array(Fast.trim(text, set).utf8), Array(text.trimmingCharacters(in: set).utf8), text)
        check("trimmed part", Array(Fast.trim(text.dropFirst(), set).utf8), Array(text.dropFirst().trimmingCharacters(in: set).utf8), text)
    }
    let bytes = Data(json().utf8)
    for _ in 0..<2 {
        check("JSON", try? Fast.decode(bytes), try? JSONDecoder().decode(JSONValue.self, from: bytes), String(decoding: bytes, as: UTF8.self))
    }
}
for byte in UInt8.min...UInt8.max { check("hex", Fast.hex(byte), String(format: "%02x", byte), byte) }
print("\(checks) checks, \(differences) differences")
exit(differences == 0 ? 0 : 1)

import Foundation

/// The opening words of a thought, as its folded line shows them while it is
/// being written: its first paragraph with its Markdown read away. Nil when it
/// has no words.
public func thoughtOpening(_ source: String) -> String? {
    return thoughtText(source).split(whereSeparator: \.isNewline)
        .lazy.map { $0.trimmingCharacters(in: .whitespaces) }
        .first { !$0.isEmpty }
}

/// The last line of a thought that has words, with its Markdown read away and
/// cut at 120 code points, as the hub's preview of a thought is
/// (`lastMeaningfulThoughtLine` in `internal/apptranscript/outline.go`). Nil
/// when no line has words.
func lastMeaningfulThoughtLine(_ source: String) -> String? {
    for line in source.unicodeScalars.split(separator: "\n").reversed() {
        let words = thoughtText(String(Substring(line))).unicodeScalars
            .split(whereSeparator: \.properties.isWhitespace)
        if words.isEmpty { continue }
        let plain = words.map { String(Substring($0)) }.joined(separator: " ")
        guard plain.unicodeScalars.count > 120 else { return plain }
        var clipped = plain.unicodeScalars.prefix(120)
        if clipped.last == " " { clipped = clipped.dropLast() }
        return String(Substring(clipped)) + "…"
    }
    return nil
}

/// About how many tokens `text` is.
///
/// The hub sends a thought's character count even when its body is omitted;
/// this turns that count, or the text's own length, into an estimate at about
/// four characters a token. It is rounded to one significant figure, and
/// never shows under ten, so it never reads as an exact count; empty text is
/// none.
public func approximateTokenCount(_ text: String) -> Int {
    approximateTokenCount(characters: text.count)
}

/// About how many tokens a text of `characters` characters is, estimated
/// and rounded as `approximateTokenCount(_:)` is.
func approximateTokenCount(characters: Int) -> Int {
    guard characters > 0 else { return 0 }
    let estimate = max(10, Double(characters) / 4)
    let magnitude = pow(10, floor(log10(estimate)))
    return Int((estimate / magnitude).rounded() * magnitude)
}

/// What a thought's line shows: while it is folded or its body is still
/// missing, the hub's preview, else the last line of its text; and its
/// estimated size.
public struct ThoughtLineFacts: Equatable, Sendable {
    public let preview: String?
    public let tokens: Int

    /// `preview` and `characterCount` are the hub's outline metadata for the
    /// thought: its last meaningful line and its full length in characters.
    /// While only an outline is here, they let its folded line show its
    /// preview and size without its body. Without them the line falls back to
    /// the text it has. While the thought `isStreaming` its last line changes
    /// with every delta, so the line holds to the opening words.
    public init(text: String, preview: String?, characterCount: Int?, isStreaming: Bool = false, isOpen: Bool) {
        let ownWords = { isStreaming ? thoughtOpening(text) : lastMeaningfulThoughtLine(text) }
        self.preview = isOpen && text.nonBlank != nil ? nil : (preview.flatMap { $0.nonBlank } ?? ownWords())
        if let characterCount, characterCount > 0 {
            tokens = approximateTokenCount(characters: characterCount)
        } else {
            tokens = approximateTokenCount(text)
        }
    }
}

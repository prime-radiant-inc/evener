import Foundation

/// The opening words of a thought, as its folded line shows them: its first
/// paragraph with its Markdown read away. Nil when it has no words, or when
/// it is open, since its body then shows them.
public func thoughtOpening(_ source: String, isOpen: Bool = false) -> String? {
    guard !isOpen else { return nil }
    return thoughtText(source).split(whereSeparator: \.isNewline)
        .lazy.map { $0.trimmingCharacters(in: .whitespaces) }
        .first { !$0.isEmpty }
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

/// What a thought's line shows: the hub's preview when it is folded, else
/// the text's opening words, and its estimated size.
public struct ThoughtLineFacts: Equatable, Sendable {
    public let preview: String?
    public let tokens: Int

    /// `preview` and `characterCount` are the hub's outline metadata for the
    /// thought: its last meaningful line and its full length in characters.
    /// While only an outline is here, they let its folded line show its
    /// preview and size without its body. Without them the line falls back to
    /// the text it has.
    public init(text: String, preview: String?, characterCount: Int?, isOpen: Bool) {
        let hubPreview = preview.flatMap { $0.nonBlank }
        self.preview = isOpen ? nil : (hubPreview ?? thoughtOpening(text))
        if let characterCount, characterCount > 0 {
            tokens = approximateTokenCount(characters: characterCount)
        } else {
            tokens = approximateTokenCount(text)
        }
    }
}

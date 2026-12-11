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
/// The wire carries no count for a thought, so this is an estimate from the
/// text's length, at about four characters a token. It is rounded to one
/// significant figure, and never shows under ten, so it never reads as an
/// exact count; empty text is none.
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

/// What a thought's line shows: its opening words, when it is folded and
/// they are known, and its estimated size.
public struct ThoughtLineFacts: Equatable, Sendable {
    public let opening: String?
    public let tokens: Int

    /// `recordedLength` is the thought's length in characters while only
    /// an outline of it is here: its text is then just its last line, so
    /// it has no opening words to show and is sized by that length.
    public init(text: String, recordedLength: Int?, isOpen: Bool) {
        if let recordedLength {
            opening = nil
            tokens = approximateTokenCount(characters: recordedLength)
        } else {
            opening = thoughtOpening(text, isOpen: isOpen)
            tokens = approximateTokenCount(text)
        }
    }
}

extension StringProtocol {
    /// The text's lines without their terminators. "\r\n" is a single
    /// Character in Swift, so splitting on "\n" alone would miss it.
    /// A text ending in a terminator yields a final empty line.
    public func splitLines() -> [SubSequence] {
        split(omittingEmptySubsequences: false) { $0 == "\n" || $0 == "\r\n" }
    }

    /// The text's lines as the Markdown parser counts them: a lone carriage
    /// return ends a line too. The passes that run ahead of the parser must
    /// agree with it about where a line starts, or a fence the parser closes
    /// stays open for them.
    func markdownLines() -> [SubSequence] {
        split(omittingEmptySubsequences: false) { $0 == "\n" || $0 == "\r\n" || $0 == "\r" }
    }
}

extension Character {
    var isASCIIDigit: Bool { isASCII && isWholeNumber }
}

/// The part of a long text shown before the person asks for all of it.
///
/// A code block or command output longer than `limit` lines shows its first
/// `preview` lines, so a whole file in a reply does not swallow the
/// conversation around it. `preview` is smaller than `limit` so that asking
/// for the rest always reveals several lines, never one or two.
public struct LineWindow: Sendable, Equatable {
    /// The whole text, or its first `preview` lines without the terminator
    /// of the last.
    public var shown: Substring
    /// How many lines the text has. A final terminator does not start a line.
    public var lineCount: Int
    public var shownLineCount: Int

    public var hiddenLineCount: Int { lineCount - shownLineCount }

    public init(of text: String, limit: Int, preview: Int) {
        var text = text
        var lineCount = 0
        var previewEnd: Int?
        // Bytes, not Characters: this runs for every update of a block that
        // is streaming, however long it has grown.
        text.withUTF8 { bytes in
            let lineFeed = UInt8(ascii: "\n")
            let carriageReturn = UInt8(ascii: "\r")
            var index = 0
            while index < bytes.count {
                lineCount += 1
                var end = index
                while end < bytes.count, bytes[end] != lineFeed, bytes[end] != carriageReturn { end += 1 }
                if lineCount == preview { previewEnd = end }
                guard end < bytes.count else { break }
                let isPair = bytes[end] == carriageReturn && end + 1 < bytes.count && bytes[end + 1] == lineFeed
                index = end + (isPair ? 2 : 1)
            }
        }
        self.lineCount = lineCount
        if lineCount > limit, let previewEnd {
            shown = text[..<text.utf8.index(text.startIndex, offsetBy: previewEnd)]
            shownLineCount = preview
        } else {
            shown = text[...]
            shownLineCount = lineCount
        }
    }
}

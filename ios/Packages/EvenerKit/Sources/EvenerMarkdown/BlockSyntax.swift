// Line-level recognizers for the source passes that run before the real
// parse. They read raw lines without building the parser's tree, so what
// they know about quotes and list items is limited to what one line and a
// little memory can tell.

/// A line's leading run read the way a container prefix is: quote markers,
/// then indentation, then content.
struct LineShape {
    /// Quote markers taken from the front of the line.
    var quoteDepth: Int
    /// Columns of whitespace after the last quote marker, with a tab stop
    /// every four columns. A quote marker takes one following column with it.
    var indent: Int
    /// The line from its first character that is neither.
    var content: Substring

    /// - Parameters:
    ///   - maxQuoteDepth: Stop taking `>` as a marker after this many.
    ///     Inside a fence that sits in two quotes, a third `>` is code.
    ///   - lenientIndent: Take `>` as a marker however far it is indented.
    ///     A quote inside a list item starts past column three; at the
    ///     margin, four columns make the line indented code instead.
    init(_ line: Substring, maxQuoteDepth: Int = .max, lenientIndent: Bool = true) {
        var quoteDepth = 0
        var indent = 0
        var column = 0
        var markerTakesColumn = false
        var index = line.startIndex
        run: while index < line.endIndex {
            switch line[index] {
            case " ":
                column += 1
                if !markerTakesColumn { indent += 1 }
                markerTakesColumn = false
            case "\t":
                let width = 4 - column % 4
                column += width
                indent += markerTakesColumn ? width - 1 : width
                markerTakesColumn = false
            case ">" where quoteDepth < maxQuoteDepth && (indent < 4 || lenientIndent):
                quoteDepth += 1
                column += 1
                indent = 0
                markerTakesColumn = true
            default:
                break run
            }
            index = line.index(after: index)
        }
        self.quoteDepth = quoteDepth
        self.indent = indent
        self.content = line[index...]
    }
}

/// An open fenced code block, as its opening line described it.
struct Fence: Equatable, Sendable {
    var character: Character
    var length: Int
    /// The index of the opener's line.
    var line: Int
    /// Quote markers ahead of the opener.
    var quoteDepth = 0
    /// Columns of indentation ahead of the opener, after its quote markers.
    var indent = 0
    /// The leftmost column the fence's list item can start at: a line left
    /// of it is outside the item.
    var containerColumn = 0
    /// Whether the opener certainly sits outside every quote and list item.
    /// CommonMark's rules for what closes such a fence need nothing but the
    /// line, so they are applied exactly. A fence inside a container is read
    /// by rules of thumb, because the container's column is not tracked.
    var isTopLevel = false

    enum Reading {
        case code
        case closer
        /// The quote or list item holding the fence ended on this line, and
        /// the code with it. The line itself is ordinary text.
        case ended
    }

    func read(_ line: Substring) -> Reading {
        let shape = LineShape(line, maxQuoteDepth: quoteDepth)
        if !isTopLevel {
            // Code cannot continue lazily: a line with fewer quote markers,
            // or one left of the fence's list item, is outside the container.
            if shape.quoteDepth < quoteDepth { return .ended }
            if !shape.content.isEmpty, shape.indent < containerColumn { return .ended }
        }
        // A closer is indented at most three columns past its container.
        guard shape.indent < (isTopLevel ? 4 : indent + 4),
            let run = fenceRun(shape.content), run.character == character, run.length >= length,
            shape.content.dropFirst(run.length).allSatisfy({ $0 == " " || $0 == "\t" })
        else { return .code }
        return .closer
    }

    /// Whether an unterminated final line is a closing fence still being
    /// typed. It is held back, since it is about to stop being code.
    func hidesPending(_ pending: Substring) -> Bool {
        let content: Substring
        if isTopLevel {
            let shape = LineShape(pending, maxQuoteDepth: 0)
            guard shape.indent < 4 else { return false }
            content = shape.content
        } else {
            content = blockContent(pending)
        }
        return !content.isEmpty && content.allSatisfy { $0 == character } && content.count < length
    }
}

/// Tracks fenced code across lines read in order.
///
/// A value type with no hidden state, so a scan can be stopped at any line
/// and resumed later from a copy.
struct FenceScan: Equatable, Sendable {
    private(set) var openFence: Fence?
    /// The first line after the last blank line or fence outside code.
    var blockStart = 0
    /// Whether a list item may be open: a list marker has been read since
    /// the last line that certainly sat outside every list. Inside an item
    /// a fence may be indented four columns or more; at the margin that
    /// much indentation makes the line indented code.
    private var mayBeInList = false
    private var followsBlankLine = true

    mutating func read(_ line: Substring, at index: Int) {
        if let fence = openFence {
            switch fence.read(line) {
            case .code:
                return
            case .closer:
                openFence = nil
                blockStart = index + 1
                followsBlankLine = false
                return
            case .ended:
                openFence = nil
                blockStart = index
            }
        }

        let shape = LineShape(line, lenientIndent: mayBeInList)
        if shape.content.isEmpty {
            blockStart = index + 1
            followsBlankLine = true
            return
        }

        // A fence may share its line with the markers of the items it opens in.
        var content = shape.content
        var column = shape.indent
        var hasListMarker = false
        while let rest = afterListMarker(content) {
            hasListMarker = true
            let afterMarker = rest.drop { $0 == " " || $0 == "\t" }
            column += content.count - afterMarker.count
            content = afterMarker
        }
        if hasListMarker {
            mayBeInList = true
        } else if shape.quoteDepth == 0, shape.indent == 0, followsBlankLine {
            // After a blank line only an indented line continues a list item.
            mayBeInList = false
        }
        followsBlankLine = false

        guard column < 4 || mayBeInList, isFenceOpener(content), let run = fenceRun(content) else { return }
        // Nothing indents a line at the margin, so no list item holds it.
        let isTopLevel = shape.quoteDepth == 0 && !hasListMarker && (column == 0 || !mayBeInList)
        if isTopLevel { mayBeInList = false }
        openFence = Fence(
            character: run.character,
            length: run.length,
            line: index,
            quoteDepth: shape.quoteDepth,
            indent: column,
            // On its marker's line the fence starts at the item's own
            // column. On a later line it sits up to three columns past it.
            containerColumn: hasListMarker ? column : max(0, column - 3),
            isTopLevel: isTopLevel
        )
        blockStart = index + 1
    }

    /// Ends the open fence if `line`, which is not read, lies outside the
    /// quote or list item that holds it. For an unterminated last line,
    /// which says where it sits before it says anything else.
    mutating func leaveFence(endedBy line: Substring, at index: Int) {
        guard let fence = openFence, fence.read(line) == .ended else { return }
        openFence = nil
        blockStart = index
    }

    /// Whether `line`, read next, would open a fence.
    func opensFence(with line: Substring) -> Bool {
        guard openFence == nil else { return false }
        var next = self
        next.read(line, at: 0)
        return next.openFence != nil
    }

    /// Renumbers the scan's lines so that line `count` becomes line zero,
    /// for resuming over a text that starts there.
    mutating func dropLines(_ count: Int) {
        blockStart = max(0, blockStart - count)
        openFence?.line -= count
    }
}

/// A line with its quote markers and indentation removed.
func blockContent(_ line: Substring) -> Substring {
    line.drop { $0 == ">" || $0 == " " || $0 == "\t" }
}

/// The run of three or more backticks or tildes that starts `content`.
func fenceRun(_ content: Substring) -> (character: Character, length: Int)? {
    guard let first = content.first, first == "`" || first == "~" else { return nil }
    let length = content.prefix { $0 == first }.count
    return length >= 3 ? (first, length) : nil
}

/// A backtick fence's info string cannot contain a backtick (CommonMark).
func isFenceOpener(_ content: Substring) -> Bool {
    guard let run = fenceRun(content) else { return false }
    return run.character == "~" || !content.dropFirst(run.length).contains("`")
}

/// The text after a list marker (`-`, `+`, `*`, `1.`, `1)`) when the
/// marker ends the content or is followed by whitespace.
func afterListMarker(_ content: Substring) -> Substring? {
    guard let first = content.first else { return nil }
    var rest: Substring
    if "-+*".contains(first) {
        rest = content.dropFirst()
    } else {
        let digits = content.prefix(while: \.isASCIIDigit)
        guard (1...9).contains(digits.count) else { return nil }
        rest = content.dropFirst(digits.count)
        guard let delimiter = rest.first, delimiter == "." || delimiter == ")" else { return nil }
        rest = rest.dropFirst()
    }
    guard rest.isEmpty || rest.first?.isWhitespace == true else { return nil }
    return rest
}

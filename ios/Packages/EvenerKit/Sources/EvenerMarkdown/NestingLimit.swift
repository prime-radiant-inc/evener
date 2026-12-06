/// What the passes ahead of the parser remember from the lines already read.
/// A value, so a pass can stop at any line and resume later from a copy.
struct SourceScan: Equatable, Sendable {
    var fences = FenceScan()
    /// Emphasis and link delimiters read since the last line that certainly
    /// began a new block. Inline nesting cannot be deeper than this.
    private(set) var inlineDelimiters = 0
    /// Whether `fences` is known to agree with the parser so far. It stops
    /// being known at the first line that may open an HTML block, which can
    /// swallow a fence, and at the first fence inside a quote or list item,
    /// whose end is found by rules of thumb.
    private(set) var fencesAreExact = true

    /// Reads the next line. Returns whether the line is certainly part of a
    /// fenced code block: its opener, its code, or its closer. Such a line
    /// holds no Markdown, so nothing in it counts toward nesting.
    @discardableResult
    mutating func read(_ line: Substring, at index: Int) -> Bool {
        let fenceBefore = fences.openFence
        fences.read(line, at: index)
        if let fence = fenceBefore ?? fences.openFence, fence.isTopLevel, fencesAreExact { return true }

        if fences.openFence != nil { fencesAreExact = false }
        var content = blockContent(line)
        while let rest = afterListMarker(content), !rest.isEmpty { content = blockContent(rest) }
        if content.first == "<" { fencesAreExact = false }

        if NestingLimit.beginsBlock(line) { inlineDelimiters = 0 }
        for byte in line.utf8 where NestingLimit.isInlineDelimiter(byte) {
            inlineDelimiters += 1
        }
        return false
    }

    /// Renumbers the scan's lines so that line `count` becomes line zero.
    mutating func dropLines(_ count: Int) {
        fences.dropLines(count)
    }
}

/// Bounds how deep the parser's tree can go before the source reaches
/// swift-markdown, and reports that bound.
///
/// swift-markdown's converter recurses once per level of the tree, so the
/// depth of the tree is the depth of the stack it needs (`ParserStack`).
/// Two things make a tree deep, and each is bounded here:
///
/// - Containers. A line may open at most `maxDepth` quotes and list items;
///   the first marker past that gets a backslash, which makes it and the
///   rest of the line paragraph text. An escaped marker shows as itself, so
///   nothing visible changes. Beyond what one line opens, a list item nests
///   only on a line indented two columns per item above it, so the deepest
///   line's indentation bounds the rest.
/// - Inline nesting. Emphasis, strikethrough, links, and images each need a
///   delimiter character of their own, so a block holds no more levels than
///   delimiters. Past `maxInlineDelimiters` in one block, further delimiters
///   are escaped and show literally.
///
/// Code inside a fence is left exactly as written while the fence scan is
/// known to be exact. Where it is not, a line that may be code keeps its
/// markers unless it carries more than `maxMarkersInCode` of them.
enum NestingLimit {
    /// The most emphasis and link delimiters one block may hold. The
    /// largest stack `ParserStack` makes fits this many levels.
    static let maxInlineDelimiters = 100_000

    static let maxMarkersInCode = 1_000

    struct Limited {
        var text: String
        /// No part of the tree parsed from `text` is deeper than this.
        var levels: Int
    }

    static func apply(_ text: String, maxDepth: Int, resuming scan: SourceScan = SourceScan()) -> Limited {
        var scan = scan
        var insertions: [String.Index] = []
        var levels = 0
        for (index, line) in text.markdownLines().enumerated() {
            let mayBeCode = scan.fences.openFence != nil
            let delimitersBefore = scan.inlineDelimiters
            if scan.read(line, at: index) { continue }

            let run = LeadingRun(line, markerLimit: mayBeCode ? maxMarkersInCode : maxDepth)
            var escapes = run.excessMarker.map { [$0] } ?? []
            if scan.inlineDelimiters > maxInlineDelimiters {
                // Count again from where the line began, to find the first one past the limit.
                var count = beginsBlock(line) ? 0 : delimitersBefore
                for position in line.utf8.indices where isInlineDelimiter(line.utf8[position]) {
                    count += 1
                    // A marker already escaped must not get a second backslash, which would undo the first.
                    if count > maxInlineDelimiters, position != run.excessMarker { escapes.append(position) }
                }
                escapes.sort()
            }
            insertions += escapes

            // A list is two levels, the list and its item. A quote is one.
            let containers = 2 * (run.listMarkers + run.columns / 2) + run.quoteMarkers
            levels = max(levels, containers + min(scan.inlineDelimiters, maxInlineDelimiters))
        }
        // The document, the leaf block, and the text inside the innermost span.
        levels += 4

        guard !insertions.isEmpty else { return Limited(text: text, levels: levels) }
        var result = ""
        result.reserveCapacity(text.utf8.count + insertions.count)
        var copied = text.startIndex
        for position in insertions {
            result += text[copied..<position]
            result += "\\"
            copied = position
        }
        result += text[copied...]
        return Limited(text: result, levels: levels)
    }

    static func isInlineDelimiter(_ byte: UInt8) -> Bool {
        byte == UInt8(ascii: "*") || byte == UInt8(ascii: "_") || byte == UInt8(ascii: "~") || byte == UInt8(ascii: "[")
    }

    /// Whether a paragraph cannot continue onto this line, whatever came
    /// before it: the line is blank, or opens a heading or a list item that
    /// may interrupt a paragraph. It must never say yes for a line that
    /// could be paragraph text, because the count it resets is what keeps
    /// the parser's stack large enough.
    static func beginsBlock(_ line: Substring) -> Bool {
        let shape = LineShape(line, lenientIndent: false)
        guard let first = shape.content.first else { return true }
        // Indented this far, the line may continue a paragraph lazily.
        guard shape.indent < 4 else { return false }
        let content = shape.content

        if first == "#" {
            let rest = content.drop { $0 == "#" }
            return content.count - rest.count <= 6 && (rest.isEmpty || rest.first == " " || rest.first == "\t")
        }
        // A bullet item with text interrupts a paragraph; so does an ordered
        // item numbered one. Any other number is paragraph text there.
        let afterMarker: Substring
        if "-+*".contains(first) {
            afterMarker = content.dropFirst()
        } else if content.hasPrefix("1.") || content.hasPrefix("1)") {
            afterMarker = content.dropFirst(2)
        } else {
            return false
        }
        guard let space = afterMarker.first, space == " " || space == "\t" else { return false }
        return !afterMarker.allSatisfy { $0 == " " || $0 == "\t" }
    }

    /// A line of three or more `-`, `*`, or `_` and nothing else but spaces.
    /// It opens no list, however many marker-like characters it has.
    private static func isThematicBreak(_ content: Substring) -> Bool {
        guard let first = content.first, "-*_".contains(first) else { return false }
        var count = 0
        for character in content {
            if character == first { count += 1 } else if character != " " && character != "\t" { return false }
        }
        return count >= 3
    }

    /// The quote markers, list markers, and whitespace a line starts with.
    private struct LeadingRun {
        var quoteMarkers = 0
        var listMarkers = 0
        /// Columns of whitespace, counting a tab as four.
        var columns = 0
        /// Where a backslash makes the first marker past the limit plain text.
        var excessMarker: String.Index?

        init(_ line: Substring, markerLimit: Int) {
            let opensNoList = NestingLimit.isThematicBreak(blockContent(line))
            var index = line.startIndex
            while index < line.endIndex {
                let character = line[index]
                // The marker's last character, and where its backslash would go.
                var marker: (end: String.Index, escape: String.Index)?
                if character == " " {
                    columns += 1
                } else if character == "\t" {
                    columns += 4
                } else if character == ">" {
                    quoteMarkers += 1
                    marker = (index, index)
                } else if opensNoList {
                    return
                } else if "-+*".contains(character) {
                    let next = line.index(after: index)
                    guard next == line.endIndex || line[next] == " " || line[next] == "\t" else { return }
                    listMarkers += 1
                    marker = (index, index)
                } else if character.isASCIIDigit {
                    // "12." shows as itself with the backslash before its delimiter.
                    let digits = line[index...].prefix(while: \.isASCIIDigit)
                    let delimiter = digits.endIndex
                    guard digits.count <= 9, delimiter < line.endIndex, line[delimiter] == "." || line[delimiter] == ")"
                    else { return }
                    let next = line.index(after: delimiter)
                    guard next == line.endIndex || line[next] == " " || line[next] == "\t" else { return }
                    listMarkers += 1
                    marker = (delimiter, delimiter)
                } else {
                    return
                }
                if let marker {
                    if quoteMarkers + listMarkers > markerLimit {
                        if character == ">" { quoteMarkers -= 1 } else { listMarkers -= 1 }
                        excessMarker = marker.escape
                        return
                    }
                    index = marker.end
                }
                index = line.index(after: index)
            }
        }
    }
}

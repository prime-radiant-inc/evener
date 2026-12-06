/// Rewrites the tail of a reply that is still streaming so it parses the
/// way it will most likely settle, instead of flashing raw syntax.
///
/// This is a best-effort preview over the last block only, ported in spirit
/// from the web client's `closeOpenMarkdown`. The settled render always
/// parses the true source. It does three things:
///
/// - Holds back a final, unterminated line that is only the start of block
///   syntax: a list or quote marker, a heading's hashes, a fence opener whose
///   info string may still be growing, a run of `-`, `=`, `*`, or `_` that
///   could become a break or a setext underline, a table row with no cell
///   text yet, or a partial closing fence.
/// - Holds back a table's header row (a line starting with `|`) until its
///   delimiter row has enough cells to make it a table.
/// - Closes inline constructs left open in the last paragraph: `**`, `*`,
///   `~~`, code spans, and a link destination. A marker that ends the text
///   is dropped instead, since nothing follows it yet. `_` is never closed,
///   because intraword underscores (snake_case) would misfire constantly.
///
/// Fences are found by a line scan (`FenceScan`), so a fence inside a list
/// item or quote is tracked too.
enum StreamingTail {
    /// - Parameter scan: What a scan of the lines before `source` found,
    ///   when `source` is the end of a longer text.
    static func stabilize(_ source: String, resuming scan: FenceScan = FenceScan()) -> String {
        let lines = source.markdownLines()
        // The final element is the unterminated line, or "" after a newline.
        let pendingIndex = lines.count - 1
        var scan = scan
        for index in 0..<pendingIndex {
            scan.read(lines[index], at: index)
        }
        let pending = lines[pendingIndex]

        scan.leaveFence(endedBy: pending, at: pendingIndex)
        if let fence = scan.openFence {
            // Inside code nothing is syntax except a closing fence still being typed.
            return fence.hidesPending(pending) ? String(source[..<pending.startIndex]) : source
        }

        // lines[keptEnd...] are held back.
        var keptEnd = lines.count
        if !pending.isEmpty, scan.opensFence(with: pending) || isDanglingMarker(pending) {
            keptEnd = pendingIndex
        }
        if let tableHeaderStart = pendingTableHeader(lines, from: scan.blockStart, to: keptEnd) {
            keptEnd = tableHeaderStart
        }
        let cut = keptEnd < lines.count ? lines[keptEnd].startIndex : source.endIndex

        // The kept lines of the last block may hold open inline markers.
        let region = Array(lines[min(scan.blockStart, keptEnd)..<keptEnd])
        let endsUnterminated = keptEnd == lines.count && !pending.isEmpty
        guard let closing = InlineCloser.close(region, lastLineIsUnterminated: endsUnterminated) else {
            return String(source[..<cut])
        }
        return String(source[..<closing.insertAt]) + closing.closers
            + String(source[closing.insertAt..<(closing.dropFrom ?? cut)])
    }

    // MARK: Dangling block markers

    /// An unterminated line holding only the start of block syntax.
    private static func isDanglingMarker(_ line: Substring) -> Bool {
        var content = blockContent(line)
        while content.last?.isWhitespace == true { content.removeLast() }
        guard let first = content.first else { return true }

        // A run of break or underline characters, possibly spaced ("- -").
        if "-=*_".contains(first), content.allSatisfy({ $0 == first || $0 == " " || $0 == "\t" }) { return true }
        // Backticks or tildes that may become a fence.
        if first == "`" || first == "~", content.allSatisfy({ $0 == first }) { return true }
        // A table row with no cell text yet. A lone `|` is not a row, so
        // after a table it would show as a paragraph until the text arrives.
        if first == "|", content.dropFirst().allSatisfy({ $0.isWhitespace || "`*~_[!".contains($0) }) { return true }
        // A heading's hashes.
        if first == "#", content.count <= 6, content.allSatisfy({ $0 == "#" }) { return true }
        // A number that may become an ordered list marker.
        if content.count <= 9, content.allSatisfy(\.isASCIIDigit) { return true }
        // A list marker, optionally followed by a task box being typed.
        guard let afterMarker = afterListMarker(content) else { return false }
        let box = afterMarker.drop(while: \.isWhitespace)
        return box.isEmpty || box == "[" || box == "[ " || box == "[ ]" || box == "[x" || box == "[X"
            || box == "[x]" || box == "[X]"
    }

    // MARK: Tables

    /// The index of a table header row (and any partial delimiter row after
    /// it) at the end of the block that does not yet form a table.
    private static func pendingTableHeader(_ lines: [Substring], from start: Int, to end: Int) -> Int? {
        var last = end - 1
        if last >= start, last == lines.count - 1, lines[last].isEmpty { last -= 1 }
        var first = last + 1
        while first > start, blockContent(lines[first - 1]).first == "|" { first -= 1 }
        let run = lines[first..<(last + 1)]
        guard let header = run.first else { return nil }
        if run.count == 1 { return first }
        let delimiter = blockContent(run[first + 1])
        if isDelimiterRow(delimiter, columns: cells(blockContent(header)).count) { return nil }
        if run.count == 2, delimiter.allSatisfy({ "|:- \t".contains($0) }) { return first }
        return nil
    }

    private static func cells(_ row: Substring) -> [Substring] {
        var row = row
        while row.last?.isWhitespace == true { row.removeLast() }
        if row.first == "|" { row.removeFirst() }
        if row.last == "|", row.dropLast().last != "\\" { row.removeLast() }
        var result: [Substring] = []
        var cellStart = row.startIndex
        var index = row.startIndex
        while index < row.endIndex {
            if row[index] == "\\" {
                index = row.index(after: index)
                if index < row.endIndex { index = row.index(after: index) }
                continue
            }
            if row[index] == "|" {
                result.append(row[cellStart..<index])
                cellStart = row.index(after: index)
            }
            index = row.index(after: index)
        }
        result.append(row[cellStart...])
        return result
    }

    private static func isDelimiterRow(_ row: Substring, columns: Int) -> Bool {
        let delimiters = cells(row)
        return delimiters.count == columns && delimiters.allSatisfy { cell in
            var cell = cell.trimmingWhitespace()
            if cell.first == ":" { cell.removeFirst() }
            if cell.last == ":" { cell.removeLast() }
            return !cell.isEmpty && cell.allSatisfy { $0 == "-" }
        }
    }
}

/// Finds inline constructs left open at the end of a paragraph.
private struct InlineCloser {
    struct Closing {
        /// Where the closers go: the end of the last line, before its trailing whitespace.
        var insertAt: String.Index
        var closers: String
        /// Where dropped openers at the very end of the text begin, if any.
        var dropFrom: String.Index?
    }

    private enum Marker: Equatable {
        case code(Int), strong, emphasis, strikethrough, linkDestination
        /// The start of a closer still arriving at the end of the text: a
        /// lone `~` of `~~`, or backticks short of their code span's run.
        /// It always ends the text, so it is dropped and never closed.
        case partialCloser

        var closer: String {
            switch self {
            case .code(let length): String(repeating: "`", count: length)
            case .strong: "**"
            case .emphasis: "*"
            case .strikethrough: "~~"
            case .linkDestination: ")"
            case .partialCloser: ""
            }
        }
    }

    private struct Open {
        var marker: Marker
        var range: Range<String.Index>
    }

    private var stack: [Open] = []
    private var openBrackets = 0

    private mutating func reset() {
        stack.removeAll()
        openBrackets = 0
    }

    /// Scans `lines`, the final block's lines in order, and returns where and
    /// what to insert to close what is still open, or nil when nothing is.
    static func close(_ lines: [Substring], lastLineIsUnterminated: Bool) -> Closing? {
        var lines = lines
        if lines.last?.isEmpty == true { lines.removeLast() }
        guard let lastLine = lines.last else { return nil }

        var closer = InlineCloser()
        // Lines that open indented are indented code, where there is nothing
        // to close and closers would show as code. A list item that starts
        // at the margin ends that code. Deciding it there, and not only on
        // the first line, gives the same answer when the lines before the
        // item are no longer part of the text being read.
        var isIndentedCode = false
        var previousDepth: Int?
        for (index, line) in lines.enumerated() {
            let isFinal = index == lines.count - 1 && lastLineIsUnterminated
            let isIndented = line.hasPrefix("    ") || line.hasPrefix("\t")
            let content = blockContent(line)
            if index == 0 {
                isIndentedCode = isIndented
            } else if !isIndented, afterListMarker(content) != nil {
                isIndentedCode = false
            }
            let depth = line.prefix { $0 == ">" || $0 == " " || $0 == "\t" }.filter { $0 == ">" }.count
            if let previousDepth, previousDepth != depth { closer.reset() }
            previousDepth = depth
            closer.read(content, isFinal: isFinal)
        }
        if isIndentedCode { return nil }

        var dropFrom: String.Index?
        if lastLineIsUnterminated {
            // An opener that ends the text has nothing after it yet; drop it.
            while let top = closer.stack.last, top.range.upperBound == (dropFrom ?? lastLine.endIndex) {
                dropFrom = top.range.lowerBound
                closer.stack.removeLast()
            }
        }
        guard !closer.stack.isEmpty || dropFrom != nil else { return nil }

        var insertAt = dropFrom ?? lastLine.endIndex
        while insertAt > lastLine.startIndex, lastLine[lastLine.index(before: insertAt)].isWhitespace {
            insertAt = lastLine.index(before: insertAt)
        }
        return Closing(
            insertAt: insertAt,
            closers: closer.stack.reversed().map(\.marker.closer).joined(),
            dropFrom: dropFrom
        )
    }

    private mutating func read(_ content: Substring, isFinal: Bool) {
        if content.allSatisfy(\.isWhitespace) {
            reset()
            return
        }
        if let first = content.first, "-=*_".contains(first),
            content.allSatisfy({ $0 == first || $0.isWhitespace })
        {
            reset()  // a break or setext underline
            return
        }
        let isHeading = content.first == "#" && {
            let hashes = content.prefix { $0 == "#" }
            let rest = content.dropFirst(hashes.count)
            return hashes.count <= 6 && (rest.isEmpty || rest.first?.isWhitespace == true)
        }()
        if isHeading || content.first == "|" {
            // A heading or table row is one line; what it leaves open dies with it.
            reset()
            scan(content, isFinal: isFinal)
            if !isFinal { reset() }
            return
        }
        if let rest = afterListMarker(content) {
            reset()
            scan(rest, isFinal: isFinal)
            return
        }
        scan(content, isFinal: isFinal)
    }

    /// The flanking rules are simplified: a run opens when the character
    /// after it is not whitespace and closes when the one before it is not.
    /// At the end of the final line a run may open, because text may follow.
    private mutating func scan(_ text: Substring, isFinal: Bool) {
        var previous: Character?
        var index = text.startIndex
        while index < text.endIndex {
            let character = text[index]
            let next = text.index(after: index)

            switch stack.last?.marker {
            case .code(let length):
                if character == "`" {
                    let run = text[index...].prefix { $0 == "`" }
                    if run.count == length {
                        stack.removeLast()
                    } else if run.count < length, isFinal, run.endIndex == text.endIndex {
                        stack.append(Open(marker: .partialCloser, range: run.startIndex..<run.endIndex))
                    }
                    index = run.endIndex
                } else {
                    index = next
                }
                previous = character
                continue
            case .linkDestination:
                if character == ")" || character.isWhitespace { stack.removeLast() }
                index = next
                previous = character
                continue
            default:
                break
            }

            switch character {
            case "\\":
                // The escaped character is literal text.
                previous = next < text.endIndex ? text[next] : character
                index = next < text.endIndex ? text.index(after: next) : next
                continue
            case "`":
                let run = text[index...].prefix { $0 == "`" }
                stack.append(Open(marker: .code(run.count), range: run.startIndex..<run.endIndex))
                index = run.endIndex
            case "[":
                openBrackets += 1
                index = next
            case "]":
                if openBrackets > 0, next < text.endIndex, text[next] == "(" {
                    openBrackets -= 1
                    let end = text.index(after: next)
                    stack.append(Open(marker: .linkDestination, range: index..<end))
                    index = end
                } else {
                    openBrackets = max(0, openBrackets - 1)
                    index = next
                }
            case "*", "~":
                let run = text[index...].prefix { $0 == character }
                if character == "~" && run.count < 2 {
                    if isFinal, next == text.endIndex {
                        stack.append(Open(marker: .partialCloser, range: index..<next))
                    }
                    index = next
                    break
                }
                let after = run.endIndex < text.endIndex ? text[run.endIndex] : nil
                let canOpen = after.map { !$0.isWhitespace } ?? isFinal
                let canClose = previous.map { !$0.isWhitespace } ?? false
                var markerStart = run.startIndex
                var remaining = run.count
                while remaining > 0 {
                    let marker: Marker
                    if character == "~" {
                        // GFM strikethrough is exactly "~~"; an odd tilde is literal.
                        guard remaining >= 2 else { break }
                        marker = .strikethrough
                    } else {
                        marker = remaining >= 2 ? .strong : .emphasis
                    }
                    let width = marker == .emphasis ? 1 : 2
                    let markerEnd = text.index(markerStart, offsetBy: width)
                    match(marker, range: markerStart..<markerEnd, canOpen: canOpen, canClose: canClose)
                    markerStart = markerEnd
                    remaining -= width
                }
                index = run.endIndex
                previous = run.last
                continue
            default:
                index = next
            }
            previous = character
        }
    }

    /// A run that can close matches the latest open of the same marker and
    /// closes everything opened inside it; otherwise it may open.
    private mutating func match(_ marker: Marker, range: Range<String.Index>, canOpen: Bool, canClose: Bool) {
        if canClose {
            for position in stack.indices.reversed() {
                if case .code = stack[position].marker { break }
                if stack[position].marker == .linkDestination { break }
                if stack[position].marker == marker {
                    stack.removeSubrange(position...)
                    return
                }
            }
        }
        if canOpen { stack.append(Open(marker: marker, range: range)) }
    }
}

extension Substring {
    fileprivate func trimmingWhitespace() -> Substring {
        var result = drop(while: \.isWhitespace)
        while result.last?.isWhitespace == true { result.removeLast() }
        return result
    }
}

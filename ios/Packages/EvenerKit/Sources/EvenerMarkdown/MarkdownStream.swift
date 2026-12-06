import Foundation

/// Parses a reply that is still arriving, reparsing only its unsettled end.
///
/// Each update returns exactly what `MarkdownDocument.parse(source,
/// streaming: true)` would. The source is settled up to a line the parser
/// itself reported, and everything parsed from the settled part is kept as
/// it is and never parsed again, so an update costs about as much as
/// parsing what was added, and earlier blocks are the very same values.
///
/// The settled part ends at the latest of three kinds of line:
///
/// - The start of a block at the top level, where nothing before the line
///   is still open. Once the parser has started a new block there, the
///   blocks before it are closed for good.
/// - The start of the last item of a list at the top level. The items
///   before it are closed the same way, so a long list is not reparsed for
///   each new item.
/// - The line being written inside a fenced code block at the margin. Code
///   needs no parsing at all: complete lines are appended as they arrive.
///
/// The text after that line parses the same alone as it does in place,
/// with two exceptions. The passes that run ahead of the parser remember
/// things across lines (`SourceScan`), so what they found in the settled
/// part is kept and they resume from it. And a link reference definition
/// applies to the whole document; once a line may be one, the stream
/// reparses everything on each update.
///
/// A value type with no shared state: keep one per streaming reply and call
/// `update` from any thread or task.
public struct MarkdownStream: Sendable {
    /// The source of the last update. Its first `settledCount` bytes are settled.
    private var source = ""
    private var settledCount = 0
    /// The blocks parsed from the settled part, apart from the open one.
    private var settledBlocks: [MarkdownBlock] = []
    /// What the passes ahead of the parser found in the settled part.
    private var scan = SourceScan()
    private var open: Open?
    private var reparsesWhole = false
    /// Whether the update under way shows an unfinished end the way it will
    /// most likely settle.
    private var isStreaming = true

    /// How many bytes of source the last update handed to the parser: the
    /// work it did, for holding the stream to its promise without a clock.
    private(set) var parsedUTF8Count = 0

    /// The block the settled part ends inside.
    private enum Open: Sendable {
        /// A list whose settled items are final. The unsettled text starts
        /// at its last item.
        case list(marker: MarkdownList.Marker, items: [MarkdownListItem])
        /// A fenced code block. The settled part ends with its complete
        /// lines, held in `code` the way the parser holds them: each ended
        /// by "\n", whatever ended it in the source.
        case fence(language: String?, code: String)
    }

    public init() {}

    /// The document for `source`, which normally extends the previous one.
    /// A source that does not extend it starts the stream over.
    public mutating func update(_ source: String) -> MarkdownDocument {
        advance(to: source, streaming: true)
    }

    /// The document for `source` now that the reply has ended: exactly what
    /// `MarkdownDocument.parse(source)` returns, without parsing again what
    /// streaming already settled. Whatever the end left unterminated stays
    /// as it was written.
    public mutating func finish(_ source: String) -> MarkdownDocument {
        advance(to: source, streaming: false)
    }

    private mutating func advance(to source: String, streaming: Bool) -> MarkdownDocument {
        var source = source
        // Offsets into the source are UTF-8 counts; this keeps them constant time.
        source.makeContiguousUTF8()
        if !Self.bytes(of: source, startWith: self.source, count: settledCount) { self = MarkdownStream() }
        self.source = source
        isStreaming = streaming
        parsedUTF8Count = 0
        // A line ending that was "\r" when the settled part ended there may
        // have been the first half of "\r\n". Its other half is not a line.
        if settledCount > 0, settledCount < source.utf8.count {
            let utf8 = source.utf8
            let next = utf8.index(utf8.startIndex, offsetBy: settledCount)
            if utf8[utf8.index(before: next)] == UInt8(ascii: "\r"), utf8[next] == UInt8(ascii: "\n") { settledCount += 1 }
        }

        if reparsesWhole { return parseWhole() }
        if case .fence(let language, let code) = open, let document = readOpenFence(language: language, code: code) {
            return document
        }
        return reparsesWhole ? parseWhole() : parseTail()
    }

    private var tail: Substring {
        source[source.utf8.index(source.startIndex, offsetBy: settledCount)...]
    }

    private mutating func settle(upTo index: String.Index) {
        settledCount = source.utf8.distance(from: source.startIndex, to: index)
    }

    private mutating func parseWhole() -> MarkdownDocument {
        reparsesWhole = true
        parsedUTF8Count += source.utf8.count
        return MarkdownDocument.parse(source, streaming: isStreaming)
    }

    // MARK: Fenced code

    /// Takes complete lines as code until one closes the fence. Returns the
    /// document while the fence stays open, and nil once it has closed or
    /// the code can no longer be taken as written.
    private mutating func readOpenFence(language: String?, code: String) -> MarkdownDocument? {
        var code = code
        let tail = tail
        let lines = tail.markdownLines()
        let index = settledBlocks.count
        for (number, line) in lines.dropLast().enumerated() {
            guard isTakenAsWritten(line) else {
                reparsesWhole = true
                return nil
            }
            scan.read(line, at: 0)
            if scan.fences.openFence == nil {
                settledBlocks.append(Self.codeBlock(at: index, language: language, terminatedCode: code))
                open = nil
                settle(upTo: lines[number + 1].startIndex)
                scan.dropLines(1)
                return nil
            }
            code += line
            code += "\n"
        }

        let pending = lines[lines.count - 1]
        settle(upTo: pending.startIndex)
        open = .fence(language: language, code: code)
        guard let fence = scan.fences.openFence, isTakenAsWritten(pending) else {
            reparsesWhole = true
            return nil
        }
        // The parser reads an unterminated last line as it would a whole
        // one: as a closer, or as code that it ends itself. While the reply
        // streams, the start of a closer is held back.
        var shown = code
        if !pending.isEmpty, fence.read(pending) == .code, !(isStreaming && fence.hidesPending(pending)) {
            shown += pending
            shown += "\n"
        }
        let block = Self.codeBlock(at: index, language: language, terminatedCode: shown)
        return MarkdownDocument(blocks: settledBlocks + [block])
    }

    /// Whether a line of the open fence reaches the parser unchanged. Where
    /// the fence scan is not known to be exact, a line with an extreme
    /// number of markers or delimiters is escaped as if it were prose.
    private func isTakenAsWritten(_ line: Substring) -> Bool {
        if scan.fencesAreExact { return true }
        let limited = NestingLimit.apply(String(line), maxDepth: MarkdownDocument.maxNestingDepth, resuming: scan)
        return limited.text.utf8.count == line.utf8.count
    }

    private static func codeBlock(at index: Int, language: String?, terminatedCode: String) -> MarkdownBlock {
        MarkdownBlock(
            id: MarkdownNodeID(path: [index], kind: .codeBlock),
            content: .codeBlock(MarkdownCodeBlock(language: language, terminatedCode: terminatedCode))
        )
    }

    // MARK: The unsettled end

    private mutating func parseTail() -> MarkdownDocument {
        let tail = tail
        let lines = tail.markdownLines()
        if lines.contains(where: Self.mayDefineReference) { return parseWhole() }

        var openList: (marker: MarkdownList.Marker, items: [MarkdownListItem])?
        if case .list(let marker, let items) = open { openList = (marker, items) }
        let parsed = MarkdownDocument.parsedBlocks(
            of: tail,
            streaming: isStreaming,
            resuming: scan,
            firstIndex: settledBlocks.count,
            firstItemIndex: openList?.items.count ?? 0
        )
        parsedUTF8Count += tail.utf8.count
        // Too deep to parse here means too deep to parse whole.
        if parsed.isPlainText { return parseWhole() }

        var blocks = parsed.blocks
        if let openList {
            guard let first = blocks.first, case .list(let rest) = first.content else {
                // The unsettled text no longer starts with the open list's last item.
                let source = source
                let streaming = isStreaming
                self = MarkdownStream()
                return advance(to: source, streaming: streaming)
            }
            blocks[0].content = .list(MarkdownList(marker: openList.marker, items: openList.items + rest.items))
        }
        let document = MarkdownDocument(blocks: settledBlocks + blocks)
        settle(parsed, blocks: blocks, lines: lines)
        return document
    }

    /// Moves the settled part's end to the latest line it can end at.
    private mutating func settle(_ parsed: MarkdownDocument.ParsedBlocks, blocks: [MarkdownBlock], lines: [Substring]) {
        guard let last = blocks.indices.last, let lastStart = parsed.startLines[last] else { return }
        let scanAtStart = scan
        /// What the passes ahead of the parser know once they reach `line`.
        func scanBefore(_ line: Int) -> SourceScan {
            var scan = scanAtStart
            for index in 0..<line { scan.read(lines[index], at: index) }
            return scan
        }
        func cut(at line: Int, settling settled: ArraySlice<MarkdownBlock>, open: Open?, scan: SourceScan) {
            settledBlocks += settled
            self.open = open
            settle(upTo: lines[line].startIndex)
            self.scan = scan
            self.scan.dropLines(line)
        }

        // The unterminated line of a fence at the margin. Only a fence the
        // scan and the parser agree on, whose code reached the parser as written.
        let pendingLine = lines.count - 1
        let scanAtPending = scanBefore(pendingLine)
        if case .codeBlock(let code) = blocks[last].content, !parsed.isEscaped,
            let fence = scanAtPending.fences.openFence, fence.isTopLevel, fence.indent == 0, fence.line == lastStart
        {
            let written = lines[(fence.line + 1)..<pendingLine].map { $0 + "\n" }.joined()
            let open = Open.fence(language: code.language, code: written)
            cut(at: pendingLine, settling: blocks[..<last], open: open, scan: scanAtPending)
            return
        }

        // The last item of a list. The pass that closes inline markers
        // starts over at a list marker, so it reads the same from here.
        if case .list(let list) = blocks[last].content, let itemLine = parsed.lastItemStartLine, itemLine > lastStart {
            let open = Open.list(marker: list.marker, items: Array(list.items.dropLast()))
            cut(at: itemLine, settling: blocks[..<last], open: open, scan: scanBefore(itemLine))
            return
        }

        // The last block that starts where those passes start over too:
        // after a blank line or a fence.
        for index in stride(from: last, to: 0, by: -1) {
            guard let line = parsed.startLines[index], line > 0 else { continue }
            let scan = scanBefore(line)
            guard scan.fences.openFence != nil || scan.fences.blockStart == line else { continue }
            cut(at: line, settling: blocks[..<index], open: nil, scan: scan)
            return
        }
    }

    /// Whether `source`'s UTF-8 starts with the first `count` bytes of
    /// `prefix`'s. `hasPrefix` would accept canonically equivalent text,
    /// whose UTF-8 length can differ, and the unsettled text is cut at a
    /// UTF-8 offset. `memcmp` keeps this cheap for a long reply even in a
    /// debug build.
    private static func bytes(of source: String, startWith prefix: String, count: Int) -> Bool {
        guard count > 0 else { return true }
        var source = source
        var prefix = prefix
        return source.withUTF8 { sourceBytes in
            prefix.withUTF8 { prefixBytes in
                guard count <= sourceBytes.count, count <= prefixBytes.count,
                    let sourceStart = sourceBytes.baseAddress, let prefixStart = prefixBytes.baseAddress
                else { return false }
                return memcmp(sourceStart, prefixStart, count) == 0
            }
        }
    }

    /// A line that may be a link reference definition (`[label]: destination`),
    /// including one that opens a list item or quote.
    private static func mayDefineReference(_ line: Substring) -> Bool {
        var content = blockContent(line)
        while let rest = afterListMarker(content), !rest.isEmpty { content = blockContent(rest) }
        return content.first == "[" && content.contains("]:")
    }
}

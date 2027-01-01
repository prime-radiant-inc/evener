import EvenerMarkdown
import Foundation

/// One occurrence in the text of an arranged row, including an expanded
/// step's evidence. The ordinal distinguishes repeated words in one block.
public struct TranscriptMatch: Identifiable, Hashable, Sendable {
    public struct ID: Hashable, Sendable {
        public let block: String
        public let occurrence: Int
    }
    public let id: ID
    public let before: String
    public let matched: String
    public let after: String
    public let line: Int
    /// The recorded delegate receipt member containing the entire occurrence.
    public let agentReceiptField: String?
    /// The notification fragment holding the occurrence in a steer that
    /// delivers several notifications as one block.
    public let noticeFragment: Int?
    private let passageStart: Int
    /// Where the occurrence is in the text it was found in, in UTF-16 units.
    public var utf16Range: Range<Int> {
        let start = passageStart + before.utf16.count
        return start..<(start + matched.utf16.count)
    }
    public var anchor: String { "find:\(id.block):\(id.occurrence)" }
    public var afterAnchor: String { anchor + "-after" }
    /// The interactive row beside the passage, shared by occurrences in that row.
    public var sourceAnchor: String {
        if let noticeFragment { return "find-row:\(id.block)#notification\(noticeFragment)" }
        return "find-row:\(id.block)"
    }

    /// Whether `id` names a match's own row, and not a block.
    static func isAnchor(_ id: String) -> Bool {
        id.hasPrefix("find:") || id.hasPrefix("find-row:")
    }

    func containsAnchor(_ anchor: String) -> Bool {
        anchor == self.anchor || anchor == afterAnchor || anchor == sourceAnchor
    }

    /// The exact visible occurrence, using Markdown source positions when rendering removes syntax.
    public func inlineRange(in text: AttributedString, markdownSource: String? = nil) -> Range<AttributedString.Index>? {
        Self.inlineRanges(of: [self], in: text, markdownSource: markdownSource)[0]
    }

    /// `inlineRange` for each of `matches`, reading `text` once however many there are.
    public static func inlineRanges(
        of matches: [Self], in text: AttributedString, markdownSource: String? = nil
    ) -> [Range<AttributedString.Index>?] {
        guard !matches.isEmpty else { return [] }
        let rendered = String(text.characters)
        // Matches in a Markdown source are counted in it as Find reads it
        // (`MarkdownLinks.searchable`). `MarkdownLinks.inline` reads CRLF as
        // LF, so its source positions do too: matches move back by the returns
        // dropped before them.
        let searched = markdownSource.map(MarkdownLinks.searchable) ?? rendered
        let returns = markdownSource == nil ? [] : searched.ranges(of: "\r\n").map { $0.lowerBound.utf16Offset(in: searched) }
        let source = markdownSource?.replacingOccurrences(of: "\r\n", with: "\n") ?? rendered
        // `source` with inline code's line breaks as the matches spell them.
        let spelled = returns.isEmpty ? searched : searched.replacingOccurrences(of: "\r\n", with: "\n")
        let shown = source == rendered ? nil : ShownCharacters(text, source: source)
        return matches.map { match in
            var start = match.utf16Range.lowerBound
            start -= returns.prefix { $0 < start }.count
            let end = start + match.matched.utf16.count
            guard end <= source.utf16.count else { return nil }
            let lower = String.Index(utf16Offset: start, in: source)
            let upper = String.Index(utf16Offset: end, in: source)
            let found = String.Index(utf16Offset: start, in: spelled)..<String.Index(utf16Offset: end, in: spelled)
            guard spelled[found] == match.matched else { return nil }
            guard let shown else {
                guard let first = AttributedString.Index(lower, within: text),
                      let last = AttributedString.Index(upper, within: text) else { return nil }
                return first..<last
            }
            guard let range = shown.range(from: lower, to: upper, count: match.matched.count),
                  String(text[range].characters) == match.matched else { return nil }
            return range
        }
    }

    /// Where the source spells each rendered character. A run's source and its
    /// text differ by escapes, entities, line endings and the padding of code;
    /// a run stops being mapped at any other difference.
    private struct ShownCharacters {
        private var characters:
            [(shown: Range<AttributedString.Index>, sourceStart: String.Index, sourceEnd: String.Index)] = []
        private var starts: [String.Index: Int] = [:]

        init(_ text: AttributedString, source: String) {
            for (position, run) in text.runs[\.markdownSourcePosition] {
                guard let position, let span = Range<String.Index>(position, in: source) else { continue }
                let isCode = text[run].runs.first?.inlinePresentationIntent?.contains(.code) == true
                var at = span.lowerBound
                // Code is shown without the line endings or spaces that only
                // fence it, so its text starts one character into its source.
                if isCode {
                    let code = source[span]
                    let isFence = { (character: Character?) in character == " " || character?.isNewline == true }
                    if isFence(code.first), isFence(code.last), !code.allSatisfy(isFence) {
                        at = source.index(after: at)
                    }
                }
                var index = run.lowerBound
                mapping: while index < run.upperBound, at < source.endIndex {
                    var start = at
                    var end = source.index(after: at)
                    var spelled = String(source[at])
                    if !isCode, source[at] == "\\", end < source.endIndex, source[end].isASCII,
                       source[end].isPunctuation || source[end].isSymbol, source[end] == text.characters[index] {
                        start = end
                        end = source.index(after: end)
                        spelled = String(source[start])
                    } else if !isCode, source[at] == "&", let semicolon = source[at...].prefix(34).firstIndex(of: ";"),
                              source[end..<semicolon].allSatisfy({ $0.isASCII && ($0.isLetter || $0.isNumber || $0 == "#") }) {
                        let entity = String(source[at...semicolon])
                        if let decoded = try? AttributedString(markdown: entity), String(decoded.characters) != entity {
                            end = source.index(after: semicolon)
                            spelled = String(decoded.characters)
                        }
                    }
                    for character in spelled {
                        let shown = text.characters[index]
                        guard shown == character || character.isNewline && shown == " " else { break mapping }
                        let next = text.characters.index(after: index)
                        starts[start] = starts[start] ?? characters.count
                        characters.append((index..<next, start, end))
                        index = next
                        if index == run.upperBound { break }
                    }
                    at = end
                }
            }
        }

        func range(from lower: String.Index, to upper: String.Index, count: Int) -> Range<AttributedString.Index>? {
            guard count > 0, let first = starts[lower], first + count <= characters.count else { return nil }
            // A match may end inside what spells its last character, as `&` does in `&amp;`.
            let last = characters[first + count - 1]
            guard last.sourceStart < upper, upper <= last.sourceEnd else { return nil }
            return characters[first].shown.lowerBound..<last.shown.upperBound
        }
    }

    /// The surrounding source for a tall Markdown block. The active passage
    /// gets its own scroll target, even in a single paragraph with no newline.
    public func surroundingText(in source: String) -> (before: Substring, after: Substring)? {
        let end = passageStart + before.utf16.count + matched.utf16.count + after.utf16.count
        guard end <= source.utf16.count else { return nil }
        let startIndex = String.Index(utf16Offset: passageStart, in: source)
        let endIndex = String.Index(utf16Offset: end, in: source)
        return (source[..<startIndex], source[endIndex...])
    }

    static func exists(for query: String, in row: TranscriptRow) -> Bool {
        exists(for: query, in: row.searchText(isOpen: true))
    }

    static func exists(for query: String, in text: String) -> Bool {
        text.range(of: query, options: searchOptions) != nil
    }

    /// Prepares `block` for scanning away from the main actor. A reply's
    /// parsed row is fetched here; every block's words are read where the
    /// scan runs.
    @MainActor static func searchBlock(_ block: TranscriptBlock) -> TranscriptSearchBlock {
        var proseRow: MarkdownRow?
        if case .prose(let prose) = block.content { proseRow = prose.row }
        return TranscriptSearchBlock(block: block, proseRow: proseRow)
    }

    @MainActor static func occurrences(of query: String, in block: TranscriptBlock) -> [Self] {
        occurrences(of: query, in: searchBlock(block))
    }

    /// Every match of `query` in a block prepared by `searchBlock`, in order
    /// and without overlaps.
    static func occurrences(of query: String, in block: TranscriptSearchBlock) -> [Self] {
        let text = block.searchText
        switch block.block.content {
        case .step(let row, _), .row(let row, _):
            if case .activity(let activity) = row.content,
               activity.toolName == "delegate" || activity.toolName == "job_status",
               let output = activity.item.output, output.range(of: query, options: searchOptions) != nil,
               parseJSONObject(output)?.string("type") == "delegate",
               let receipt = text.range(of: output, options: [.literal, .backwards]) {
                return occurrences(of: query, in: text, block: block.id, fields: receiptFields(in: text[receipt]))
            }
            if case .notice(let notice) = row.content, let fragments = notice.notifications {
                return noticeOccurrences(
                    of: query, in: fragments.map(\.searchText), block: block.id, text: text)
            }
        default: break
        }
        return occurrences(of: query, in: text, block: block.id)
    }

    private static func noticeOccurrences(
        of query: String, in fragments: [String], block: String, text: String
    ) -> [Self] {
        var ranges: [(index: Int, start: Int, end: Int)] = []
        var offset = 0
        for (index, fragment) in fragments.enumerated() {
            let length = fragment.utf16.count
            ranges.append((index, offset, offset + length))
            offset += length + 1
        }
        return occurrences(of: query, in: text, block: block).map { hit in
            let matchOffset = hit.passageStart + hit.before.utf16.count
            let fragment = ranges.first { matchOffset >= $0.start && matchOffset < $0.end }?.index
                ?? ranges.last { matchOffset >= $0.start }?.index
            return Self(
                id: hit.id, before: hit.before, matched: hit.matched, after: hit.after, line: hit.line,
                agentReceiptField: hit.agentReceiptField, noticeFragment: fragment, passageStart: hit.passageStart)
        }
    }

    /// Every match of `query` in `text`, in order and without overlaps,
    /// ignoring case and accents, as Find counts them in a block's text.
    public static func occurrences(of query: String, in text: String, block: String) -> [Self] {
        occurrences(of: query, in: text, block: block, fields: [])
    }

    private static let searchOptions: String.CompareOptions = [.caseInsensitive, .diacriticInsensitive]
    private typealias ReceiptField = (name: String, value: Substring)

    /// Work from the recorded spelling so duplicate values and JSON syntax keep their exact targets.
    /// A scalar or an array entry belongs to its top-level field. Nested records keep their source passage.
    private static func receiptFields(in receipt: Substring) -> [ReceiptField] {
        var fields: [ReceiptField] = []
        var field: String?
        var objectDepth = 0
        for token in receipt.matches(of: #/[{}]|"((?:[^"\\]|\\.)*)"(\s*:)?|(true|false|null)/#) {
            switch token.0 {
            case "{": objectDepth += 1
            case "}": objectDepth -= 1
            default:
                guard objectDepth == 1 else { continue }
                if token.2 != nil { field = token.1.map(String.init) }
                else if let field, let value = token.1 ?? token.3 {
                    fields.append((field, value))
                }
            }
        }
        return fields
    }

    private static func occurrences(of query: String, in text: String, block: String, fields: [ReceiptField]) -> [Self] {
        guard !query.isEmpty else { return [] }
        var results: [Self] = []
        var start = text.startIndex
        var line = 1
        var offset = 0
        var remaining = fields[...]
        while start < text.endIndex,
              let found = text.range(of: query, options: searchOptions, range: start..<text.endIndex) {
            let intervening = text[start..<found.lowerBound]
            line += intervening.count(where: \.isNewline)
            offset += intervening.utf16.count
            while let first = remaining.first, first.value.endIndex <= found.lowerBound { remaining.removeFirst() }
            let field = remaining.first.flatMap {
                $0.value.startIndex <= found.lowerBound && $0.value.endIndex >= found.upperBound ? $0 : nil
            }
            let context = field?.value ?? text[...]
            let left = context[..<found.lowerBound].suffix(64)
            let right = context[found.upperBound...].prefix(96)
            let before = String(left.suffix(from: left.lastIndex(where: \.isNewline).map { left.index(after: $0) } ?? left.startIndex))
            let after = String(right.prefix(while: { !$0.isNewline }))
            results.append(Self(id: ID(block: block, occurrence: results.count), before: before,
                matched: String(text[found]), after: after, line: line, agentReceiptField: field?.name,
                noticeFragment: nil, passageStart: offset - before.utf16.count))
            line += text[found].count(where: \.isNewline)
            offset += text[found].utf16.count
            start = found.upperBound
        }
        return results
    }
}

/// One arranged block prepared for Find off the main actor.
struct TranscriptSearchBlock: Sendable {
    let block: TranscriptBlock
    let proseRow: MarkdownRow?

    var id: String { block.id }
    var searchText: String { block.searchText(proseRow: proseRow) }
}

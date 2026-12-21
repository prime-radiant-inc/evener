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
    public var anchor: String { "find:\(id.block):\(id.occurrence)" }
    public var afterAnchor: String { anchor + "-after" }
    /// The interactive row beside the passage, shared by occurrences in that row.
    public var sourceAnchor: String {
        if let noticeFragment { return "find-row:\(id.block)#notification\(noticeFragment)" }
        return "find-row:\(id.block)"
    }

    func containsAnchor(_ anchor: String) -> Bool {
        anchor == self.anchor || anchor == afterAnchor || anchor == sourceAnchor
    }

    /// The exact visible occurrence, using Markdown source positions when rendering removes syntax.
    public func inlineRange(in text: AttributedString, markdownSource: String? = nil) -> Range<AttributedString.Index>? {
        let rendered = String(text.characters)
        let source = markdownSource ?? rendered
        let start = passageStart + before.utf16.count
        let end = start + matched.utf16.count
        guard end <= source.utf16.count else { return nil }
        let lower = String.Index(utf16Offset: start, in: source)
        let upper = String.Index(utf16Offset: end, in: source)
        guard source[lower..<upper] == matched else { return nil }
        if source != rendered {
            for (position, run) in text.runs[\.markdownSourcePosition] {
                guard let position, let span = Range<String.Index>(position, in: source),
                      span.lowerBound <= lower, upper <= span.upperBound,
                      text[run].characters.elementsEqual(source[span]) else { continue }
                let first = text.characters.index(run.lowerBound, offsetBy: source[span.lowerBound..<lower].count)
                let last = text.characters.index(first, offsetBy: matched.count)
                return first..<last
            }
            return nil
        }
        guard let first = AttributedString.Index(lower, within: text),
              let last = AttributedString.Index(upper, within: text) else { return nil }
        return first..<last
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

    @MainActor static func occurrences(of query: String, in block: TranscriptBlock) -> [Self] {
        let text = block.searchText
        switch block.content {
        case .step(let row, _), .row(let row, _):
            if case .activity(let activity) = row.content,
               activity.toolName == "delegate" || activity.toolName == "job_status",
               let output = activity.item.output, output.range(of: query, options: searchOptions) != nil,
               parseJSONObject(output)?.string("type") == "delegate",
               let receipt = text.range(of: output, options: [.literal, .backwards]) {
                return occurrences(of: query, in: text, block: block.id, fields: receiptFields(in: text[receipt]))
            }
            if case .notice(let notice) = row.content, let fragments = notice.notifications {
                return noticeOccurrences(of: query, in: fragments, block: block.id, text: text)
            }
        default: break
        }
        return occurrences(of: query, in: text, block: block.id)
    }

    private static func noticeOccurrences(
        of query: String, in fragments: [SteeringFragment], block: String, text: String
    ) -> [Self] {
        var ranges: [(index: Int, start: Int, end: Int)] = []
        var offset = 0
        for (index, fragment) in fragments.enumerated() {
            let length = fragment.searchText.utf16.count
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

    static func occurrences(of query: String, in text: String, block: String) -> [Self] {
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

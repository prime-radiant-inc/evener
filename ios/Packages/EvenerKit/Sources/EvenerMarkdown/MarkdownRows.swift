import Foundation

/// What stands ahead of a list item's text.
public struct MarkdownListMarker: Sendable, Equatable {
    public enum Kind: Sendable, Equatable {
        case bullet
        /// The item's number, counted from the list's start.
        case number(Int)
        /// A task item's box, which takes the place of its bullet or number.
        case task(checked: Bool)
    }

    public var kind: Kind
    /// How many lists the item's own list sits inside.
    public var depth: Int
    /// The largest number in the item's list, when the list is ordered.
    /// Every item reserves room for it, so the items' text shares one edge.
    public var widestNumber: Int?

    public init(kind: Kind, depth: Int, widestNumber: Int? = nil) {
        self.kind = kind
        self.depth = depth
        self.widestNumber = widestNumber
    }
}

/// One row of a reply: a block, or one item of a list.
///
/// A list has no row of its own. Each of its items is a row, so a lazy
/// stack builds only the items on screen, and an item arriving at the end
/// of a streaming list adds a row instead of changing one.
///
/// A row is identified by the node it shows. Nodes are numbered by position
/// and a streaming source only grows, so every row but the last is the same
/// value from one update to the next.
public struct MarkdownRow: Sendable, Equatable, Identifiable {
    public enum Content: Sendable, Equatable {
        case paragraph(AttributedString)
        case heading(level: Int, AttributedString)
        case codeBlock(MarkdownCodeBlock)
        case blockQuote([MarkdownBlock])
        case table(MarkdownTable)
        case thematicBreak
        case listItem(MarkdownListItem, MarkdownListMarker)
    }

    /// The space between a row and the one above it, smallest first. The
    /// names say what the space is for; the renderer gives each a size.
    public enum Gap: Int, Sendable, Comparable {
        /// The first row.
        case none
        /// Under a heading, which keeps close to what it introduces.
        case heading
        /// Between the items of a list whose items are each one line of prose.
        case item
        /// Between a paragraph and the list it leads into.
        case lead
        /// Between paragraphs.
        case paragraph
        /// Around code, a table, or a quote.
        case block
        /// Above a heading, and on both sides of a break.
        case section

        public static func < (lhs: Gap, rhs: Gap) -> Bool { lhs.rawValue < rhs.rawValue }
    }

    public var id: MarkdownNodeID
    public var content: Content
    public var gap: Gap

    public init(id: MarkdownNodeID, content: Content, gap: Gap) {
        self.id = id
        self.content = content
        self.gap = gap
    }

    /// The rows of `blocks`: a document's, a quote's, or a list item's.
    ///
    /// - Parameter depth: How many lists `blocks` sit inside.
    public static func rows(of blocks: [MarkdownBlock], depth: Int = 0) -> [MarkdownRow] {
        var rows: [MarkdownRow] = []
        rows.reserveCapacity(blocks.count)
        var previous: Shape?
        func append(_ id: MarkdownNodeID, _ content: Content, _ shape: Shape) {
            var gap = gap(after: previous, before: shape)
            // A list under an item's own text is more of that item.
            if depth > 0, gap == .lead { gap = .item }
            rows.append(MarkdownRow(id: id, content: content, gap: gap))
            previous = shape
        }

        for block in blocks {
            let list: MarkdownList
            switch block.content {
            case .paragraph(let text):
                append(block.id, .paragraph(text), .paragraph)
                continue
            case .heading(let level, let text):
                append(block.id, .heading(level: level, text), .heading)
                continue
            case .codeBlock(let code):
                append(block.id, .codeBlock(code), .standalone)
                continue
            case .blockQuote(let quoted):
                append(block.id, .blockQuote(quoted), .standalone)
                continue
            case .table(let table):
                append(block.id, .table(table), .standalone)
                continue
            case .thematicBreak:
                append(block.id, .thematicBreak, .thematicBreak)
                continue
            case .list(let items):
                list = items
            }
            var widestNumber: Int?
            if case .ordered(let start) = list.marker { widestNumber = start + list.items.count - 1 }
            for (offset, item) in list.items.enumerated() {
                let kind: MarkdownListMarker.Kind =
                    switch (item.task, list.marker) {
                    case (.checked, _): .task(checked: true)
                    case (.unchecked, _): .task(checked: false)
                    case (nil, .ordered(let start)): .number(start + offset)
                    case (nil, .bullet): .bullet
                    }
                let marker = MarkdownListMarker(kind: kind, depth: depth, widestNumber: widestNumber)
                append(item.id, .listItem(item, marker), .item(isPlain: item.isPlain, isFirst: offset == 0))
            }
        }
        return rows
    }

    /// What decides the gap between two rows.
    private enum Shape {
        case paragraph, heading, thematicBreak
        /// Code, a table, or a quote.
        case standalone
        case item(isPlain: Bool, isFirst: Bool)
    }

    private static func gap(after previous: Shape?, before next: Shape) -> Gap {
        guard let previous else { return .none }
        switch (previous, next) {
        case (.thematicBreak, _), (_, .thematicBreak): return .section
        case (.heading, _): return .heading
        case (_, .heading): return .section
        case (.standalone, _), (_, .standalone): return .block
        case (.item(let above, _), .item(let below, false)): return above && below ? .item : .paragraph
        case (.paragraph, .item): return .lead
        default: return .paragraph
        }
    }
}

extension MarkdownListItem {
    /// Whether the item is one paragraph, with or without lists under it:
    /// the kind of item that reads as a line of a list, not as a passage.
    fileprivate var isPlain: Bool {
        var paragraphs = 0
        for block in blocks {
            switch block.content {
            case .paragraph: paragraphs += 1
            case .list: continue
            default: return false
            }
        }
        return paragraphs <= 1
    }
}

extension MarkdownDocument {
    /// The document as the rows a renderer lays out.
    public var rows: [MarkdownRow] {
        MarkdownRow.rows(of: blocks)
    }
}

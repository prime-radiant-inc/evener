import Foundation

// The renderable model of a Markdown reply. Value types only, so a renderer
// walks it without knowing swift-markdown exists and SwiftUI can compare
// blocks cheaply. Inline text is Foundation's AttributedString carrying
// `inlinePresentationIntent` (strong, emphasis, code, strikethrough, soft and
// hard breaks) and `link`; fonts are the renderer's choice.

/// A parsed Markdown document: its top-level blocks in source order.
public struct MarkdownDocument: Sendable, Equatable {
    public var blocks: [MarkdownBlock]

    public init(blocks: [MarkdownBlock]) {
        self.blocks = blocks
    }
}

/// Identifies a block or list item by its position and kind.
///
/// The path is the node's index among its parent's children at each level,
/// from the top (`[2, 0, 1]` is the second child of the first item of the
/// third top-level block). Source only grows by appending while a reply
/// streams, so every earlier node keeps its path and the growing last block
/// keeps its whole identity; a node that changes kind becomes a new node.
public struct MarkdownNodeID: Hashable, Sendable {
    public enum Kind: Hashable, Sendable {
        case paragraph, heading, codeBlock, blockQuote, list, listItem, table, thematicBreak
    }

    public var path: [Int]
    public var kind: Kind

    public init(path: [Int], kind: Kind) {
        self.path = path
        self.kind = kind
    }
}

public struct MarkdownBlock: Sendable, Equatable, Identifiable {
    public enum Content: Sendable, Equatable {
        /// A paragraph. Raw HTML blocks arrive here too, as literal text.
        case paragraph(AttributedString)
        /// A heading, level 1 through 6.
        case heading(level: Int, AttributedString)
        case codeBlock(MarkdownCodeBlock)
        case blockQuote([MarkdownBlock])
        case list(MarkdownList)
        case table(MarkdownTable)
        case thematicBreak
    }

    public var id: MarkdownNodeID
    public var content: Content

    public init(id: MarkdownNodeID, content: Content) {
        self.id = id
        self.content = content
    }
}

public struct MarkdownCodeBlock: Sendable, Equatable {
    /// The first word of the fence's info string, if any.
    public var language: String?
    /// The code without its final line terminator.
    public var code: String
    /// The code read as a unified diff, when the language is `diff` or `patch`.
    public var diff: UnifiedDiff?

    public init(language: String?, code: String, diff: UnifiedDiff? = nil) {
        self.language = language
        self.code = code
        self.diff = diff
    }
}

public struct MarkdownList: Sendable, Equatable {
    public enum Marker: Sendable, Equatable {
        case bullet
        /// Numbered from `start`, the first item's number in the source.
        case ordered(start: Int)
    }

    public var marker: Marker
    public var items: [MarkdownListItem]

    public init(marker: Marker, items: [MarkdownListItem]) {
        self.marker = marker
        self.items = items
    }
}

public struct MarkdownListItem: Sendable, Equatable, Identifiable {
    public enum Task: Sendable, Equatable {
        case unchecked, checked
    }

    public var id: MarkdownNodeID
    /// The item's checkbox when it is a task-list item (`- [ ]`, `- [x]`).
    public var task: Task?
    public var blocks: [MarkdownBlock]

    public init(id: MarkdownNodeID, task: Task?, blocks: [MarkdownBlock]) {
        self.id = id
        self.task = task
        self.blocks = blocks
    }
}

public struct MarkdownTable: Sendable, Equatable {
    public enum Alignment: Sendable, Equatable {
        case unspecified, left, center, right
    }

    /// One per column; its count is the table's column count.
    public var alignments: [Alignment]
    public var header: [AttributedString]
    /// Body rows, each exactly one cell per column.
    public var rows: [[AttributedString]]

    public init(alignments: [Alignment], header: [AttributedString], rows: [[AttributedString]]) {
        self.alignments = alignments
        self.header = header
        self.rows = rows
    }

    /// The table as text for the pasteboard: a line for each row, header
    /// first, with a tab between cells, which a spreadsheet takes as a
    /// table. A tab or line break inside a cell becomes a space.
    public var tabSeparatedText: String {
        ([header] + rows).map { row in
            row.map { cell in
                String(cell.characters.map { $0.isNewline || $0 == "\t" ? " " : $0 })
            }.joined(separator: "\t")
        }.joined(separator: "\n")
    }
}

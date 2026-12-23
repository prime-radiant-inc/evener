import EvenerCore
import EvenerDesign
import EvenerMarkdown
import SwiftUI

// Marks the words Find is looking for where they stand in running text, so
// the eye lands on them inside a long paragraph. Code, tables and output
// are found by the block.

extension AttributedString {
    func marking(
        _ match: TranscriptMatch, markdownSource: String? = nil, ground: Color = Theme.selection, ink: Color? = nil
    ) -> AttributedString? {
        guard let range = match.inlineRange(in: self, markdownSource: markdownSource) else { return nil }
        var marked = self
        marked[range].swiftUI.backgroundColor = ground
        if let ink { marked[range].swiftUI.foregroundColor = ink }
        marked[range][PassageAttribute.self] = true
        return marked
    }

    /// The text with every occurrence of `words` set on `ground` in `ink`,
    /// compared as Find compares: ignoring case and accents. A match with no
    /// `ink` keeps the ink its words already have.
    func marking(_ words: String, ground: Color = Theme.selection, ink: Color? = nil) -> AttributedString {
        var marked = self
        var from = marked.startIndex
        while from < marked.endIndex,
            let found = marked[from...].range(of: words, options: [.caseInsensitive, .diacriticInsensitive])
        {
            marked[found].swiftUI.backgroundColor = ground
            if let ink { marked[found].swiftUI.foregroundColor = ink }
            from = found.upperBound
        }
        return marked
    }
}

extension MarkdownRow {
    /// The current match, on the accent fill. It keeps the actual Markdown runs, including links.
    func marking(_ match: TranscriptMatch) -> MarkdownRow? {
        var row = self
        switch content {
        case .paragraph(let text):
            guard let marked = text.marking(match, ground: Theme.accent, ink: Theme.onAccent) else { return nil }
            row.content = .paragraph(marked)
        case .heading(let level, let text):
            guard let marked = text.marking(match, ground: Theme.accent, ink: Theme.onAccent) else { return nil }
            row.content = .heading(level: level, marked)
        default:
            return nil
        }
        return row
    }

    /// The current match on the accent fill, and every other occurrence of
    /// `words` on the selection ground.
    func marking(_ match: TranscriptMatch, among words: String) -> MarkdownRow? {
        (words.isEmpty ? self : marking(words)).marking(match)
    }

    /// The row with `words` marked in its prose.
    func marking(_ words: String) -> MarkdownRow {
        var row = self
        switch content {
        case .paragraph(let text):
            row.content = .paragraph(text.marking(words))
        case .heading(let level, let text):
            row.content = .heading(level: level, text.marking(words))
        case .listItem(var item, let marker):
            item.blocks = item.blocks.map { $0.marking(words) }
            row.content = .listItem(item, marker)
        case .blockQuote(let blocks):
            row.content = .blockQuote(blocks.map { $0.marking(words) })
        case .codeBlock, .table, .thematicBreak:
            break
        }
        return row
    }
}

extension MarkdownBlock {
    fileprivate func marking(_ words: String) -> MarkdownBlock {
        var block = self
        switch content {
        case .paragraph(let text):
            block.content = .paragraph(text.marking(words))
        case .heading(let level, let text):
            block.content = .heading(level: level, text.marking(words))
        case .blockQuote(let blocks):
            block.content = .blockQuote(blocks.map { $0.marking(words) })
        case .list(var list):
            list.items = list.items.map { item in
                var item = item
                item.blocks = item.blocks.map { $0.marking(words) }
                return item
            }
            block.content = .list(list)
        case .codeBlock, .table, .thematicBreak:
            break
        }
        return block
    }
}

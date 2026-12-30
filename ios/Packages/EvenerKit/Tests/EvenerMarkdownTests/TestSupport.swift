import Foundation
@testable import EvenerMarkdown

/// One attributed run reduced to what the Markdown model promises.
struct InlineRun: Equatable, CustomStringConvertible {
    var text: String
    var intent: InlinePresentationIntent? = nil
    var link: URL? = nil

    var description: String { "(\(text.debugDescription) \(intent.map { String($0.rawValue) } ?? "-") \(link?.absoluteString ?? "-"))" }
}

func inlineRuns(_ text: AttributedString) -> [InlineRun] {
    text.runs.map { run in
        InlineRun(text: String(text[run.range].characters), intent: run.inlinePresentationIntent, link: run.link)
    }
}

func plain(_ text: AttributedString) -> String {
    String(text.characters)
}

func deepestPath(_ blocks: [MarkdownBlock]) -> Int {
    var deepest = 0
    var pending = blocks
    while let block = pending.popLast() {
        deepest = max(deepest, block.id.path.count)
        switch block.content {
        case .blockQuote(let children): pending += children
        case .list(let list): pending += list.items.flatMap(\.blocks)
        default: break
        }
    }
    return deepest
}

extension MarkdownBlock {
    var paragraphText: AttributedString? {
        if case .paragraph(let text) = content { return text }
        return nil
    }

    var list: MarkdownList? {
        if case .list(let list) = content { return list }
        return nil
    }

    var quoted: [MarkdownBlock]? {
        if case .blockQuote(let blocks) = content { return blocks }
        return nil
    }

    var code: MarkdownCodeBlock? {
        if case .codeBlock(let code) = content { return code }
        return nil
    }

    var table: MarkdownTable? {
        if case .table(let table) = content { return table }
        return nil
    }

    /// Every character the block shows, depth first, for syntax-leak checks.
    var shownText: String {
        switch content {
        case .paragraph(let text), .heading(_, let text): plain(text)
        case .codeBlock(let code): code.code
        case .blockQuote(let blocks): blocks.map(\.shownText).joined(separator: "\n")
        case .list(let list): list.items.flatMap(\.blocks).map(\.shownText).joined(separator: "\n")
        case .table(let table):
            (table.header + table.rows.flatMap { $0 }).map(plain).joined(separator: "\n")
        case .thematicBreak: ""
        }
    }
}

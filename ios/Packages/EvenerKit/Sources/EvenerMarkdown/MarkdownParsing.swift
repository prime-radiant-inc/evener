import Foundation
import Markdown

extension MarkdownDocument {
    /// The most quotes and list items a block can sit inside. Content nested
    /// deeper is kept, in order, at this depth.
    ///
    /// The bound keeps rendering from recursing without limit. The parser's
    /// own recursion is bounded separately (`NestingLimit`, `ParserStack`).
    public static let maxNestingDepth = 16

    /// Parses Markdown source into the block model. Pure and safe to call
    /// from any thread or task, whatever its stack size and however deeply
    /// the source nests.
    ///
    /// Pass `streaming: true` while the source is a reply still arriving.
    /// Constructs left open at the tail are then shown the way they will
    /// most likely settle instead of as raw syntax (see `StreamingTail`).
    /// A finished reply must be parsed with `streaming: false`, so a source
    /// that really ends unterminated stays literal.
    public static func parse(_ source: String, streaming: Bool = false) -> MarkdownDocument {
        MarkdownDocument(blocks: parsedBlocks(of: source, streaming: streaming).blocks)
    }

    /// The blocks of a source, with where the parser found them.
    struct ParsedBlocks {
        var blocks: [MarkdownBlock] = []
        /// The line each block starts on, counted from zero. Nil where the
        /// parser did not say.
        var startLines: [Int?] = []
        /// The line the last item of the last block starts on, when that
        /// block is a list.
        var lastItemStartLine: Int?
        /// Whether the source could nest too deeply to parse, and is shown
        /// as one paragraph of plain text.
        var isPlainText = false
        /// Whether `NestingLimit` escaped anything before the parse.
        var isEscaped = false
    }

    /// Parses `source`, the end of a text whose earlier lines `scan` has read.
    ///
    /// - Parameters:
    ///   - firstIndex: The number of the first block at the top level.
    ///   - firstItemIndex: The number of the first item, when the first
    ///     block is a list that began before `source`.
    static func parsedBlocks(
        of source: some StringProtocol,
        streaming: Bool,
        resuming scan: SourceScan = SourceScan(),
        firstIndex: Int = 0,
        firstItemIndex: Int = 0
    ) -> ParsedBlocks {
        let stabilized = streaming ? StreamingTail.stabilize(String(source), resuming: scan.fences) : String(source)
        let limited = NestingLimit.apply(stabilized, maxDepth: maxNestingDepth, resuming: scan)
        let parsed = ParserStack.run(levels: limited.levels) {
            // Typographic substitution would rewrite flags and code-like
            // prose ("--force"). The parser reports where each block starts
            // with or without the option that prints positions.
            let document = Document(parsing: limited.text, options: [.disableSmartOpts, .disableSourcePosOpts])
            return BlockConverter.topLevelBlocks(of: document, firstIndex: firstIndex, firstItemIndex: firstItemIndex)
        }
        if var parsed {
            parsed.isEscaped = limited.text.utf8.count != stabilized.utf8.count
            return parsed
        }
        // No stack is deep enough for what this source could nest. It is
        // shown as the text it is.
        let id = MarkdownNodeID(path: [firstIndex], kind: .paragraph)
        return ParsedBlocks(
            blocks: [MarkdownBlock(id: id, content: .paragraph(AttributedString(String(source))))],
            startLines: [0],
            isPlainText: true
        )
    }
}

extension MarkdownCodeBlock {
    /// A code block from its code as the parser holds it, where every line
    /// ends in its terminator.
    init(language: String?, terminatedCode: String) {
        var code = terminatedCode
        if code.hasSuffix("\n") { code.removeLast() }
        let isDiff = language.map { ["diff", "patch"].contains($0.lowercased()) } ?? false
        self.init(language: language, code: code, diff: isDiff ? UnifiedDiff(parsing: code) : nil)
    }
}

extension MarkdownBlock.Content {
    var kind: MarkdownNodeID.Kind {
        switch self {
        case .paragraph: .paragraph
        case .heading: .heading
        case .codeBlock: .codeBlock
        case .blockQuote: .blockQuote
        case .list: .list
        case .table: .table
        case .thematicBreak: .thematicBreak
        }
    }
}

private enum BlockConverter {
    /// Converts a document's own children, noting where each one starts.
    static func topLevelBlocks(of document: Document, firstIndex: Int, firstItemIndex: Int) -> MarkdownDocument.ParsedBlocks {
        var result = MarkdownDocument.ParsedBlocks()
        var last: Markup?
        for child in document.children {
            let path = [firstIndex + result.blocks.count]
            let itemIndex = result.blocks.isEmpty ? firstItemIndex : 0
            guard let content = content(of: child, path: path, depth: 0, firstItemIndex: itemIndex) else { continue }
            result.blocks.append(MarkdownBlock(id: MarkdownNodeID(path: path, kind: content.kind), content: content))
            // The parser counts lines from one.
            result.startLines.append(child.range.map { $0.lowerBound.line - 1 })
            last = child
        }
        if let list = last as? ListItemContainer {
            var lastItem: ListItem?
            for item in list.listItems { lastItem = item }
            result.lastItemStartLine = lastItem?.range.map { $0.lowerBound.line - 1 }
        }
        return result
    }

    /// Converts the children of a node that sits inside `depth` quotes and list items.
    static func blocks(_ children: MarkupChildren, parentPath: [Int], depth: Int) -> [MarkdownBlock] {
        var result: [MarkdownBlock] = []
        for child in children {
            let flattened = depth >= MarkdownDocument.maxNestingDepth && isContainer(child)
            for markup in flattened ? leaves(of: child) : [child] {
                let path = parentPath + [result.count]
                guard let content = content(of: markup, path: path, depth: depth) else { continue }
                result.append(MarkdownBlock(id: MarkdownNodeID(path: path, kind: content.kind), content: content))
            }
        }
        return result
    }

    private static func isContainer(_ markup: Markup) -> Bool {
        markup is BlockQuote || markup is ListItemContainer || markup is ListItem
    }

    /// The non-container blocks inside a container, in order, found without recursing.
    private static func leaves(of container: Markup) -> [Markup] {
        var result: [Markup] = []
        var pending: [Markup] = [container]
        while let markup = pending.popLast() {
            if isContainer(markup) {
                pending.append(contentsOf: markup.children.reversed())
            } else {
                result.append(markup)
            }
        }
        return result
    }

    /// - Parameter firstItemIndex: The number of the first item, when the
    ///   node is a list.
    private static func content(
        of markup: Markup,
        path: [Int],
        depth: Int,
        firstItemIndex: Int = 0
    ) -> MarkdownBlock.Content? {
        switch markup {
        case let paragraph as Paragraph:
            return .paragraph(InlineBuilder.text(of: paragraph))
        case let heading as Heading:
            return .heading(level: heading.level, InlineBuilder.text(of: heading))
        case let code as CodeBlock:
            return .codeBlock(codeBlock(code))
        case let html as HTMLBlock:
            return .paragraph(AttributedString(html.rawHTML.trimmingTrailingNewlines()))
        case let quote as BlockQuote:
            return .blockQuote(blocks(quote.children, parentPath: path, depth: depth + 1))
        case let list as UnorderedList:
            let items = items(list.listItems, path: path, depth: depth, firstIndex: firstItemIndex)
            return .list(MarkdownList(marker: .bullet, items: items))
        case let list as OrderedList:
            let items = items(list.listItems, path: path, depth: depth, firstIndex: firstItemIndex)
            return .list(MarkdownList(marker: .ordered(start: Int(list.startIndex)), items: items))
        case let table as Markdown.Table:
            return .table(self.table(table))
        case is ThematicBreak:
            return .thematicBreak
        default:
            // Directives, Doxygen commands, and custom blocks are only
            // produced by parse options this module never enables.
            return nil
        }
    }

    private static func codeBlock(_ code: CodeBlock) -> MarkdownCodeBlock {
        let language = code.language?.split(whereSeparator: \.isWhitespace).first.map(String.init)
        return MarkdownCodeBlock(language: language, terminatedCode: code.code)
    }

    private static func items(
        _ listItems: some Sequence<ListItem>,
        path: [Int],
        depth: Int,
        firstIndex: Int
    ) -> [MarkdownListItem] {
        listItems.enumerated().map { index, item in
            let itemPath = path + [firstIndex + index]
            let task: MarkdownListItem.Task? =
                switch item.checkbox {
                case .checked: .checked
                case .unchecked: .unchecked
                case nil: nil
                }
            return MarkdownListItem(
                id: MarkdownNodeID(path: itemPath, kind: .listItem),
                task: task,
                blocks: blocks(item.children, parentPath: itemPath, depth: depth + 1)
            )
        }
    }

    private static func table(_ table: Markdown.Table) -> MarkdownTable {
        let alignments = table.columnAlignments.map { alignment -> MarkdownTable.Alignment in
            switch alignment {
            case .left: .left
            case .center: .center
            case .right: .right
            case nil: .unspecified
            }
        }
        let columns = alignments.count
        return MarkdownTable(
            alignments: alignments,
            header: cells(table.head.cells, columns: columns),
            rows: table.body.rows.map { cells($0.cells, columns: columns) }
        )
    }

    /// One text per column. Short rows are padded and long rows cut, as GFM does.
    ///
    /// The parser always enables swift-cmark's table spans, where a cell of
    /// just `^` joins the cell above and is emptied. GFM has no spans, so
    /// such a cell is restored to its caret. An empty `||` cell, which spans
    /// columns, is already empty and keeps its column.
    private static func cells(_ cells: some Sequence<Markdown.Table.Cell>, columns: Int) -> [AttributedString] {
        var result = cells.map { cell in
            cell.rowspan == 0 ? AttributedString("^") : InlineBuilder.text(of: cell)
        }
        if result.count > columns { result.removeLast(result.count - columns) }
        while result.count < columns { result.append(AttributedString()) }
        return result
    }
}

private enum InlineBuilder {
    static func text(of container: Markup) -> AttributedString {
        var runs: [Run] = []
        append(container, to: &runs)
        var output = attributedString(runs)
        Autolinker.linkBareURLs(in: &output)
        return output
    }

    /// Text with one presentation. Adjacent runs that present alike are merged.
    private struct Run {
        var text: String
        var intent: InlinePresentationIntent
        var link: URL?
    }

    /// Every AttributedString mutation has a fixed cost of several
    /// microseconds, so the text is built once and attributes are set only
    /// on runs that carry them.
    private static func attributedString(_ runs: [Run]) -> AttributedString {
        var output = AttributedString(runs.map(\.text).joined())
        var start = output.startIndex
        for run in runs {
            let end = output.unicodeScalars.index(start, offsetBy: run.text.unicodeScalars.count)
            if !run.intent.isEmpty { output[start..<end].inlinePresentationIntent = run.intent }
            if let link = run.link { output[start..<end].link = link }
            start = end
        }
        return output
    }

    /// An inline node with the presentation it inherits from its ancestors.
    private struct Pending {
        var markup: Markup
        var intent: InlinePresentationIntent
        var link: URL?
    }

    /// Walks the inline tree with an explicit stack, so deep emphasis cannot
    /// exhaust a task's stack.
    private static func append(_ root: Markup, to output: inout [Run]) {
        var pending = [Pending(markup: root, intent: [], link: nil)]
        while let node = pending.popLast() {
            let markup = node.markup
            var intent = node.intent
            var link = node.link
            switch markup {
            case let text as Markdown.Text:
                appendRun(text.string, intent: intent, link: link, to: &output)
                continue
            case let code as InlineCode:
                appendRun(code.code, intent: intent.union(.code), link: link, to: &output)
                continue
            case is SoftBreak:
                appendRun(" ", intent: intent.union(.softBreak), link: link, to: &output)
                continue
            case is LineBreak:
                appendRun("\n", intent: intent.union(.lineBreak), link: link, to: &output)
                continue
            case let html as InlineHTML:
                // Raw HTML is never interpreted; it shows as the text that was written.
                appendRun(html.rawHTML, intent: intent, link: link, to: &output)
                continue
            case is Emphasis:
                intent.formUnion(.emphasized)
            case is Strong:
                intent.formUnion(.stronglyEmphasized)
            case is Strikethrough:
                intent.formUnion(.strikethrough)
            case let anchor as Markdown.Link:
                link = anchor.destination.flatMap { URL(string: $0) } ?? link
            case let image as Image:
                // Images are not shown; their alt text links to the picture.
                link = image.source.flatMap { URL(string: $0) } ?? link
            default:
                if markup.childCount == 0, let leaf = markup as? PlainTextConvertibleMarkup {
                    appendRun(leaf.plainText, intent: intent, link: link, to: &output)
                    continue
                }
            }
            for child in markup.children.reversed() {
                pending.append(Pending(markup: child, intent: intent, link: link))
            }
        }
    }

    private static func appendRun(
        _ string: String,
        intent: InlinePresentationIntent,
        link: URL?,
        to output: inout [Run]
    ) {
        guard !string.isEmpty else { return }
        if let last = output.indices.last, output[last].intent == intent, output[last].link == link {
            output[last].text += string
        } else {
            output.append(Run(text: string, intent: intent, link: link))
        }
    }
}

extension String {
    fileprivate func trimmingTrailingNewlines() -> String {
        var result = self
        while let last = result.last, last.isNewline { result.removeLast() }
        return result
    }
}
